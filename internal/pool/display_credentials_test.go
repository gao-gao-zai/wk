package pool

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
)

func waitDisplayCredentialBatch(t *testing.T, p *Pool, readers int) *displayCredentialBatch {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		p.displayReads.mu.Lock()
		b := p.displayReads.pending
		ready := b != nil && b.readers == readers
		p.displayReads.mu.Unlock()
		if ready {
			return b
		}
		select {
		case <-deadline.C:
			t.Fatal("credential readers did not join the pending batch")
			return nil
		case <-tick.C:
		}
	}
}

func TestDisplayCredentialsCoalescesQueuedReaders(t *testing.T) {
	p := modelTestPool(&auth.Auth{UID: "A"})
	p.mu.local.Lock()
	locked := true
	defer func() {
		if locked {
			p.mu.local.Unlock()
		}
	}()
	const readers = 32
	type result struct {
		entries map[string]*entry
		err     error
	}
	results := make(chan result, readers)
	for i := 0; i < readers; i++ {
		go func() {
			entries, err := p.displayCredentials(t.Context())
			results <- result{entries, err}
		}()
	}
	waitDisplayCredentialBatch(t, p, readers)
	latest := &auth.Auth{UID: "A", Nickname: "current"}
	p.byUID["A"].a = latest
	p.byUID["A"].credentialGeneration = 7
	p.byUID["A"].credits = 1234
	p.mu.local.Unlock()
	locked = false
	var first *entry
	for i := 0; i < readers; i++ {
		select {
		case got := <-results:
			if got.err != nil || len(got.entries) != 1 {
				t.Fatalf("credential capture failed: %v", got.err)
			}
			e := got.entries["A"]
			if e.a != latest || e.credentialGeneration != 7 || e.credits != 0 {
				t.Fatal("capture did not preserve the current credential reference and generation only")
			}
			if first == nil {
				first = e
			} else if first != e {
				t.Fatal("queued readers did not share one credential-reference capture")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("queued capture did not complete")
		}
	}
	// A later call must capture the new mapping, never reuse the sealed batch.
	p.mu.local.Lock()
	p.byUID["A"].a = &auth.Auth{UID: "A", Nickname: "later"}
	p.byUID["A"].credentialGeneration = 8
	p.mu.local.Unlock()
	got, err := p.displayCredentials(t.Context())
	if err != nil || got["A"] == first || got["A"].credentialGeneration != 8 || got["A"].a.Snapshot().Nickname != "later" {
		t.Fatal("later display reused an old credential capture")
	}
}

func TestDisplayCredentialsCancellationKeepsOnePendingWorker(t *testing.T) {
	p := modelTestPool(&auth.Auth{UID: "A"})
	p.mu.local.Lock()
	locked := true
	defer func() {
		if locked {
			p.mu.local.Unlock()
		}
	}()
	var first *displayCredentialBatch
	for i := 0; i < 16; i++ {
		ctx, cancel := context.WithCancel(t.Context())
		result := make(chan error, 1)
		go func() { _, err := p.displayCredentials(ctx); result <- err }()
		b := waitDisplayCredentialBatch(t, p, 1)
		if first == nil {
			first = b
		} else if b != first {
			cancel()
			t.Fatal("canceled callers accumulated blocked capture workers")
		}
		cancel()
		select {
		case err := <-result:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled capture returned %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("canceled display waited for the authority mutex")
		}
	}
	p.mu.local.Unlock()
	locked = false
	select {
	case <-first.done:
		if first.entries != nil {
			t.Fatal("abandoned batch unnecessarily retained credentials")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("abandoned capture worker did not retire after lock release")
	}
	if got, err := p.displayCredentials(t.Context()); err != nil || len(got) != 1 {
		t.Fatal("abandoned batch prevented the next fresh capture")
	}
}

func TestDisplayCredentialsCancellationIsPerCaller(t *testing.T) {
	p := modelTestPool(&auth.Auth{UID: "A"})
	p.mu.local.Lock()
	locked := true
	defer func() {
		if locked {
			p.mu.local.Unlock()
		}
	}()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	canceled := make(chan error, 1)
	success := make(chan error, 1)
	go func() { _, err := p.displayCredentials(ctx); canceled <- err }()
	go func() { _, err := p.displayCredentials(t.Context()); success <- err }()
	waitDisplayCredentialBatch(t, p, 2)
	cancel()
	select {
	case err := <-canceled:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled reader returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled reader did not leave its shared batch")
	}
	p.mu.local.Unlock()
	locked = false
	select {
	case err := <-success:
		if err != nil {
			t.Fatalf("one caller canceled another reader's capture: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("remaining display reader did not complete")
	}
}

func TestReadDisplaySharedPreservesLocalCredentialFreshness(t *testing.T) {
	_, p, _, _ := sharedTestPools(t)
	a := p.byUID["A"].a
	// The fixture's credential path does not exist. The attached in-memory
	// reference is authoritative for this generation and must not be discarded.
	a.ApplyRefresh("offline-test-only", "offline-refresh-only", "workbuddy.ai", 4102444800)
	out, err := p.ReadDisplay(t.Context(), "m")
	if err != nil || len(out.Accounts) != 1 {
		t.Fatalf("display failed with current in-memory credentials: %v", err)
	}
	st := out.Accounts[0]
	if st.TokenExpiresAt != 4102444800 || !st.HasRefresh || st.Region != auth.RegionGlobal {
		t.Fatal("display lost an in-memory credential refresh")
	}
	if p.byUID["A"].a != a {
		t.Fatal("display replaced the authoritative credential mapping")
	}
}

func TestReadDisplaySharedCredentialGenerationReloadsFile(t *testing.T) {
	_, p, store, _ := sharedTestPools(t)
	local := p.byUID["A"]
	path := filepath.Join(t.TempDir(), "updated-auth.json")
	if err := os.WriteFile(path, []byte(`{"uid":"A","accessToken":"offline-test-only","refreshToken":"offline-refresh-only","nickname":"updated","domain":"workbuddy.ai","expiresAt":4102444800}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := store.Update(t.Context(), "pool/runtime", func(raw json.RawMessage) (json.RawMessage, error) {
		var state sharedState
		if err := json.Unmarshal(raw, &state); err != nil {
			return nil, err
		}
		a := state.Accounts["A"]
		a.CredentialGeneration++
		state.Version = 2
		a.CredentialPath = path
		state.Accounts["A"] = a
		return json.Marshal(state)
	}); err != nil {
		t.Fatal(err)
	}
	out, err := p.ReadDisplay(t.Context(), "m")
	if err != nil || len(out.Accounts) != 1 {
		t.Fatalf("display failed to reload updated generation: %v", err)
	}
	st := out.Accounts[0]
	if st.Nickname != "updated" || st.TokenExpiresAt != 4102444800 || !st.HasRefresh || st.Region != auth.RegionGlobal {
		t.Fatal("display reused a credential from a different generation")
	}
	if p.byUID["A"] != local || local.credentialGeneration != 0 {
		t.Fatal("display changed local authority while reloading display credentials")
	}
}

func TestReadDisplaySharedRejectsFenceDuringCredentialWait(t *testing.T) {
	_, p, _, _ := sharedTestPools(t)
	p.mu.local.Lock()
	locked := true
	defer func() {
		if locked {
			p.mu.local.Unlock()
		}
	}()
	type result struct {
		out DisplaySnapshot
		err error
	}
	results := make(chan result, 1)
	go func() {
		out, err := p.ReadDisplay(t.Context(), "m")
		results <- result{out, err}
	}()
	waitDisplayCredentialBatch(t, p, 1)
	fenced := errors.New("synthetic authority failure")
	p.shared.Load().fault.Store(&sharedFailure{err: fenced})
	p.mu.local.Unlock()
	locked = false
	select {
	case got := <-results:
		if !errors.Is(got.err, fenced) || got.out.Total != 0 || !got.out.SampledAt.IsZero() {
			t.Fatal("display returned success after an authority failure fence")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("fenced display did not complete")
	}
}
