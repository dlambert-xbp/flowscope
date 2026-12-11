package rdns

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"
)

// fakeResolver answers every lookup with the same names / error and
// counts the calls that reach it.
type fakeResolver struct {
	mu    sync.Mutex
	calls int
	names []string
	err   error
}

func (f *fakeResolver) LookupAddr(context.Context, string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.names, f.err
}

func (f *fakeResolver) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// lookupTwice resolves a public address twice, with ErrTTL already
// expired before the second call, and returns the first result.
func lookupTwice(t *testing.T, f *fakeResolver) Result {
	t.Helper()
	c := New(Options{Resolver: f, ErrTTL: time.Nanosecond, MissTTL: time.Hour, HitTTL: time.Hour})
	ctx := context.Background()
	first := c.Lookup(ctx, "8.8.4.4")
	time.Sleep(time.Millisecond)
	c.Lookup(ctx, "8.8.4.4")
	return first
}

// NXDOMAIN / NODATA arrive from the resolver as "no such host" errors.
// They mean the address has no PTR record: an answer, cached for
// MissTTL, with no Err for the UI to retry on.
func TestLookup_NoPTRRecordIsAnAnswerNotAnError(t *testing.T) {
	f := &fakeResolver{err: &net.DNSError{Err: "no such host", Name: "4.4.8.8.in-addr.arpa.", IsNotFound: true}}
	r := lookupTwice(t, f)
	if r.Err != "" || r.Hostname != "" {
		t.Fatalf("result = %+v, want no hostname and no error", r)
	}
	if n := f.count(); n != 1 {
		t.Errorf("resolver reached %d times, want 1 (cached as a miss, not for ErrTTL)", n)
	}
}

// A failed lookup (timeout, SERVFAIL) is an error, cached only briefly
// so it is retried.
func TestLookup_ResolverFailureIsAnErrorRetriedAfterErrTTL(t *testing.T) {
	f := &fakeResolver{err: &net.DNSError{Err: "i/o timeout", Name: "4.4.8.8.in-addr.arpa.", IsTimeout: true}}
	r := lookupTwice(t, f)
	if r.Err == "" {
		t.Fatalf("result = %+v, want an error", r)
	}
	if n := f.count(); n != 2 {
		t.Errorf("resolver reached %d times, want 2 (errors expire after ErrTTL)", n)
	}
}

func TestLookup_HitTrimsTheTrailingDotAndIsCached(t *testing.T) {
	f := &fakeResolver{names: []string{"dns.google."}}
	r := lookupTwice(t, f)
	if r.Hostname != "dns.google" || r.Err != "" {
		t.Fatalf("result = %+v, want hostname dns.google", r)
	}
	if n := f.count(); n != 1 {
		t.Errorf("resolver reached %d times, want 1", n)
	}
}

func TestLookup_PrivateAddressIsSkipped(t *testing.T) {
	f := &fakeResolver{}
	c := New(Options{Resolver: f})
	r := c.Lookup(context.Background(), "10.1.2.3")
	if !r.Skipped || f.count() != 0 {
		t.Fatalf("result = %+v, resolver calls = %d; want skipped without a lookup", r, f.count())
	}
}
