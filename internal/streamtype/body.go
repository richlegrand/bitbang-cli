package streamtype

import (
	"io"
	"log"
	"time"
)

// bodyIdleTimeout is how long a request body may go quiet while the handler
// is waiting for it. The browser gives up on an upload that stalls this long
// and resets the stream, but if that reset never comes the handler would
// wait for the rest of the body until the session ends, holding a goroutine
// and its buffers the whole time. A page that POSTs a few times a second
// can pile up enough of those to run a small device out of memory, so the
// listener keeps its own deadline. A var so tests can shorten it.
var bodyIdleTimeout = 30 * time.Second

// Resetter is implemented by streams that a handler can end in both
// directions: the session drops the stream, calls the handler's OnReset and
// tells the peer.
type Resetter interface {
	Reset(code, message string)
}

// idleBody is the read end of a request body's pipe, with a deadline. The
// clock runs only while a Read is waiting for bytes, so a body the target
// is slow to read (flow control holding the sender back) never trips it;
// a sender that has stopped does.
type idleBody struct {
	r      io.Reader
	onIdle func()
}

func (b *idleBody) Read(p []byte) (int, error) {
	t := time.AfterFunc(bodyIdleTimeout, b.onIdle)
	n, err := b.r.Read(p)
	t.Stop()
	return n, err
}

// bodyWithDeadline wraps a stream's body pipe so a stalled body ends the
// stream. release frees the handler's side (OnReset); the peer is told too
// when the stream can say so.
func bodyWithDeadline(s Stream, r io.Reader, release func()) io.Reader {
	return &idleBody{r: r, onIdle: func() {
		log.Printf("Request body idle for %s (stream %d); resetting", bodyIdleTimeout, s.ID())
		release()
		if rs, ok := s.(Resetter); ok {
			rs.Reset("timeout", "request body idle for "+bodyIdleTimeout.String())
		}
	}}
}
