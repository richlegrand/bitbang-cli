package streamtype

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A request whose body stops arriving used to wait for it until the session
// ended. OctoPrint-BitBang #17: a page POSTing several times a second piled
// up enough of those to run a 32-bit Pi out of memory.

type resettableStream struct {
	httpRecordingStream
	mu    sync.Mutex
	codes []string
}

func (s *resettableStream) Reset(code, _ string) {
	s.mu.Lock()
	s.codes = append(s.codes, code)
	s.mu.Unlock()
}

func (s *resettableStream) resets() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.codes...)
}

func shortBodyIdle(t *testing.T, d time.Duration) {
	t.Helper()
	old := bodyIdleTimeout
	bodyIdleTimeout = d
	t.Cleanup(func() { bodyIdleTimeout = old })
}

func countingTarget(t *testing.T) (*httptest.Server, *atomic.Int32, chan string) {
	t.Helper()
	var hits atomic.Int32
	bodies := make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		b, _ := io.ReadAll(r.Body)
		bodies <- string(b)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits, bodies
}

func proxyTo(srv *httptest.Server) *HTTPHandler {
	host := strings.TrimPrefix(srv.URL, "http://")
	return &HTTPHandler{
		Target:     host,
		connTarget: host,
		Server:     "bitba.ng",
		streams:    make(map[uint32]*pendingStream),
	}
}

const postSYN = `{"type":"http","method":"POST","pathname":"/api/plugin/dashboard","headers":{}}`

func (h *HTTPHandler) pending() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.streams)
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestHTTPStalledBodyIsReset(t *testing.T) {
	shortBodyIdle(t, 50*time.Millisecond)
	srv, hits, _ := countingTarget(t)
	h := proxyTo(srv)
	s := &resettableStream{}

	// A SYN that promises a body, then nothing: no DAT, no FIN, no reset.
	if err := h.OnSYN(s, []byte(postSYN), false); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the stalled request to be released", func() bool { return h.pending() == 0 })
	waitUntil(t, "the stream to be reset", func() bool { return len(s.resets()) == 1 })

	if got := s.resets()[0]; got != "timeout" {
		t.Errorf("reset code = %q, want timeout", got)
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("target got %d requests for a body that never finished, want 0", n)
	}
	// Late frames for the released stream are ignored, not an error.
	if err := h.OnDAT(s, []byte("late")); err != nil {
		t.Errorf("OnDAT after reset: %v", err)
	}
	if err := h.OnFIN(s, nil); err != nil {
		t.Errorf("OnFIN after reset: %v", err)
	}
}

// The deadline is for a body that has stopped, not a slow one: each piece
// arriving inside the window keeps the request alive.
func TestHTTPSlowBodyIsNotReset(t *testing.T) {
	shortBodyIdle(t, 100*time.Millisecond)
	srv, hits, bodies := countingTarget(t)
	h := proxyTo(srv)
	s := &resettableStream{}

	if err := h.OnSYN(s, []byte(postSYN), false); err != nil {
		t.Fatal(err)
	}
	var want strings.Builder
	for i := 0; i < 6; i++ {
		time.Sleep(30 * time.Millisecond)
		piece := strings.Repeat(string(rune('a'+i)), 10)
		want.WriteString(piece)
		if err := h.OnDAT(s, []byte(piece)); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.OnFIN(s, nil); err != nil {
		t.Fatal(err)
	}

	select {
	case got := <-bodies:
		if got != want.String() {
			t.Errorf("target got body %q, want %q", got, want.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("target never got the request")
	}
	waitUntil(t, "the request to finish", func() bool { return h.pending() == 0 })
	if r := s.resets(); len(r) != 0 {
		t.Errorf("slow body was reset: %v", r)
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("target got %d requests, want 1", n)
	}
}
