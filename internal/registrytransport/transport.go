// Package registrytransport is the HTTP transport the provider sends every
// registry request through: its shared pusher and puller (bundling,
// publishing and test image reads) and the ssh driver's image loads.
package registrytransport

import (
	"fmt"
	"net"
	"net/http"
	"syscall"
	"time"
)

// New returns a transport with go-containerregistry's defaults
// (remote.DefaultTransport) that sends plain HTTP only to a loopback
// address.
//
// go-containerregistry tries plain HTTP besides HTTPS, when HTTPS fails or
// has not answered within a short delay, only for a registry named
// localhost:<port> (a bare localhost gets HTTPS only), a *.localhost name, 127.0.0.1, [::1], a private
// (RFC 1918) address, or one marked name.Insecure, and its basic and token
// transports then send
// the caller's credentials in the clear. Docker pulls over plain HTTP by
// default only from a loopback registry (moby daemon/pkg/registry/config.go
// lists 127.0.0.0/8 as its only default insecure range), and it judges that
// by the address the name resolves to. This transport does the same: a
// plain HTTP request is dialed only to an address that is loopback once
// resolved, checked as the connection is made, so of the registries
// go-containerregistry tries plain HTTP for, those that resolve to loopback
// (localhost:<port>, a *.localhost name, 127.0.0.1, [::1]) keep working, and any
// other address is refused before a byte is sent. A registry that
// go-containerregistry reads only over HTTPS, such as 127.0.0.2 or a *.local
// name, gets no plain HTTP here either.
// Plain HTTP also skips any proxy (HTTP_PROXY), which would otherwise
// receive the request, credentials and all, in the clear.
//
// HTTPS requests are sent as remote.DefaultTransport sends them. No request
// carries a Referer: net/http sets one on each redirect to the URL before
// it, so a signed blob URL that redirects on would hand the next host its
// signature, and a registry has no use for one.
func New() http.RoundTripper { return newRegistryTransport() }

func newRegistryTransport() *transport {
	secure := newTransport()
	plain := newTransport()
	plain.Proxy = nil
	plain.DialContext = (&net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
		Control:   loopbackOnly,
	}).DialContext
	return &transport{secure: secure, plain: plain}
}

// newTransport is remote.DefaultTransport's configuration, as of
// go-containerregistry v0.22.1. It is built here, not cloned from
// remote.DefaultTransport, which is a package variable any importer can
// replace.
func newTransport() *http.Transport {
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		MaxIdleConnsPerHost:   50,
	}
}

type transport struct {
	secure *http.Transport // https
	plain  *http.Transport // http: loopback peers only, no proxy
}

func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if _, ok := req.Header["Referer"]; ok {
		req = req.Clone(req.Context())
		req.Header.Del("Referer")
	}
	if req.URL.Scheme == "http" {
		return t.plain.RoundTrip(req)
	}
	return t.secure.RoundTrip(req)
}

// loopbackOnly is the plain HTTP dialer's Control: it runs for each
// address the dialer tries, after name resolution and before the
// connection is made, and refuses any that is not loopback.
func loopbackOnly(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("refusing plain HTTP to %s: %w", address, err)
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	return fmt.Errorf("refusing plain HTTP to %s: the provider sends registry requests over plain HTTP only to a loopback address, as Docker pulls by default; serve the registry over HTTPS", host)
}
