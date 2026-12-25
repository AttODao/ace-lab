package procutil

import (
	"bytes"
	"sync"
)

// Ring64KSize is the fixed 64 KiB capacity of Ring64K.
const Ring64KSize = 64 * 1024

// Ring64K is a thread-safe fixed-capacity ring buffer that always retains the exact
// last 65536 bytes written without blocking the writer.
type Ring64K struct {
	mu    sync.Mutex
	buf   [Ring64KSize]byte
	pos   int
	full  bool
	total int64
}

// Write appends p into the ring buffer, overwriting the oldest bytes when full.
func (r *Ring64K) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.total += int64(len(p))
	if len(p) >= len(r.buf) {
		copy(r.buf[:], p[len(p)-len(r.buf):])
		r.pos = 0
		r.full = true
		return len(p), nil
	}
	n := copy(r.buf[r.pos:], p)
	if n < len(p) {
		copy(r.buf[:], p[n:])
		r.pos = len(p) - n
		r.full = true
	} else {
		r.pos += n
		if r.pos == len(r.buf) {
			r.pos = 0
			r.full = true
		}
	}
	return len(p), nil
}

// Bytes returns a chronological copy of the retained bytes (at most 65536).
func (r *Ring64K) Bytes() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.full {
		out := make([]byte, r.pos)
		copy(out, r.buf[:r.pos])
		return out
	}
	out := make([]byte, len(r.buf))
	n := copy(out, r.buf[r.pos:])
	copy(out[n:], r.buf[:r.pos])
	return out
}

// String returns the retained bytes as a string.
func (r *Ring64K) String() string { return string(r.Bytes()) }

// TotalWritten returns the total byte count observed since creation.
func (r *Ring64K) TotalWritten() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.total
}

// CappedBuffer is a thread-safe buffer that retains at most limit prefix bytes
// and silently discards subsequent writes while reporting full write counts.
type CappedBuffer struct {
	mu        sync.Mutex
	limit     int
	buf       bytes.Buffer
	truncated bool
}

// NewCappedBuffer creates a CappedBuffer retaining at most limit bytes.
func NewCappedBuffer(limit int) *CappedBuffer {
	if limit < 0 {
		limit = 0
	}
	return &CappedBuffer{limit: limit}
}

// Write appends up to the remaining capacity and discards any overflow.
func (cb *CappedBuffer) Write(p []byte) (int, error) {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	rem := cb.limit - cb.buf.Len()
	if rem <= 0 {
		if len(p) > 0 {
			cb.truncated = true
		}
		return len(p), nil
	}
	if len(p) <= rem {
		if _, err := cb.buf.Write(p); err != nil {
			return len(p), err
		}
		return len(p), nil
	}
	cb.truncated = true
	if _, err := cb.buf.Write(p[:rem]); err != nil {
		return len(p), err
	}
	return len(p), nil
}

// Bytes returns a copy of the retained bytes.
func (cb *CappedBuffer) Bytes() []byte {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	out := make([]byte, cb.buf.Len())
	copy(out, cb.buf.Bytes())
	return out
}

// String returns the retained bytes as a string.
func (cb *CappedBuffer) String() string {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	return cb.buf.String()
}

// Truncated reports whether any written bytes were discarded due to the limit.
func (cb *CappedBuffer) Truncated() bool {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	return cb.truncated
}
