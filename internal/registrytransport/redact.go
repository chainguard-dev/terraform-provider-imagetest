package registrytransport

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// urlQuery matches the query of a URL in an error message, up to the
// quote, space or end that closes the URL: an http or https URL, its
// scheme in any case, with a host, without one ("https:/token?sig=...") or
// opaque ("https:token?sig=...", which net/url parses with no host and
// go-containerregistry accepts as a realm), a network-path reference
// ("//host/path?query") or a path-absolute one ("/token?query").
var urlQuery = regexp.MustCompile(`(?i)((?:https?:|/)[^\s"?]*)\?[^\s"]*`)

// quotedURLQuery matches the query of a URL in a Go-quoted string (%q,
// strconv.Quote), up to the closing quote, so a space or other character
// in the query doesn't end it early: net/http quotes a redirect's raw
// Location, and go-containerregistry quotes the URL it resolved from it,
// which differs from that Location.
var quotedURLQuery = regexp.MustCompile(`(?i)"((?:https?:|/)(?:[^"\\?]|\\.)*)\?(?:[^"\\]|\\.)*"`)

// RedactURLQueries returns err with the query of each URL in its message
// replaced by "?REDACTED", and nil for nil. A registry can redirect a blob
// read to a presigned URL (an S3-compatible store's, say) whose query
// carries a signature, and net/http's *url.Error quotes the whole URL; so
// does go-containerregistry for a manifest read, which it redacts only in
// part. Every fmt.Errorf wrap fixes its message when it is made, so the
// message is redacted here, once, at the end of the chain. The result
// unwraps to err, so errors.Is and errors.As see the chain as before.
func RedactURLQueries(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	// net/http's *url.Error quotes its URL whole, and an opaque or hostless
	// URL can hold a space before its query ("https:token path?sig=...", a
	// Bearer realm's as the challenge parser keeps it), where urlQuery
	// stops. So each URL a *url.Error in the chain names has its query cut
	// from the message as that error formatted it, before the expression
	// catches the forms it knows in the rest.
	for _, ue := range urlErrors(err) {
		if i := strings.IndexByte(ue.URL, '?'); i >= 0 {
			msg = strings.ReplaceAll(msg, strconv.Quote(ue.URL), strconv.Quote(ue.URL[:i]+"?REDACTED"))
		}
	}
	msg = quotedURLQuery.ReplaceAllString(msg, `"${1}?REDACTED"`)
	red := urlQuery.ReplaceAllString(msg, "${1}?REDACTED")
	if red == err.Error() {
		return err
	}
	return &redactedError{msg: red, err: err}
}

// urlErrors returns each *url.Error in err's chain, through both Unwrap
// forms.
func urlErrors(err error) []*url.Error {
	var out []*url.Error
	var walk func(error)
	walk = func(e error) {
		for e != nil {
			if ue, ok := e.(*url.Error); ok {
				out = append(out, ue)
			}
			switch u := e.(type) {
			case interface{ Unwrap() []error }:
				for _, c := range u.Unwrap() {
					walk(c)
				}
				return
			case interface{ Unwrap() error }:
				e = u.Unwrap()
			default:
				return
			}
		}
	}
	walk(err)
	return out
}

type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.err }
