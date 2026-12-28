package bundler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// TestMutateSharedOptions runs bundles in parallel from one options slice with
// spare capacity, as every resource of a provider shares its options: one
// bundle's context must never reach another's requests, and Mutate must not
// write into the caller's array.
func TestMutateSharedOptions(t *testing.T) {
	srv := httptest.NewServer(registry.New())
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "http://")

	base, err := name.ParseReference(host + "/base:latest")
	if err != nil {
		t.Fatal(err)
	}
	img, err := random.Image(256, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(base, img); err != nil {
		t.Fatal(err)
	}
	target, err := name.NewRepository(host + "/target")
	if err != nil {
		t.Fatal(err)
	}

	sentinel := remote.WithUserAgent("sentinel")
	shared := make([]remote.Option, 1, 4)
	shared[0] = remote.WithUserAgent("test")
	spare := shared[:cap(shared)]
	for i := 1; i < len(spare); i++ {
		spare[i] = sentinel
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	for range 20 {
		var wg sync.WaitGroup
		var okErr, cancelledErr error
		wg.Go(func() {
			_, okErr = Mutate(context.Background(), base, target, MutateOpts{RemoteOptions: shared})
		})
		wg.Go(func() {
			_, cancelledErr = Mutate(cancelled, base, target, MutateOpts{RemoteOptions: shared})
		})
		wg.Wait()
		if okErr != nil {
			t.Fatalf("bundle with a live context failed, another bundle's context reached it: %v", okErr)
		}
		if !errors.Is(cancelledErr, context.Canceled) {
			t.Fatalf("bundle with a cancelled context: got %v, want context.Canceled", cancelledErr)
		}
	}

	for i := 1; i < len(spare); i++ {
		// Options are funcs: compare the code of the closure in each slot.
		if !sameOption(spare[i], sentinel) {
			t.Fatalf("Mutate wrote into the caller's options array at index %d", i)
		}
	}
}

// sameOption reports whether a and b are closures of the same option
// constructor: Mutate's own remote.WithContext closure has other code.
func sameOption(a, b remote.Option) bool {
	return reflect.ValueOf(a).Pointer() == reflect.ValueOf(b).Pointer()
}

// TestMutateSharedPullerCancel runs two bundles of one repository through a
// shared puller, as every resource of a provider does. The first one sets up
// the repository's reader, and its context ends while the registry probe is
// in flight: the puller hands that cancellation to the other bundle, which
// waits on the same setup. The bundle with a live context must still push.
func TestMutateSharedPullerCancel(t *testing.T) {
	reg := registry.New()
	probed := make(chan struct{})
	var once sync.Once
	var armed atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/" && armed.Load() {
			first := false
			once.Do(func() { first = true })
			if first {
				// The first probe is the cancelled bundle's: hold it until
				// its context ends.
				close(probed)
				<-r.Context().Done()
				return
			}
		}
		reg.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "http://")

	base, err := name.ParseReference(host + "/base:latest")
	if err != nil {
		t.Fatal(err)
	}
	img, err := random.Image(256, 1)
	if err != nil {
		t.Fatal(err)
	}
	// Without the shared puller, so its reader is still unset.
	if err := remote.Write(base, img); err != nil {
		t.Fatal(err)
	}
	target, err := name.NewRepository(host + "/target")
	if err != nil {
		t.Fatal(err)
	}

	puller, err := remote.NewPuller()
	if err != nil {
		t.Fatal(err)
	}
	shared := []remote.Option{remote.Reuse(puller)}
	armed.Store(true)

	cctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wg sync.WaitGroup
	var cancelledErr error
	wg.Go(func() {
		_, cancelledErr = Mutate(cctx, base, target, MutateOpts{RemoteOptions: shared})
	})
	<-probed

	var okErr error
	wg.Go(func() {
		_, okErr = Mutate(context.Background(), base, target, MutateOpts{RemoteOptions: shared})
	})
	// Let the live bundle reach the reader setup the cancelled one runs.
	time.Sleep(200 * time.Millisecond)
	cancel()
	wg.Wait()

	if !errors.Is(cancelledErr, context.Canceled) {
		t.Fatalf("bundle with a cancelled context: got %v, want context.Canceled", cancelledErr)
	}
	if okErr != nil {
		t.Fatalf("bundle with a live context failed with the other bundle's cancellation: %v", okErr)
	}
}
