package record

import "sync"

// Ring is a fixed-capacity circular buffer of Flow records used for
// sub-second live views (the "hot" tier in VISION.md §3.3). Push
// overwrites the oldest entry when the buffer is full; Snapshot returns
// a stable copy of the contents in oldest-first order.
//
// Every pushed flow has a sequence number: the number of flows pushed
// before it since the ring was made (the first is 0). Pushed() is the
// next one to be given. Since reads the flows from a sequence number
// on, which is how a reader that polls (ingest's /ring/flows, read by
// the api's live tail) asks only for what it has not seen, and learns
// when what it had not seen has already been overwritten.
//
// Ring is safe for concurrent Push, Snapshot and Since. Lock contention
// is negligible relative to the cost of a syscall — the parser pool can
// drive multiple goroutines into Push without serializing.
type Ring struct {
	mu    sync.RWMutex // guards buf, total
	buf   []Flow
	total uint64 // flows pushed so far; the next one goes in buf[total % cap]
	cap   int
}

// NewRing returns a Ring of the given capacity. Capacity must be > 0.
func NewRing(capacity int) *Ring {
	if capacity <= 0 {
		panic("record: ring capacity must be > 0")
	}
	return &Ring{
		buf: make([]Flow, capacity),
		cap: capacity,
	}
}

// Cap returns the configured capacity.
func (r *Ring) Cap() int { return r.cap }

// Push appends a flow, evicting the oldest entry if the ring is at
// capacity. Push is non-blocking and never returns an error — the ring
// is best-effort by design.
func (r *Ring) Push(f Flow) {
	r.mu.Lock()
	r.buf[r.total%uint64(r.cap)] = f
	r.total++
	r.mu.Unlock()
}

// Len returns the number of records currently held (≤ Cap).
func (r *Ring) Len() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.lenLocked()
}

func (r *Ring) lenLocked() int {
	if r.total < uint64(r.cap) {
		return int(r.total)
	}
	return r.cap
}

// Pushed returns the number of flows pushed since the ring was made,
// which is the sequence number the next Push will be given.
func (r *Ring) Pushed() uint64 {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.total
}

// Snapshot returns a copy of all currently-held records, oldest first.
// The returned slice is independent of the ring and safe to retain
// across subsequent Push calls.
func (r *Ring) Snapshot() []Flow {
	r.mu.RLock()
	defer r.mu.RUnlock()
	n := r.lenLocked()
	out := make([]Flow, n)
	if n < r.cap {
		copy(out, r.buf[:n])
		return out
	}
	head := int(r.total % uint64(r.cap))
	copy(out, r.buf[head:])
	copy(out[r.cap-head:], r.buf[:head])
	return out
}

// SinceResult is what Since read.
type SinceResult struct {
	// Flows are the matching flows, newest first (highest sequence
	// number first). Copies: safe to retain.
	Flows []Flow
	// Next is the cursor to pass to the following call: the sequence
	// number the next Push will be given.
	Next uint64
	// Gap is true when cursor named flows the ring no longer holds
	// (overwritten, or a cursor from the future, which is a cursor from
	// another ring): flows were missed between the caller's last read
	// and the oldest flow held, which is where this read started.
	Gap bool
	// Truncated is true when more than limit flows matched: Flows holds
	// the newest limit of them and the older ones were skipped.
	Truncated bool
}

// Since returns the flows with a sequence number of cursor or more
// that match (nil matches every flow), newest first and at most limit
// of them (limit <= 0 reads no flows: only Next and Gap). It runs under
// the read lock and looks at no more than Cap entries, from the newest
// back to cursor or to the oldest held, whichever is newer; it stops
// early once limit flows matched. match runs under that lock, so it
// must be cheap and must not call back into the ring.
func (r *Ring) Since(cursor uint64, limit int, match func(*Flow) bool) SinceResult {
	r.mu.RLock()
	defer r.mu.RUnlock()
	res := SinceResult{Next: r.total}
	oldest := r.total - uint64(r.lenLocked())
	start := cursor
	if cursor < oldest || cursor > r.total {
		res.Gap = true
		start = oldest
	}
	if limit <= 0 {
		return res
	}
	c := uint64(r.cap)
	for seq := r.total; seq > start; {
		seq--
		f := &r.buf[seq%c]
		if match != nil && !match(f) {
			continue
		}
		if len(res.Flows) == limit {
			res.Truncated = true
			break
		}
		res.Flows = append(res.Flows, *f)
	}
	return res
}
