package snmpx

import (
	"context"
	"testing"
	"time"

	"github.com/gosnmp/gosnmp"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/dlambert-xbp/flowscope/internal/obs"
)

// bindingCreds is a CredentialStore that offers discovery profiles and
// records the bindings auto-bind writes. Any other method panics via
// the nil embedded interface.
type bindingCreds struct {
	CredentialStore
	profiles []Profile
	bound    []Credential
}

func (c *bindingCreds) DiscoveryProfiles(context.Context) ([]Profile, error) {
	return c.profiles, nil
}

func (c *bindingCreds) Set(_ context.Context, cred Credential, _ string) error {
	c.bound = append(c.bound, cred)
	return nil
}

func v2cProfile(agent *fakeAgent, id, community string, at time.Time) Profile {
	return Profile{ID: id, Name: id, Version: "v2c", Port: agent.port, IntervalSec: 60,
		Community: community, UseForDiscovery: true, UpdatedAt: at}
}

func autoBindScheduler(creds CredentialStore) *Scheduler {
	s := NewScheduler(&countingConn{}, creds, nil, time.Minute, 1)
	s.autoBindProbeTimeout = lossTimeout
	return s
}

// A device answers only the community it is configured with and stays
// silent for any other. The first profile getting no reply must not
// end the pass: the profile that works is found and bound, whatever
// its place in the order.
func TestAutoBind_TriesEveryProfile(t *testing.T) {
	agent := startAgent(t, map[string][]gosnmp.SnmpPDU{"right": resourceMIB(0)})
	at := time.Unix(1_700_000_000, 0)
	creds := &bindingCreds{profiles: []Profile{
		v2cProfile(agent, "first", "wrong-1", at),
		v2cProfile(agent, "second", "wrong-2", at),
		v2cProfile(agent, "third", "right", at),
	}}
	s := autoBindScheduler(creds)

	c := s.autoBind(context.Background(), agentAddr)
	if c == nil {
		t.Fatal("no client: the third profile works and was not found")
	}
	if len(creds.bound) != 1 || creds.bound[0].ProfileID != "third" || creds.bound[0].Exporter != agentAddr {
		t.Fatalf("bindings = %+v, want one to profile \"third\"", creds.bound)
	}
	// The probe is one small question, not a walk.
	for _, ex := range agent.exchanges() {
		if ex.community == "right" && ex.oid != "."+OIDSysObjectID {
			t.Errorf("the probe asked for %s; want only sysObjectID", ex.oid)
		}
	}
	// The client that is returned walks the device.
	if _, err := c.Walk(context.Background(), agentAddr); err != nil {
		t.Errorf("walk with the bound profile: %v", err)
	}
}

// When no profile works the device waits out the backoff, and the
// failed pass is counted. A profile added or edited meanwhile, or the
// operator asking for a walk, ends the wait.
func TestAutoBind_BackoffEndsWhenProfilesChangeOrAWalkIsAsked(t *testing.T) {
	agent := startAgent(t, map[string][]gosnmp.SnmpPDU{"right": resourceMIB(0)})
	at := time.Unix(1_700_000_000, 0)
	creds := &bindingCreds{profiles: []Profile{v2cProfile(agent, "first", "wrong-1", at)}}
	s := autoBindScheduler(creds)
	ctx := context.Background()

	before := testutil.ToFloat64(obs.SNMPAutoBindFailuresTotal)
	if c := s.autoBind(ctx, agentAddr); c != nil {
		t.Fatal("a client from a profile the device does not answer")
	}
	if d := testutil.ToFloat64(obs.SNMPAutoBindFailuresTotal) - before; d != 1 {
		t.Fatalf("auto-bind failures rose by %v, want 1", d)
	}
	asked := len(agent.exchanges())

	// Same profiles: nothing is sent during the backoff.
	if c := s.autoBind(ctx, agentAddr); c != nil {
		t.Fatal("a client during the backoff")
	}
	if got := len(agent.exchanges()); got != asked {
		t.Fatalf("the device was probed during the backoff (%d requests, was %d)", got, asked)
	}

	// "Walk now": dispatch drops the backoff for a forced exporter.
	s.lastWalked[agentAddr] = time.Now().Add(-time.Second)
	s.conn.(*countingConn).lastSeen = []string{"::ffff:" + agentAddr}
	jobs := make(chan walkJob, 1)
	creds2 := &walkRequestCreds{bindingCreds: creds, requests: map[string]time.Time{agentAddr: time.Now()}}
	s.creds = creds2
	s.dispatch(ctx, jobs)
	if _, waiting := s.autoBindNextAttempt[agentAddr]; waiting {
		t.Fatal("the backoff survived a walk request")
	}
	s.creds = creds
	if c := s.autoBind(ctx, agentAddr); c != nil {
		t.Fatal("a client from a profile the device does not answer")
	}
	if got := len(agent.exchanges()); got == asked {
		t.Fatal("the device was not probed again after a walk request")
	}

	// A profile is added: tried at once, and it works.
	creds.profiles = append(creds.profiles, v2cProfile(agent, "new", "right", at.Add(time.Hour)))
	if c := s.autoBind(ctx, agentAddr); c == nil {
		t.Fatal("no client after a working profile was added during the backoff")
	}
	if len(creds.bound) != 1 || creds.bound[0].ProfileID != "new" {
		t.Fatalf("bindings = %+v, want one to profile \"new\"", creds.bound)
	}
}

// walkRequestCreds adds what dispatch reads to bindingCreds: no
// bindings, and the operator's walk requests.
type walkRequestCreds struct {
	*bindingCreds
	requests map[string]time.Time
}

func (c *walkRequestCreds) WalkRequests(context.Context) (map[string]time.Time, error) {
	return c.requests, nil
}

func (c *walkRequestCreds) List(context.Context) ([]Credential, error) { return nil, nil }
