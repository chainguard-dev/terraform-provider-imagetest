package bundler

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"runtime"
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
	firstDone := make(chan struct{})
	wg.Go(func() {
		defer close(firstDone)
		_, cancelledErr = Mutate(cctx, base, target, MutateOpts{RemoteOptions: shared})
	})
	select {
	case <-probed:
	case <-firstDone:
		t.Fatalf("the first bundle returned before its registry probe: %v", cancelledErr)
	case <-time.After(30 * time.Second):
		t.Fatal("the first bundle never sent its registry probe")
	}

	var okErr error
	wg.Go(func() {
		_, okErr = Mutate(context.Background(), base, target, MutateOpts{RemoteOptions: shared})
	})
	// Cancel only once the live bundle waits on the reader setup the
	// cancelled one runs, so it gets that cancellation.
	waitForReaderInit(t, 2)
	cancel()
	wg.Wait()

	if !errors.Is(cancelledErr, context.Canceled) {
		t.Fatalf("bundle with a cancelled context: got %v, want context.Canceled", cancelledErr)
	}
	if okErr != nil {
		t.Fatalf("bundle with a live context failed with the other bundle's cancellation: %v", okErr)
	}
}

// timeoutError is a network timeout as net and net/http report one: it
// matches context.DeadlineExceeded with errors.Is, but no context ended.
type timeoutError struct{}

func (timeoutError) Error() string        { return "i/o timeout" }
func (timeoutError) Timeout() bool        { return true }
func (timeoutError) Is(target error) bool { return target == context.DeadlineExceeded }

func TestIsContextError(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"cancellation", &url.Error{Op: "Get", URL: "https://r.example/v2/", Err: context.Canceled}, true},
		{"deadline", fmt.Errorf("failed to get image: %w", &url.Error{Op: "Get", URL: "https://r.example/v2/", Err: context.DeadlineExceeded}), true},
		{"network timeout", &url.Error{Op: "Get", URL: "https://r.example/v2/", Err: &net.OpError{Op: "dial", Net: "tcp", Err: timeoutError{}}}, false},
		{"other", errors.New("unauthorized"), false},
	} {
		if !errors.Is(tc.err, context.DeadlineExceeded) && tc.name == "network timeout" {
			t.Fatal("the network timeout must match context.DeadlineExceeded with errors.Is, as net's does")
		}
		if got := isContextError(tc.err); got != tc.want {
			t.Errorf("isContextError(%s) = %t, want %t", tc.name, got, tc.want)
		}
	}
}

// waitForReaderInit waits until n goroutines are in go-containerregistry's
// shared reader setup (remote.(*reader).init): the one running it and those
// waiting on it. go-containerregistry gives no other sign that a caller
// has joined a setup another runs.
func waitForReaderInit(t *testing.T, n int) {
	t.Helper()
	buf := make([]byte, 1<<20)
	deadline := time.Now().Add(10 * time.Second)
	for {
		k := runtime.Stack(buf, true)
		got := 0
		for g := range strings.SplitSeq(string(buf[:k]), "\n\n") {
			if strings.Contains(g, "remote.(*reader).init(") {
				got++
			}
		}
		if got >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d goroutines in the shared reader setup after 10s, want %d", got, n)
		}
		time.Sleep(time.Millisecond)
	}
}
