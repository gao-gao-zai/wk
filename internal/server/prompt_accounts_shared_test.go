package server

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/coordination"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/promptguard"
)

func sharedPromptFixture(t *testing.T) (*Handler, *coordination.Store, *atomic.Int32) {
	t.Helper()
	dsn := os.Getenv("WB2API_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("WB2API_TEST_POSTGRES_DSN is required")
	}
	var domain [16]byte
	if _, err := rand.Read(domain[:]); err != nil {
		t.Fatal(err)
	}
	store, err := coordination.OpenPostgres(context.Background(), dsn, fmt.Sprintf("prompt-test/%x", domain))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	h, _, _, calls := selectionFixture(t)
	// Shared acquisition requires credential-path metadata. These credentials
	// are synthetic and stay in memory; no credential file is needed or written.
	dir := t.TempDir()
	for _, uid := range h.cfg.Pool.UIDs() {
		h.cfg.Pool.AuthByUID(uid).FilePath = filepath.Join(dir, uid+".json")
	}
	if err := h.cfg.Pool.EnableShared(context.Background(), store, "prompt-owner", func(string) (bool, error) { return true, nil }, true); err != nil {
		t.Fatal(err)
	}
	return h, store, calls
}

func sharedPromptCase() promptguard.Case {
	return promptguard.Case{UID: "original", Model: "glm-5.3-flash", AccountScope: &promptguard.AccountScope{Kind: "group", Group: "vip", Accounts: []string{"original", "allowed"}}}
}

func promptSharedLeases(t *testing.T, store *coordination.Store) map[string]pool.Lease {
	t.Helper()
	raw, err := store.View(context.Background(), "pool/runtime")
	if err != nil {
		t.Fatal(err)
	}
	var state struct{ Leases map[string]pool.Lease }
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	return state.Leases
}

func assertPromptSharedSlots(t *testing.T, p *pool.Pool, store *coordination.Store, count int) {
	t.Helper()
	if got := len(promptSharedLeases(t, store)); got != count {
		t.Fatalf("shared lease count = %d, want %d", got, count)
	}
	status, ok := p.Status("allowed")
	if !ok || status.InFlight != count {
		t.Fatalf("allowed account in-flight = %d (exists=%v), want %d", status.InFlight, ok, count)
	}
}

