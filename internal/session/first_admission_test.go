package session

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestResolvePreferredRouteBindingPrecedence(t *testing.T) {
	const preferred = "prefix-owner"
	const legacyOwner = "legacy-owner"
	const currentOwner = "current-owner"
	const fallback = "available-owner"
	healthy := []string{preferred, legacyOwner, currentOwner, fallback}
	tests := []struct {
		name       string
		currentAge time.Duration
		legacyAge  time.Duration
		allow      map[string]bool
		healthy    []string
		want       string
	}{
		{name: "busy current", currentAge: time.Minute, legacyAge: time.Minute, healthy: healthy, want: currentOwner},
		{name: "unhealthy current suppresses legacy", currentAge: time.Minute, legacyAge: time.Minute, healthy: healthy[:2], want: preferred},
		{name: "denied current suppresses legacy", currentAge: time.Minute, legacyAge: time.Minute, allow: map[string]bool{preferred: true, legacyOwner: true}, healthy: healthy, want: preferred},
		{name: "missing current copies busy legacy", legacyAge: time.Minute, healthy: healthy, want: legacyOwner},
		{name: "expired current copies legacy", currentAge: 3 * time.Minute, legacyAge: time.Minute, healthy: healthy, want: legacyOwner},
		{name: "expired legacy", legacyAge: 3 * time.Minute, healthy: healthy, want: preferred},
		{name: "unhealthy legacy", legacyAge: time.Minute, healthy: []string{preferred, fallback}, want: preferred},
		{name: "denied legacy preserves preferred", legacyAge: time.Minute, allow: map[string]bool{legacyOwner: false, preferred: true, fallback: true}, healthy: healthy, want: preferred},
		{name: "denied legacy and preferred use available owner", legacyAge: time.Minute, allow: map[string]bool{fallback: true}, healthy: healthy, want: fallback},
		{name: "no eligible owners", legacyAge: time.Minute, allow: map[string]bool{}, healthy: healthy},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := New(Config{TTL: 2 * time.Minute, Salt: []byte("preferred-route")})
			key, legacy := ScopedKey("tenant", "model", "conversation"), "conversation"
			hash, legacyHash := r.normalizeKey(key), r.normalizeKey(legacy)
			now := time.Now()
			if tt.currentAge > 0 {
				r.setLocked(hash, currentOwner, now.Add(-tt.currentAge))
			}
			oldLegacy := r.setLocked(legacyHash, legacyOwner, now.Add(-tt.legacyAge))
			oldCurrent, oldVersion := r.entries[hash], r.version

			got, ok, err := r.ResolvePreferredRoute(context.Background(), key, legacy, tt.allow, preferred, tt.healthy, []string{fallback})
			if err != nil || ok != (tt.want != "") || got.UID != tt.want {
				t.Fatalf("lease=%+v ok=%v err=%v, want UID %q", got, ok, err, tt.want)
			}
			if r.entries[legacyHash] != oldLegacy {
				t.Fatal("legacy binding was modified")
			}
			if !ok {
				if got != (Lease{}) || r.version != oldVersion || r.entries[hash] != oldCurrent {
					t.Fatal("denied request modified the current binding")
				}
				return
			}
			if got.Hash != hash || !r.entries[hash].LastSeen.After(oldCurrent.LastSeen) {
				t.Fatal("current binding was not written or renewed")
			}
			if got.UID == currentOwner {
				if got.Version != oldCurrent.Version {
					t.Fatal("touch changed the current lease generation")
				}
			} else if got.Version <= oldVersion {
				t.Fatal("new binding did not advance the lease generation")
			}
		})
	}
}

func TestResolvePinnedRouteLocalLockDeadline(t *testing.T) {
	r := New(Config{TTL: time.Minute, Salt: []byte("test-only")})
	ctx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancel()
	r.mu.Lock()
	done := make(chan error, 1)
	go func() {
		_, _, err := r.ResolvePinnedRoute(ctx, "key", "", nil, "A", []string{"A"})
		done <- err
	}()
	select {
	case err := <-done:
		r.mu.Unlock()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("wait error %v", err)
		}
	case <-time.After(2 * time.Second):
		r.mu.Unlock()
		t.Fatal("local binding waited past the caller deadline")
	}
	if _, ok := r.LookupLease("key"); ok {
		t.Fatal("late binding created")
	}
}

func TestResolvePinnedRouteOwnerDisappears(t *testing.T) {
	for _, authority := range []SharedAuthority{nil, &bindingAuthorityFixture{}} {
		r := New(Config{Authority: authority, Salt: []byte("pinned-owner")})
		got, ok, err := r.ResolvePinnedRoute(t.Context(), "new", "legacy", nil, "B", []string{"A"})
		if err != nil || ok || got.UID != "" {
			t.Fatalf("unexpected allocation to %q, error %v", got.UID, err)
		}
		if _, exists := r.LookupLease("new"); exists {
			t.Fatal("created a cold binding")
		}
		r.Bind("legacy", "A")
		got, ok, err = r.ResolvePinnedRoute(t.Context(), "new", "legacy", nil, "B", []string{"A"})
		if err != nil || !ok || got.UID != "A" {
			t.Fatalf("existing legacy binding lost: %q, error %v", got.UID, err)
		}
	}
}

