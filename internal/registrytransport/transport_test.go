package registrytransport

import (
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// nonLoopbackIP returns an address of this machine that is not loopback,
// or skips the test when it has none.
func nonLoopbackIP(t *testing.T) net.IP {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Skipf("listing interface addresses: %v", err)
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLoopback() && !n.IP.IsLinkLocalUnicast() {
			return n.IP
		}
	}
	t.Skip("no non-loopback IPv4 address to listen on")
	return nil
}

// countingServer serves 200 OK on l and counts the connections it accepts.
func countingServer(t *testing.T, l net.Listener, useTLS bool) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var conns atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	_ = srv.Listener.Close()
	srv.Listener = l
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	if useTLS {
		srv.StartTLS()
	} else {
		srv.Start()
	}
	t.Cleanup(srv.Close)
	return srv, &conns
}

func get(t *testing.T, rt http.RoundTripper, url string) error {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := rt.RoundTrip(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	return nil
}

func TestPlainHTTPToLoopback(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, conns := countingServer(t, l, false)
	_, port, err := net.SplitHostPort(l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	rt := New()
	for _, host := range []string{"127.0.0.1", "localhost"} {
		u := "http://" + net.JoinHostPort(host, port) + "/v2/"
		if err := get(t, rt, u); err != nil {
			t.Errorf("GET %s: %v", u, err)
		}
	}
	if conns.Load() == 0 {
		t.Error("the loopback registry received no connection")
	}
}

func TestPlainHTTPOffLoopbackRefusedBeforeConnecting(t *testing.T) {
	ip := nonLoopbackIP(t)
	l, err := net.Listen("tcp", net.JoinHostPort(ip.String(), "0"))
	if err != nil {
		t.Skipf("listening on %s: %v", ip, err)
	}
	srv, conns := countingServer(t, l, false)

	err = get(t, New(), srv.URL+"/v2/")
	if err == nil {
		t.Fatalf("GET %s over plain HTTP succeeded, want it refused", srv.URL)
	}
	if !strings.Contains(err.Error(), "only to a loopback address") {
		t.Errorf("error = %v, want the loopback refusal", err)
	}
	if n := conns.Load(); n != 0 {
		t.Errorf("the registry received %d connections, want none", n)
	}
}

func TestHTTPSOffLoopbackAllowed(t *testing.T) {
	ip := nonLoopbackIP(t)
	l, err := net.Listen("tcp", net.JoinHostPort(ip.String(), "0"))
	if err != nil {
		t.Skipf("listening on %s: %v", ip, err)
	}
	srv, _ := countingServer(t, l, true)

	rt := newRegistryTransport()
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	// httptest's certificate names only loopback addresses.
	rt.secure.TLSClientConfig = &tls.Config{RootCAs: roots, ServerName: "127.0.0.1"}
	if err := get(t, rt, srv.URL+"/v2/"); err != nil {
		t.Errorf("GET %s: %v", srv.URL, err)
	}
}

func TestPlainHTTPSkipsProxy(t *testing.T) {
	rt := newRegistryTransport()
	if rt.plain.Proxy != nil {
		t.Error("the plain HTTP transport has a proxy; it would receive credentials in the clear")
	}
	if rt.secure.Proxy == nil {
		t.Error("the HTTPS transport has no proxy, want http.ProxyFromEnvironment")
	}
}

func TestLoopbackOnly(t *testing.T) {
	for _, tc := range []struct {
		addr string
		ok   bool
	}{
		{"127.0.0.1:5000", true},
		{"127.1.2.3:80", true},
		{"[::1]:5000", true},
		{"[::ffff:127.0.0.1]:5000", true},
		{"10.0.0.5:5000", false},
		{"192.168.1.10:80", false},
		{"172.17.0.1:5000", false},
		{"[fd00::1]:5000", false},
		{"0.0.0.0:5000", false},
		{"8.8.8.8:80", false},
		{"no-port", false},
	} {
		err := loopbackOnly("tcp", tc.addr, nil)
		if (err == nil) != tc.ok {
			t.Errorf("loopbackOnly(%q) = %v, want ok=%v", tc.addr, err, tc.ok)
		}
	}
}

// TestNoReferer follows a two-hop redirect, a signed URL redirecting on
// as a blob store's can, through the transport, and checks that the last
// hop receives no Referer, which would carry the signed URL's query.
func TestNoReferer(t *testing.T) {
	var requests, withReferer atomic.Int32
	// Relative Locations: the handler reads nothing the test sets after the
	// server starts.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Referer") != "" {
			withReferer.Add(1)
		}
		switch r.URL.Path {
		case "/blob":
			http.Redirect(w, r, "/signed?X-Amz-Signature=placeholder", http.StatusTemporaryRedirect)
		case "/signed":
			http.Redirect(w, r, "/final", http.StatusTemporaryRedirect)
		}
	}))
	t.Cleanup(srv.Close)
	resp, err := (&http.Client{Transport: New()}).Get(srv.URL + "/blob")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if n := requests.Load(); n != 3 {
		t.Fatalf("server saw %d requests, want 3", n)
	}
	if n := withReferer.Load(); n != 0 {
		t.Errorf("%d requests carried a Referer, want none", n)
	}
}
