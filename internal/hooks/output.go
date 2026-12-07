package hooks

import (
	"bytes"
	"fmt"
	"sync"
)

// cappedBuffer keeps the first max bytes written to it and counts the rest,
// so a chatty hook can't eat memory or bloat the event log (§9.2 step 5).
type cappedBuffer struct {
	mu      sync.Mutex
	max     int64
	buf     bytes.Buffer
	dropped int64
}

func newCappedBuffer(max int64) *cappedBuffer {
	if max < 0 {
		max = 0
	}
	return &cappedBuffer{max: max}
}

// Write never fails, so the hook never sees EPIPE because of the cap.
func (c *cappedBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	room := c.max - int64(c.buf.Len())
	if room > int64(len(p)) {
		room = int64(len(p))
	}
	if room > 0 {
		c.buf.Write(p[:room])
	}
	c.dropped += int64(len(p)) - max(room, 0)
	return len(p), nil
}

// Result returns the kept output, with a marker if anything was dropped, and
// the number of bytes dropped.
func (c *cappedBuffer) Result() (string, int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.buf.String()
	if c.dropped > 0 {
		s += fmt.Sprintf("\n[... %d more bytes truncated]\n", c.dropped)
	}
	return s, c.dropped
}
