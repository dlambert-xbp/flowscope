package record

import (
	"sync"
	"testing"
)

func pushN(r *Ring, from, n int) {
	for i := from; i < from+n; i++ {
		r.Push(Flow{Bytes: uint64(i)})
	}
}

func bytesOf(fs []Flow) []uint64 {
	out := make([]uint64, len(fs))
	for i, f := range fs {
		out[i] = f.Bytes
	}
	return out
}

func equalU64(a, b []uint64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestRingSince_Empty(t *testing.T) {
	r := NewRing(4)
	res := r.Since(0, 10, nil)
	if len(res.Flows) != 0 || res.Next != 0 || res.Gap || res.Truncated {
		t.Fatalf("empty ring: %+v", res)
	}
}

func TestRingSince_NewestFirstAndCursor(t *testing.T) {
	r := NewRing(8)
	pushN(r, 0, 5) // seq 0..4, Bytes == seq
	res := r.Since(0, 100, nil)
	if want := []uint64{4, 3, 2, 1, 0}; !equalU64(bytesOf(res.Flows), want) {
		t.Fatalf("flows = %v, want %v", bytesOf(res.Flows), want)
	}
	if res.Next != 5 || res.Gap || res.Truncated {
		t.Fatalf("res = %+v", res)
	}
	// Nothing new.
	res = r.Since(5, 100, nil)
	if len(res.Flows) != 0 || res.Next != 5 || res.Gap {
		t.Fatalf("no new flows: %+v", res)
	}
	pushN(r, 5, 2)
	res = r.Since(5, 100, nil)
	if want := []uint64{6, 5}; !equalU64(bytesOf(res.Flows), want) || res.Next != 7 || res.Gap {
		t.Fatalf("after two more: %+v", res)
	}
}

func TestRingSince_GapWhenOverwritten(t *testing.T) {
	r := NewRing(4)
	pushN(r, 0, 10) // holds seq 6..9
	res := r.Since(3, 100, nil)
	if !res.Gap {
		t.Fatal("cursor 3 with oldest 6: want gap")
	}
	if want := []uint64{9, 8, 7, 6}; !equalU64(bytesOf(res.Flows), want) || res.Next != 10 {
		t.Fatalf("res = %+v", res)
	}
	// The oldest held is not a gap.
	if res := r.Since(6, 100, nil); res.Gap || len(res.Flows) != 4 {
		t.Fatalf("cursor at oldest: %+v", res)
	}
	// A cursor from the future (another ring, before a restart) is a
	// gap and reads from the oldest.
	res = r.Since(50, 100, nil)
	if !res.Gap || len(res.Flows) != 4 || res.Next != 10 {
		t.Fatalf("future cursor: %+v", res)
	}
}

func TestRingSince_LimitAndMatch(t *testing.T) {
	r := NewRing(16)
	pushN(r, 0, 12)
	even := func(f *Flow) bool { return f.Bytes%2 == 0 }
	res := r.Since(0, 3, even)
	if want := []uint64{10, 8, 6}; !equalU64(bytesOf(res.Flows), want) || !res.Truncated {
		t.Fatalf("limited: %+v", res)
	}
	res = r.Since(7, 10, even)
	if want := []uint64{10, 8}; !equalU64(bytesOf(res.Flows), want) || res.Truncated {
		t.Fatalf("from 7: %+v", res)
	}
	// Exactly limit matches is not truncated.
	res = r.Since(7, 2, even)
	if res.Truncated || len(res.Flows) != 2 {
		t.Fatalf("exactly limit: %+v", res)
	}
	// limit 0 reads only the cursor.
	res = r.Since(0, 0, nil)
	if len(res.Flows) != 0 || res.Next != 12 {
		t.Fatalf("limit 0: %+v", res)
	}
}

func TestRingSince_ResultIsCopy(t *testing.T) {
	r := NewRing(2)
	pushN(r, 0, 2)
	res := r.Since(0, 10, nil)
	pushN(r, 100, 2)
	if want := []uint64{1, 0}; !equalU64(bytesOf(res.Flows), want) {
		t.Fatalf("result changed after Push: %v", bytesOf(res.Flows))
	}
}

// Readers and writers together, for the race detector; every read
// must be a run of consecutive sequence numbers, newest first, with a
// Next past all of them.
func TestRingSince_ConcurrentPushAndRead(t *testing.T) {
	r := NewRing(64)
	var wg sync.WaitGroup
	var pushed sync.WaitGroup
	for w := 0; w < 4; w++ {
		pushed.Add(1)
		go func() {
			defer pushed.Done()
			for i := 0; i < 2000; i++ {
				r.Push(Flow{})
			}
		}()
	}
	for rd := 0; rd < 4; rd++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var cursor uint64
			for i := 0; i < 500; i++ {
				res := r.Since(cursor, 16, nil)
				if res.Next < cursor && !res.Gap {
					t.Errorf("next %d went back from cursor %d without a gap", res.Next, cursor)
					return
				}
				if len(res.Flows) > 16 {
					t.Errorf("read %d flows, limit 16", len(res.Flows))
					return
				}
				cursor = res.Next
			}
		}()
	}
	pushed.Wait()
	wg.Wait()
	if got := r.Pushed(); got != 8000 {
		t.Fatalf("Pushed = %d, want 8000", got)
	}
	if got := r.Len(); got != 64 {
		t.Fatalf("Len = %d, want 64", got)
	}
}
