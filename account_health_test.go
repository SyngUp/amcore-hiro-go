package amcore

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"
)

func TestHostHealthRespectsSelectorsAndCooldown(t *testing.T) {
	var health AccountHealth
	now := time.Unix(2000, 0)
	ordered := []AccountInfo{
		{ID: "a", Name: "A@example.org", DSID: "1", Region: "jp", Ready: true},
		{ID: "b", Region: "us", Ready: true},
		{ID: "c", Region: "jp", Ready: true},
	}
	check := func(sel string, pinned bool, ids ...string) {
		t.Helper()
		got, explicit := health.Candidates(ordered, sel, now)
		if !slices.Equal(got, ids) || explicit != pinned {
			t.Fatalf("%q: %v (explicit=%v), want %v (%v)", sel, got, explicit, ids, pinned)
		}
	}
	check("", false, "a", "c")
	health.Observe("a", fmt.Errorf("fetch: %w", ErrDeviceLimitReached), now, time.Minute)
	health.Observe("a", context.Canceled, now, 0)
	check("JP", false, "c")
	for _, sel := range []string{"a", "a@example.org", "1", AccountID("a@example.org"), legacyInstanceUUID("a@example.org")} {
		check(sel, true, "a")
	}
	health.Observe("c", ErrSessionExpired, now, time.Minute)
	check("", false, "a", "c")
	now = now.Add(time.Minute)
	check("", false, "a")
	health.Observe("c", nil, now, 0)
	check("", false, "a", "c")
	check("unknown", false)

	// A stale selector must never pick a different account by ordering.
	ordered = []AccountInfo{{ID: "one", Name: "duplicate"}, {ID: "two", Name: "duplicate"}}
	check("duplicate", true)
	ordered = append(ordered, AccountInfo{ID: "duplicate"})
	check("duplicate", true, "duplicate")
	ordered = []AccountInfo{{ID: AccountID("missing@example.org"), Name: "2", DSID: "2"}}
	check("missing@example.org", true, ordered[0].ID)
}

func TestPoolHonorsHostHealthAndIgnoresRetiredOutcomes(t *testing.T) {
	var health AccountHealth
	now := time.Now()
	m := &Manager{health: &health}
	m.onAccountOutcome = func(id string, err error) { health.Observe(id, err, now, time.Minute) }
	one := &managedAccount{id: "a", client: &Client{}}
	two := &managedAccount{id: "b", client: &Client{}}
	one.lifetime, one.retire = context.WithCancel(t.Context())
	health.Observe("a", ErrSessionExpired, now, time.Minute)
	for range 4 {
		if got := m.selectPoolCandidateLocked([]*managedAccount{one, two}, nil, now, false); got != two {
			t.Fatal("pool ignored the host's account preference")
		}
	}
	m.recordOutcome(one, nil)
	if health.State("a").Degraded(now) {
		t.Fatal("recovered login still degraded")
	}
	one.retire()
	m.recordOutcome(one, ErrSessionExpired)
	if health.State("a").Degraded(now) {
		t.Fatal("late outcome poisoned the new login")
	}
}

func TestRegionCandidatesIgnoresStorefrontIDCollision(t *testing.T) {
	t.Parallel()
	var health AccountHealth
	now := time.Unix(3000, 0)
	ordered := []AccountInfo{
		{ID: "jp", Name: "jp1@example.org", DSID: "101", Region: "jp", Ready: true},
		{ID: "jp-alt", Name: "jp2@example.org", DSID: "102", Region: "jp", Ready: true},
		{ID: "cn", Name: "cn@example.org", DSID: "201", Region: "cn", Ready: true},
	}

	// Candidates("jp") treats literal ID=="jp" as an explicit single-account match,
	// whereas RegionCandidates("jp") returns all healthy JP accounts in order.
	if got, explicit := health.Candidates(ordered, "jp", now); !explicit || !slices.Equal(got, []string{"jp"}) {
		t.Fatalf("Candidates(jp) = %v (explicit=%v), want [jp] explicit=true", got, explicit)
	}
	if got := health.RegionCandidates(ordered, "jp", now); !slices.Equal(got, []string{"jp", "jp-alt"}) {
		t.Fatalf("RegionCandidates(jp) = %v, want [jp jp-alt]", got)
	}
	if got := health.RegionCandidates(ordered, "", now); !slices.Equal(got, []string{"jp", "jp-alt"}) {
		t.Fatalf("RegionCandidates(empty) = %v, want [jp jp-alt]", got)
	}

	health.Observe("jp", ErrDeviceLimitReached, now, time.Minute)
	if got := health.RegionCandidates(ordered, "jp", now); !slices.Equal(got, []string{"jp-alt"}) {
		t.Fatalf("RegionCandidates(jp degraded) = %v, want [jp-alt]", got)
	}
}
