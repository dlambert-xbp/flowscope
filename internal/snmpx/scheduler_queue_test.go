package snmpx

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"

	"github.com/dlambert-xbp/flowscope/internal/obs"
)

func queueFullSkips() float64 {
	return testutil.ToFloat64(obs.SNMPJobsSkippedTotal.WithLabelValues("queue_full"))
}

func lagHistogram(t *testing.T) *dto.Histogram {
	t.Helper()
	m := &dto.Metric{}
	if err := obs.SNMPWalkStartLag.Write(m); err != nil {
		t.Fatalf("read lag histogram: %v", err)
	}
	return m.GetHistogram()
}

// A device due while the queue is full is counted, not dropped silently,
// and is left out of inFlight so the next tick offers it again.
func TestDispatch_QueueFullIsCounted(t *testing.T) {
	conn := &countingConn{lastSeen: []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"}}
	s := NewScheduler(conn, nil, nil, 15*time.Minute, 1)
	jobs := make(chan walkJob, 1)

	before := queueFullSkips()
	s.dispatch(context.Background(), jobs)

	if d := queueFullSkips() - before; d != 2 {
		t.Fatalf("queue_full skips rose by %v, want 2", d)
	}
	if got := testutil.ToFloat64(obs.SNMPJobQueueDepth); got != 1 {
		t.Fatalf("queue depth = %v, want 1", got)
	}
	queued := (<-jobs).target
	s.mu.Lock()
	inFlight := len(s.inFlight)
	queuedInFlight := s.inFlight[queued]
	s.mu.Unlock()
	if inFlight != 1 || !queuedInFlight {
		t.Fatalf("inFlight has %d entries (queued %s in it: %v), want only the queued device", inFlight, queued, queuedInFlight)
	}

	// The next tick, with room, queues the two that were skipped (the
	// queued one is still in flight) and counts nothing.
	jobs = make(chan walkJob, 4)
	before = queueFullSkips()
	s.dispatch(context.Background(), jobs)
	if d := queueFullSkips() - before; d != 0 {
		t.Fatalf("queue_full skips rose by %v with room in the queue, want 0", d)
	}
	if len(jobs) != 2 {
		t.Fatalf("queued %d walks on the second tick, want the 2 skipped ones", len(jobs))
	}
	for len(jobs) > 0 {
		if j := <-jobs; j.target == queued {
			t.Fatalf("%s queued again while still in flight", queued)
		}
	}
}

// Each queued walk carries when it became due: last walk + interval, a
// walk-now request's time, or this tick for a device not walked since
// the service started (however old its walk request).
func TestDispatch_DueTimes(t *testing.T) {
	const interval = 15 * time.Minute
	conn := &countingConn{lastSeen: []string{"10.0.0.1", "10.0.0.2", "10.0.0.3", "10.0.0.4"}}
	s := NewScheduler(conn, nil, nil, interval, 1)

	now := time.Now()
	stale := now.Add(-20 * time.Minute)
	reqAt := now.Add(-30 * time.Second)
	s.lastWalked["10.0.0.1"] = stale                     // overdue by 5 min
	s.lastWalked["10.0.0.2"] = now.Add(-time.Minute)     // not due
	s.lastWalked["10.0.0.3"] = now.Add(-2 * time.Minute) // not due, but a walk is asked
	creds := &walkRequestCreds{bindingCreds: &bindingCreds{}, requests: map[string]time.Time{
		"10.0.0.3": reqAt,
		"10.0.0.4": now.Add(-48 * time.Hour), // never walked by this process
	}}
	s.creds = creds

	jobs := make(chan walkJob, 8)
	before := time.Now()
	s.dispatch(context.Background(), jobs)
	after := time.Now()

	got := map[string]time.Time{}
	for len(jobs) > 0 {
		j := <-jobs
		got[j.target] = j.due
	}
	if _, ok := got["10.0.0.2"]; ok || len(got) != 3 {
		t.Fatalf("queued %v, want 10.0.0.1, 10.0.0.3, 10.0.0.4", got)
	}
	if want := stale.Add(interval); !got["10.0.0.1"].Equal(want) {
		t.Errorf("overdue device due %v, want last walk + interval %v", got["10.0.0.1"], want)
	}
	if !got["10.0.0.3"].Equal(reqAt) {
		t.Errorf("walk-now device due %v, want the request time %v", got["10.0.0.3"], reqAt)
	}
	if d := got["10.0.0.4"]; d.Before(before) || d.After(after) {
		t.Errorf("first walk due %v, want this tick (%v..%v), not the old request", d, before, after)
	}
}

// startJob records the queue depth and how late the walk started; a due
// time in the future counts as no lag.
func TestStartJob_RecordsLagAndDepth(t *testing.T) {
	now := time.Now()
	h0 := lagHistogram(t)

	startJob(walkJob{target: "10.0.0.1", due: now.Add(-90 * time.Second)}, 7, now)
	if got := testutil.ToFloat64(obs.SNMPJobQueueDepth); got != 7 {
		t.Fatalf("queue depth = %v, want 7", got)
	}
	startJob(walkJob{target: "10.0.0.2", due: now.Add(time.Minute)}, 0, now)

	h1 := lagHistogram(t)
	if d := h1.GetSampleCount() - h0.GetSampleCount(); d != 2 {
		t.Fatalf("lag samples rose by %d, want 2", d)
	}
	if d := h1.GetSampleSum() - h0.GetSampleSum(); d < 89.999 || d > 90.001 {
		t.Fatalf("lag sum rose by %v, want 90 (the future due time adds 0)", d)
	}
	if got := testutil.ToFloat64(obs.SNMPJobQueueDepth); got != 0 {
		t.Fatalf("queue depth = %v, want 0", got)
	}
}