func TestResolvePreferredRouteSharedUsesOneUpdate(t *testing.T) {
	authority := &bindingAuthorityFixture{}
	cfg := Config{Authority: authority, Salt: []byte("preferred-route")}
	current := New(cfg)
	other := New(cfg)
	other.Bind("legacy", "A")
	updatesBefore := authority.updates
	var deadline time.Time
	authority.beforeChange = func(ctx context.Context) { deadline, _ = ctx.Deadline() }
	started := time.Now()
	healthy := []string{"A", "B"}
	got, ok, err := current.ResolvePreferredRoute(context.Background(), "scoped", "legacy", nil, "B", healthy, []string{"B"})
	if err != nil || !ok || got.UID != "A" || got.Version <= 1 {
		t.Fatalf("legacy owner not migrated in transaction: lease=%+v ok=%v err=%v", got, ok, err)
	}
	if authority.updates != updatesBefore+1 || authority.views != 0 {
		t.Fatalf("expected 1 update and 0 views, got %d updates and %d views", authority.updates-updatesBefore, authority.views)
	}
	if !deadline.After(started) || deadline.After(time.Now().Add(15*time.Second)) {
		t.Fatalf("unexpected authority deadline %v", deadline)
	}
	stored, _, err := other.LookupRoute(context.Background(), "scoped", "legacy")
	if err != nil || stored != got {
		t.Fatalf("second router read lease=%+v err=%v, want %+v", stored, err, got)
	}
}

func TestResolvePreferredRouteSharedRejectsFailure(t *testing.T) {
	t.Run("expired caller deadline", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		authority := &bindingAuthorityFixture{}
		r := New(Config{Authority: authority, Salt: []byte("preferred-route")})
		got, ok, err := r.ResolvePreferredRoute(ctx, "scoped", "legacy", nil, "A", []string{"A"}, []string{"A"})
		if !errors.Is(err, context.DeadlineExceeded) || ok || got != (Lease{}) || authority.updates != 0 || authority.views != 0 {
			t.Fatalf("expired request reached authority or returned a lease: lease=%+v ok=%v err=%v", got, ok, err)
		}
	})

	t.Run("commit failure", func(t *testing.T) {
		commitErr := errors.New("failed commit")
		authority := &bindingAuthorityFixture{commitErr: commitErr}
		r := New(Config{Authority: authority, Salt: []byte("preferred-route")})
		got, ok, err := r.ResolvePreferredRoute(context.Background(), "scoped", "legacy", nil, "A", []string{"A"}, []string{"A"})
		if !errors.Is(err, commitErr) || ok || got != (Lease{}) || len(authority.data) != 0 {
			t.Fatalf("failed commit leaked a lease: lease=%+v ok=%v err=%v", got, ok, err)
		}
	})

	t.Run("caller cancellation with earlier deadline", func(t *testing.T) {
		deadline := time.Now().Add(5 * time.Second)
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		defer cancel()
		authority := &bindingAuthorityFixture{beforeChange: func(ctx context.Context) {
			if got, ok := ctx.Deadline(); !ok || !got.Equal(deadline) {
				t.Fatalf("authority deadline=%v, want %v", got, deadline)
			}
			cancel()
		}}
		r := New(Config{Authority: authority, Salt: []byte("preferred-route")})
		got, ok, err := r.ResolvePreferredRoute(ctx, "scoped", "legacy", nil, "A", []string{"A"}, []string{"A"})
		if !errors.Is(err, context.Canceled) || ok || got != (Lease{}) || len(authority.data) != 0 {
			t.Fatalf("canceled request leaked a lease: lease=%+v ok=%v err=%v", got, ok, err)
		}
	})

	t.Run("invalid shared state", func(t *testing.T) {
		raw := json.RawMessage(`{"format":2,"entries":{}}`)
		authority := &bindingAuthorityFixture{data: map[string]json.RawMessage{"session/bindings": raw}}
		r := New(Config{Authority: authority, Salt: []byte("preferred-route")})
		got, ok, err := r.ResolvePreferredRoute(context.Background(), "scoped", "legacy", nil, "A", []string{"A"}, []string{"A"})
		if err == nil || ok || got != (Lease{}) || string(authority.data["session/bindings"]) != string(raw) {
			t.Fatalf("invalid state accepted: lease=%+v ok=%v err=%v", got, ok, err)
		}
	})
}
