package streamtype

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/richlegrand/bitbang-cli/internal/protocol"
)

// newOriginTarget spins up an HTTP server that records the Origin header it
// receives (and whether there was one), with a fixed-target HTTPHandler
// pointed at it.
func newOriginTarget(t *testing.T) (h *HTTPHandler, host string, got func() (string, bool)) {
	t.Helper()
	var mu sync.Mutex
	var origin string
	var present bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		_, present = r.Header["Origin"]
		origin = r.Header.Get("Origin")
		mu.Unlock()
		w.WriteHeader(200)
	}))
	t.Cleanup(srv.Close)

	host = strings.TrimPrefix(srv.URL, "http://")
	h = &HTTPHandler{
		Target:     host,
		connTarget: host,
		Server:     "bitba.ng",
		streams:    make(map[uint32]*pendingStream),
	}
	return h, host, func() (string, bool) {
		mu.Lock()
		defer mu.Unlock()
		return origin, present
	}
}

// The browser's Origin (the device's label origin) arrives as the target's
// own, so an app comparing Origin with Host sees a same-origin request.
func TestOrigin_RewrittenToTarget(t *testing.T) {
	h, host, got := newOriginTarget(t)
	req := protocol.Request{
		Method:   "POST",
		Pathname: "/form",
		Headers:  map[string]string{"origin": "https://abcdefghijklmnop.bitba.ng"},
	}
	h.proxyRequest(captureStream{}, req, nil)
	if o, _ := got(); o != "http://"+host {
		t.Errorf("Origin = %q, want %q", o, "http://"+host)
	}
}

// No Origin from the browser (a plain GET, say), none to the app: the
// rewrite adds nothing the browser didn't send.
func TestOrigin_AbsentStaysAbsent(t *testing.T) {
	h, _, got := newOriginTarget(t)
	h.proxyRequest(captureStream{}, protocol.Request{Method: "GET", Pathname: "/"}, nil)
	if o, present := got(); present {
		t.Errorf("Origin sent when the browser sent none: %q", o)
	}
}

// "null" (a sandboxed frame, an opaque origin) stays null: rewriting it
// would claim a same-origin request the browser said it isn't.
func TestOrigin_NullStaysNull(t *testing.T) {
	h, _, got := newOriginTarget(t)
	req := protocol.Request{
		Method:   "POST",
		Pathname: "/form",
		Headers:  map[string]string{"Origin": "null"},
	}
	h.proxyRequest(captureStream{}, req, nil)
	if o, _ := got(); o != "null" {
		t.Errorf("Origin = %q, want %q", o, "null")
	}
}