func TestPromptSessionSharedPinsOneLeaseAndReleasesOnlyItsOwn(t *testing.T) {
	h, store, calls := sharedPromptFixture(t)
	h.cfg.Pool.SetMaxInFlight(2)
	var accounts []*auth.Auth
	for _, uid := range h.cfg.Pool.UIDs() {
		accounts = append(accounts, h.cfg.Pool.AuthByUID(uid))
	}
	peer := testPoolWith(accounts...)
	// Attaching an existing domain restores its authoritative policy (limit=2),
	// overriding the peer's local defaults without bootstrapping them.
	if err := peer.EnableShared(context.Background(), store, "business-owner", func(string) (bool, error) { return true, nil }); err != nil {
		t.Fatal(err)
	}
	a, business, err := peer.AcquireShared("glm-5.3-flash", pool.RouteRequest{}, nil, map[string]bool{"allowed": true}, "allowed", false)
	if err != nil || a == nil {
		t.Fatalf("business acquisition failed: %v", err)
	}
	defer func() { _ = peer.ReleaseLease(business) }()
	session := h.promptSession(context.Background(), sharedPromptCase())
	if session.Selection.UID != "allowed" || session.Selection.ScopeKind != "group" || session.Selection.Group != "vip" || session.Close == nil {
		t.Fatalf("shared diagnosis did not select allowed account: %+v", session.Selection)
	}
	defer session.Close()
	assertPromptSharedSlots(t, peer, store, 2)
	before := promptSharedLeases(t, store)
	if a, _, err := peer.AcquireShared("glm-5.3-flash", pool.RouteRequest{}, nil, map[string]bool{"allowed": true}, "allowed", false); err != nil || a != nil {
		t.Fatalf("peer exceeded shared account concurrency: selected=%v err=%v", a != nil, err)
	}
	for i := 0; i < 2; i++ {
		r := session.Probe(context.Background(), []promptguard.Message{{Role: "system", Content: "fixture"}}, false)
		if r.Outcome != "pass" || r.RequestAttempted == nil || !*r.RequestAttempted {
			t.Fatalf("shared probe %d: %+v", i, r)
		}
		if got := promptSharedLeases(t, store); !reflect.DeepEqual(got, before) {
			t.Fatal("probe changed or reacquired the session lease")
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("upstream calls = %d, want 2", calls.Load())
	}
	if err := h.cfg.Groups.SetAccountGroups("allowed", []string{"default"}); err != nil {
		t.Fatal(err)
	}
	r := session.Probe(context.Background(), nil, false)
	if r.Reason != "account_scope_changed" || r.RequestAttempted == nil || *r.RequestAttempted || calls.Load() != 2 {
		t.Fatalf("shared session sent after scope changed: %+v", r)
	}
	session.Close()
	session.Close()
	assertPromptSharedSlots(t, peer, store, 1)
	if got := promptSharedLeases(t, store); len(got) != 1 || got[business.ID] != business {
		t.Fatal("diagnosis close released another instance's business lease")
	}
	if err := peer.ReleaseLease(business); err != nil {
		t.Fatal(err)
	}
	assertPromptSharedSlots(t, h.cfg.Pool, store, 0)
}

func TestPromptSessionSharedRejectsUnavailableAndOutOfScopeAccounts(t *testing.T) {
	for _, kind := range []string{"legacy", "snapshot", "deleted_group", "full", "cooled", "expired"} {
		t.Run(kind, func(t *testing.T) {
			h, store, calls := sharedPromptFixture(t)
			item := sharedPromptCase()
			wantLeases := 0
			switch kind {
			case "legacy":
				item.AccountScope = nil
			case "snapshot":
				item.AccountScope.Accounts = []string{"original"}
			case "deleted_group":
				item.AccountScope.Group = "deleted"
			case "full":
				a, lease, err := h.cfg.Pool.AcquireShared(item.Model, pool.RouteRequest{}, nil, map[string]bool{"allowed": true}, "allowed", false)
				if err != nil || a == nil {
					t.Fatalf("fill account: %v", err)
				}
				defer func() { _ = h.cfg.Pool.ReleaseLease(lease) }()
				wantLeases = 1
			case "cooled":
				h.cfg.Pool.CooldownModel("allowed", item.Model, time.Hour, "fixture")
			case "expired":
				h.cfg.Pool.AuthByUID("allowed").ApplyRefresh("expired-fixture", "", "", time.Now().Add(-time.Hour).Unix())
			}
			ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
			defer cancel()
			session := h.promptSession(ctx, item)
			if session.Close != nil {
				defer session.Close()
			}
			r := session.Probe(ctx, nil, false)
			if session.Selection.UID != "" || r.Reason != "no_available_account" || r.RequestAttempted == nil || *r.RequestAttempted || calls.Load() != 0 {
				t.Fatalf("unavailable shared diagnosis selected or sent: selection=%+v probe=%+v", session.Selection, r)
			}
			assertPromptSharedSlots(t, h.cfg.Pool, store, wantLeases)
		})
	}
}

func TestPromptSessionSharedCloseAfterCancellationOrUpstreamFailure(t *testing.T) {
	for _, kind := range []string{"cancelled", "upstream_failure"} {
		t.Run(kind, func(t *testing.T) {
			h, store, _ := sharedPromptFixture(t)
			started := make(chan struct{}, 1)
			stop := make(chan struct{})
			fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case started <- struct{}{}:
				default:
				}
				if kind == "cancelled" {
					select {
					case <-r.Context().Done():
					case <-stop:
					}
					return
				}
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":"offline fixture"}`))
			}))
			// Unblock the handler even if a cancellation regression causes this
			// test to fail, so httptest.Server.Close cannot hang the test suite.
			defer func() {
				close(stop)
				fake.Close()
			}()
			h.cfg.Upstream.HTTP = fake.Client()
			h.cfg.Upstream.ChatBaseCN = fake.URL
			session := h.promptSession(context.Background(), sharedPromptCase())
			if session.Selection.UID != "allowed" || session.Close == nil {
				t.Fatalf("shared diagnosis did not acquire: %+v", session.Selection)
			}
			defer session.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			results := make(chan promptguard.ProbeResult, 1)
			go func() { results <- session.Probe(ctx, nil, false) }()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("diagnostic request did not reach fake upstream")
			}
			if kind == "cancelled" {
				cancel()
			}
			select {
			case r := <-results:
				if r.Outcome != "inconclusive" || r.RequestAttempted == nil || !*r.RequestAttempted {
					t.Fatalf("failed request result: %+v", r)
				}
				if kind == "upstream_failure" && r.HTTP != http.StatusInternalServerError {
					t.Fatalf("upstream status = %d, want 500", r.HTTP)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("diagnostic request did not finish")
			}
			assertPromptSharedSlots(t, h.cfg.Pool, store, 1)
			session.Close()
			session.Close()
			assertPromptSharedSlots(t, h.cfg.Pool, store, 0)
		})
	}
}

func TestPromptSessionSharedAuthorityFailureDoesNotFallbackOrSend(t *testing.T) {
	for _, kind := range []string{"before_selection", "after_selection"} {
		t.Run(kind, func(t *testing.T) {
			h, store, calls := sharedPromptFixture(t)
			var session promptguard.ProbeSession
			if kind == "after_selection" {
				session = h.promptSession(context.Background(), sharedPromptCase())
				if session.Selection.UID != "allowed" || session.Close == nil {
					t.Fatalf("shared diagnosis did not acquire: %+v", session.Selection)
				}
				defer session.Close()
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			if kind == "before_selection" {
				session = h.promptSession(context.Background(), sharedPromptCase())
				if session.Close != nil {
					defer session.Close()
				}
				if session.Selection.UID != "" {
					t.Fatal("failed shared authority fell back to a local account")
				}
			}
			r := session.Probe(context.Background(), nil, false)
			if r.Reason != "account_pool_unavailable" || r.RequestAttempted == nil || *r.RequestAttempted || calls.Load() != 0 || h.cfg.Pool.SharedError() == nil {
				t.Fatalf("failed shared authority did not fence diagnosis: %+v", r)
			}
		})
	}
}
