package codeartsruntime

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"workbuddy2api/internal/credentialstore"
	"workbuddy2api/internal/providers/codearts"
)

// These injected in-memory implementations exist only in tests. The production
// credentialstore package has no memory/plaintext fallback.
type fakeAuthority struct {
	mu         sync.Mutex
	raw        json.RawMessage
	failCommit func(json.RawMessage) bool
}

func (a *fakeAuthority) View(ctx context.Context, key string) (json.RawMessage, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return append(json.RawMessage(nil), a.raw...), nil
}
func (a *fakeAuthority) Update(ctx context.Context, key string, fn func(json.RawMessage) (json.RawMessage, error)) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	next, e := fn(append(json.RawMessage(nil), a.raw...))
	if e != nil {
		return e
	}
	if a.failCommit != nil && a.failCommit(next) {
		return errors.New("injected metadata commit failure")
	}
	a.raw = append(a.raw[:0], next...)
	return nil
}

type fakeSecrets struct {
	mu             sync.Mutex
	values         map[string]credentialstore.Record
	saveAfterError bool
}

func (s *fakeSecrets) Kind() string     { return "test-secure" }
func (s *fakeSecrets) Identity() string { return "test-backend-identity" }
func (s *fakeSecrets) Load(ctx context.Context, ref string) (credentialstore.Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.values[ref]
	if !ok {
		return r, credentialstore.ErrNotFound
	}
	r.Payload = append(json.RawMessage(nil), r.Payload...)
	return r, nil
}
func (s *fakeSecrets) Save(ctx context.Context, ref string, r credentialstore.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r.Payload = append(json.RawMessage(nil), r.Payload...)
	s.values[ref] = r
	if s.saveAfterError {
		s.saveAfterError = false
		return credentialstore.ErrUnavailable
	}
	return nil
}
func (s *fakeSecrets) Delete(ctx context.Context, ref string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.values, ref)
	return nil
}

type fakeProtocol struct {
	now          time.Time
	credential   codearts.Credential
	subject      codearts.VerifiedSubject
	refreshes    atomic.Int32
	chats        atomic.Int32
	refresh      func(context.Context, codearts.Credential) (codearts.Credential, error)
	chat         func(context.Context, codearts.Credential, codearts.ChatRequest) (io.ReadCloser, error)
	verifyError  error
	continuation bool
	sessionSeq   atomic.Int32
}

func (p *fakeProtocol) NewOAuthSession(uri string) (*codearts.OAuthSession, error) {
	id, e := randomID("session_")
	if e != nil {
		return nil, e
	}
	return &codearts.OAuthSession{ID: id, AuthorizeURL: "https://example.invalid/authorize", RedirectURI: uri, ExpiresAt: p.now.Add(time.Hour)}, nil
}
func (p *fakeProtocol) CompleteOAuth(ctx context.Context, s *codearts.OAuthSession, callback string) (codearts.Credential, error) {
	if p.continuation && callback == "first" {
		return codearts.Credential{}, &codearts.CallbackContinuationError{AuthorizeURL: "https://example.invalid/continue"}
	}
	return p.credential, nil
}
func (p *fakeProtocol) VerifySubject(context.Context, codearts.Credential) (codearts.VerifiedSubject, error) {
	return p.subject, p.verifyError
}
func (p *fakeProtocol) Refresh(ctx context.Context, c codearts.Credential) (codearts.Credential, error) {
	p.refreshes.Add(1)
	if p.refresh != nil {
		return p.refresh(ctx, c)
	}
	c.AccessKey = "rotated-access"
	c.RefreshToken = "rotated-one-time"
	c.ExpiresAt = p.now.Add(time.Hour)
	return c, nil
}
func (p *fakeProtocol) ChatStream(ctx context.Context, c codearts.Credential, request codearts.ChatRequest) (io.ReadCloser, error) {
	p.chats.Add(1)
	if p.chat != nil {
		return p.chat(ctx, c, request)
	}
	return io.NopCloser(strings.NewReader("data: [DONE]\n\n")), nil
}

func testCredential(now time.Time) codearts.Credential {
	return codearts.Credential{AccessKey: "access-private", SecretKey: "private-do-not-store", SecurityToken: "sts-private", RefreshToken: "once-private", ClientID: "client", PKCEVerifier: "verifier-private", DPoPPrivateJWK: codearts.PrivateJWK{D: "private-jwk"}, ExpiresAt: now.Add(time.Hour)}
}
func testRuntime(t *testing.T, a *fakeAuthority, secrets *fakeSecrets, p *fakeProtocol) *Runtime {
	t.Helper()
	r, e := New(Options{Authority: a, Secrets: secrets, ProtocolFactory: func(context.Context, string, string) (Protocol, error) { return p, nil }, Now: func() time.Time { return p.now }, RefreshTimeout: time.Second})
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if e := r.Shutdown(ctx); e != nil {
			t.Errorf("shutdown: %v", e)
		}
	})
	return r
}
func fixtures() (*fakeAuthority, *fakeSecrets, *fakeProtocol) {
	now := time.Date(2026, 12, 8, 1, 0, 0, 0, time.UTC)
	return &fakeAuthority{}, &fakeSecrets{values: map[string]credentialstore.Record{}}, &fakeProtocol{now: now, credential: testCredential(now), subject: codearts.VerifiedSubject{Subject: "principal", Tenant: "tenant", Scope: "verified-sts-authority"}}
}
func seedAccount(t *testing.T, r *Runtime, p *fakeProtocol, id string, nearExpiry bool) {
	t.Helper()
	cred := p.credential
	if nearExpiry {
		cred.ExpiresAt = p.now.Add(time.Minute)
	}
	raw, _ := json.Marshal(cred)
	ref := "codearts/accounts/" + id
	if e := r.opts.Secrets.Save(context.Background(), ref, credentialstore.Record{Version: 1, Generation: 1, AttemptID: "fixture", Payload: raw}); e != nil {
		t.Fatal(e)
	}
	if e := r.update(context.Background(), func(s *runtimeState) error {
		s.Accounts[id] = &accountRecord{Account: Account{ID: id, Provider: "codearts", Subject: id, Tenant: "tenant", Scope: "authority", CredentialRef: ref, Enabled: true, Models: []string{"shared-model", "other-model"}, State: "ready", Generation: 1, ExpiresAt: cred.ExpiresAt, CreatedAt: p.now}}
		return nil
	}); e != nil {
		t.Fatal(e)
	}
}

func TestLoginProxyContinuationAndCleanup(t *testing.T) {
	for _, action := range []string{"success", "failure", "expiry", "shutdown", "retry"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, secrets, p := fixtures()
				p.continuation = true
				r := testRuntime(t, a, secrets, p)
				ctx := context.Background()
				login, err := r.BeginLogin(ctx, "http://127.0.0.1:32123/callback")
				if err != nil {
					t.Fatal(err)
				}
				var calls atomic.Int32
				r.opts.ReleaseLoginProxy = func(id string) error {
					if id != login.SessionID {
						t.Error("wrong session released")
					}
					if calls.Add(1) == 1 && action == "retry" {
						return ErrUnavailable
					}
					return nil
				}
				v, err := r.CompleteLogin(ctx, login.SessionID, "first", "", nil)
				if err != nil || v.Status != "continue" || calls.Load() != 0 {
					t.Fatalf("continuation lost proxy: %v", err)
				}
				want := int32(1)
				switch action {
				case "expiry":
					time.Sleep(time.Hour + time.Second)
					synctest.Wait()
				case "shutdown":
					if err := r.Shutdown(ctx); err != nil {
						t.Fatal(err)
					}
				default:
					if action == "failure" {
						p.verifyError = ErrLogin
					}
					v, err = r.CompleteLogin(ctx, login.SessionID, "code", "", nil)
					if action == "failure" && !errors.Is(err, ErrLogin) ||
						action != "failure" && (err != nil || v.Status != "done") {
						t.Fatalf("unexpected login result: %s %v", v.Status, err)
					}
					if action == "retry" {
						want = 2
						if _, err := r.BeginLogin(ctx, "http://127.0.0.1:32123/callback"); err != nil {
							t.Fatal(err)
						}
					}
				}
				if calls.Load() != want {
					t.Fatalf("got %d releases, want %d", calls.Load(), want)
				}
				if _, err := r.CompleteLogin(ctx, login.SessionID, "code", "", nil); err == nil {
					t.Fatal("consumed session remained usable")
				}
			})
		})
	}
}

func TestLoginProxyOutlivesCancelledWaiter(t *testing.T) {
	a, secrets, p := fixtures()
	r := testRuntime(t, a, secrets, p)
	login, err := r.BeginLogin(context.Background(), "http://127.0.0.1:32123/callback")
	if err != nil {
		t.Fatal(err)
	}
	gate := make(chan struct{})
	r.opts.ProtocolFactory = func(_ context.Context, id, purpose string) (Protocol, error) {
		<-gate
		return p, nil
	}
	var released atomic.Int32
	r.opts.ReleaseLoginProxy = func(string) error { released.Add(1); return nil }
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = r.CompleteLogin(ctx, login.SessionID, "code", "", nil)
	if !errors.Is(err, context.Canceled) || released.Load() != 0 {
		t.Error("waiter cancellation released the worker's proxy")
	}
	close(gate)
	if err := r.Shutdown(context.Background()); err != nil || released.Load() != 1 {
		t.Fatalf("worker cleanup: %v, releases %d", err, released.Load())
	}
}

func TestRegistrationContinuationAndVerifiedDeduplication(t *testing.T) {
	a, s, p := fixtures()
	p.continuation = true
	r := testRuntime(t, a, s, p)
	ctx := context.Background()
	login, e := r.BeginLogin(ctx, "http://127.0.0.1:32123/callback")
	if e != nil {
		t.Fatal(e)
	}
	continued, e := r.CompleteLogin(ctx, login.SessionID, "first", "label", []string{"shared-model"})
	if e != nil || continued.Status != "continue" {
		t.Fatalf("expected continuation: %v", e)
	}
	result, e := r.CompleteLogin(ctx, login.SessionID, "code", "label", []string{"shared-model"})
	if e != nil {
		t.Fatal(e)
	}
	if result.Status != "done" || result.Account == nil || result.Account.Enabled || !strings.HasPrefix(result.AccountID, "ca_") {
		t.Fatal("unexpected account registration metadata")
	}
	if _, e = r.CompleteLogin(ctx, login.SessionID, "code", "", nil); !errors.Is(e, ErrLogin) {
		t.Fatal("authorization session was consumed more than once")
	}
	second, e := r.BeginLogin(ctx, "http://127.0.0.1:32123/callback")
	if e != nil {
		t.Fatal(e)
	}
	updated, e := r.CompleteLogin(ctx, second.SessionID, "second-code", "", []string{"shared-model"})
	if e != nil {
		t.Fatal(e)
	}
	if updated.AccountID != result.AccountID || updated.Account.Generation != 2 {
		t.Fatal("verified same-subject login did not update the existing identity")
	}
	accounts, e := r.List(ctx)
	if e != nil || len(accounts) != 1 {
		t.Fatal("duplicate identities registered")
	}
	meta, _ := a.View(ctx, stateKey)
	for _, secret := range []string{"private-do-not-store", "once-private", "verifier-private", "private-jwk", "sts-private"} {
		if strings.Contains(string(meta), secret) {
			t.Fatal("secret persisted in metadata authority")
		}
	}
}

func TestUnverifiedIdentityCannotRegister(t *testing.T) {
	a, s, p := fixtures()
	p.verifyError = errors.New("identity not verified")
	r := testRuntime(t, a, s, p)
	login, e := r.BeginLogin(context.Background(), "http://127.0.0.1/callback")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = r.CompleteLogin(context.Background(), login.SessionID, "code", "", nil); !errors.Is(e, ErrLogin) {
		t.Fatal("unverified subject registered")
	}
	accounts, _ := r.List(context.Background())
	if len(accounts) != 0 || len(s.values) != 0 {
		t.Fatal("unverified login changed account storage")
	}
}

func TestCrossInstanceRefreshCommitsIntentBeforeSTS(t *testing.T) {
	a, s, p := fixtures()
	r1 := testRuntime(t, a, s, p)
	r2 := testRuntime(t, a, s, p)
	id := "ca_refresh"
	seedAccount(t, r1, p, id, true)
	started := make(chan struct{})
	release := make(chan struct{})
	p.refresh = func(ctx context.Context, c codearts.Credential) (codearts.Credential, error) {
		state, e := r1.view(ctx)
		if e != nil || state.Accounts[id].Refresh == nil {
			t.Error("STS started without a committed refresh intent")
		}
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
			return codearts.Credential{}, ctx.Err()
		}
		c.AccessKey = "rotated"
		c.ExpiresAt = p.now.Add(time.Hour)
		return c, nil
	}
	results := make(chan error, 2)
	go func() { _, e := r1.credentials(context.Background(), id); results <- e }()
	<-started
	go func() { _, e := r2.credentials(context.Background(), id); results <- e }()
	close(release)
	for range 2 {
		if e := <-results; e != nil {
			t.Fatal(e)
		}
	}
	if p.refreshes.Load() != 1 {
		t.Fatal("one-time refresh was consumed more than once")
	}
	state, _ := r1.view(context.Background())
	if state.Accounts[id].Generation != 2 || state.Accounts[id].Refresh != nil {
		t.Fatal("refresh generation not committed")
	}
}

func TestRefreshSaveBeforeMetadataCommitRecoversWithoutReplay(t *testing.T) {
	a, s, p := fixtures()
	r := testRuntime(t, a, s, p)
	id := "ca_recover"
	seedAccount(t, r, p, id, true)
	failed := false
	a.failCommit = func(raw json.RawMessage) bool {
		var state runtimeState
		_ = json.Unmarshal(raw, &state)
		acc := state.Accounts[id]
		if acc != nil && acc.Generation == 2 && acc.Refresh == nil && !failed {
			failed = true
			return true
		}
		return false
	}
	if _, e := r.credentials(context.Background(), id); !errors.Is(e, ErrAuthority) {
		t.Fatalf("expected injected metadata commit error: %v", e)
	}
	if _, e := r.credentials(context.Background(), id); e != nil {
		t.Fatal(e)
	}
	if p.refreshes.Load() != 1 {
		t.Fatal("reconciliation replayed an already-consumed refresh token")
	}
	state, _ := r.view(context.Background())
	if state.Accounts[id].Generation != 2 || state.Accounts[id].Refresh != nil {
		t.Fatal("saved secret was not reconciled")
	}
}

func TestUncertainRefreshNeverReplaysAndUsesOnlyUnexpiredSTS(t *testing.T) {
	a, s, p := fixtures()
	r := testRuntime(t, a, s, p)
	id := "ca_uncertain"
	seedAccount(t, r, p, id, true)
	p.refresh = func(context.Context, codearts.Credential) (codearts.Credential, error) {
		return codearts.Credential{}, &codearts.Error{Kind: codearts.KindTransport, UnknownResult: true}
	}
	for range 2 {
		if _, e := r.credentials(context.Background(), id); e != nil {
			t.Fatal(e)
		}
	}
	if p.refreshes.Load() != 1 {
		t.Fatal("unknown STS result was blindly replayed")
	}
	state, _ := r.view(context.Background())
	if state.Accounts[id].State != "refresh_uncertain" {
		t.Fatal("uncertain state not durable")
	}
	p.now = p.now.Add(2 * time.Minute)
	if _, e := r.credentials(context.Background(), id); !errors.Is(e, ErrRefreshUncertain) {
		t.Fatalf("expired uncertain temporary credential was accepted: %v", e)
	}
}

func TestExpiredPendingIntentRecoversConservatively(t *testing.T) {
	a, s, p := fixtures()
	r := testRuntime(t, a, s, p)
	id := "ca_crash"
	seedAccount(t, r, p, id, true)
	if e := r.update(context.Background(), func(state *runtimeState) error {
		state.Accounts[id].Refresh = &refreshIntent{AttemptID: "lost-process", From: 1, To: 2, Deadline: p.now.Add(-time.Second), Phase: "pending"}
		return nil
	}); e != nil {
		t.Fatal(e)
	}
	if _, e := r.credentials(context.Background(), id); e != nil {
		t.Fatal(e)
	}
	if p.refreshes.Load() != 0 {
		t.Fatal("crashed exchange was replayed")
	}
	state, _ := r.view(context.Background())
	if state.Accounts[id].State != "refresh_uncertain" {
		t.Fatal("lost process intent not marked uncertain")
	}
}

func TestCancellationAndShutdownTrackRefreshCommit(t *testing.T) {
	a, s, p := fixtures()
	r := testRuntime(t, a, s, p)
	id := "ca_shutdown"
	seedAccount(t, r, p, id, true)
	started := make(chan struct{})
	release := make(chan struct{})
	p.refresh = func(ctx context.Context, c codearts.Credential) (codearts.Credential, error) {
		close(started)
		<-release
		c.ExpiresAt = p.now.Add(time.Hour)
		return c, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	wait := make(chan error, 1)
	go func() { _, e := r.credentials(ctx, id); wait <- e }()
	<-started
	cancel()
	if e := <-wait; !errors.Is(e, context.Canceled) {
		t.Fatal("waiter cancellation was not returned")
	}
	short, stop := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer stop()
	if e := r.Shutdown(short); !errors.Is(e, context.DeadlineExceeded) {
		t.Fatal("shutdown ignored an in-flight refresh")
	}
	close(release)
	long, done := context.WithTimeout(context.Background(), time.Second)
	defer done()
	if e := r.Shutdown(long); e != nil {
		t.Fatal(e)
	}
	state, _ := r.view(context.Background())
	if state.Accounts[id].Generation != 2 {
		t.Fatal("HTTP cancellation interrupted secret persistence")
	}
}

func TestPoolPermissionsAffinityAndDeletionTombstone(t *testing.T) {
	a, s, p := fixtures()
	r := testRuntime(t, a, s, p)
	seedAccount(t, r, p, "ca_one", false)
	seedAccount(t, r, p, "ca_two", false)
	allow := map[string]bool{"ca_one": true}
	models, e := r.Models(context.Background(), allow)
	if e != nil || len(models) != 2 || models[0].Provider != "codearts" {
		t.Fatal("unexpected permitted model list")
	}
	first, e := r.PickLeaseWithAffinity(context.Background(), "shared-model", allow, "stable-conversation")
	if e != nil {
		t.Fatal(e)
	}
	if _, e := r.PickLeaseWithAffinity(context.Background(), "shared-model", nil, "stable-conversation"); !errors.Is(e, ErrBusy) {
		t.Fatal("busy affinity moved to another account")
	}
	if e := first.Release(context.Background()); e != nil {
		t.Fatal(e)
	}
	second, e := r.PickLeaseWithAffinity(context.Background(), "shared-model", nil, "stable-conversation")
	if e != nil {
		t.Fatal(e)
	}
	if second.Account.ID != "ca_one" || second.ConversationID == "" {
		t.Fatal("affinity identity changed")
	}
	if e := second.Release(context.Background()); e != nil {
		t.Fatal(e)
	}
	if e := r.Delete(context.Background(), "ca_one"); e != nil {
		t.Fatal(e)
	}
	if _, e := r.PickLeaseWithAffinity(context.Background(), "shared-model", nil, "stable-conversation"); !errors.Is(e, ErrUnavailable) {
		t.Fatal("deleted affinity was resurrected")
	}
	state, _ := r.view(context.Background())
	if state.Accounts["ca_one"].DeletedAt == nil {
		t.Fatal("deletion tombstone missing")
	}
	if _, e := s.Load(context.Background(), "codearts/accounts/ca_one"); !errors.Is(e, credentialstore.ErrNotFound) {
		t.Fatal("secret retained after delete")
	}
}

func TestModelPermissionDoesNotDisableOtherModels(t *testing.T) {
	a, s, p := fixtures()
	r := testRuntime(t, a, s, p)
	seedAccount(t, r, p, "ca_models", false)
	if e := r.ReportFailure(context.Background(), "ca_models", "shared-model", &codearts.Error{Kind: codearts.KindModelPermission, Scope: codearts.ScopeAccountModel}); e != nil {
		t.Fatal(e)
	}
	if _, e := r.PickLease(context.Background(), "shared-model", nil); !errors.Is(e, ErrUnavailable) {
		t.Fatal("denied account/model was still selected")
	}
	l, e := r.PickLease(context.Background(), "other-model", nil)
	if e != nil {
		t.Fatal("one denied model disabled unrelated models")
	}
	defer l.Release(context.Background())
	models, _ := r.Models(context.Background(), nil)
	if len(models) != 1 || models[0].NativeID != "other-model" {
		t.Fatal("denied model remains advertised")
	}
}

func TestChatRefreshIsSameAccountAndAtMostOnce(t *testing.T) {
	a, s, p := fixtures()
	r := testRuntime(t, a, s, p)
	seedAccount(t, r, p, "ca_chat", false)
	calls := 0
	p.chat = func(ctx context.Context, c codearts.Credential, req codearts.ChatRequest) (io.ReadCloser, error) {
		calls++
		if req.ChatID == "" || req.ChatID == req.TraceID {
			t.Error("stable conversation ID replaced with per-request trace")
		}
		return nil, &codearts.Error{Kind: codearts.KindAuthExpired, Action: codearts.ActionRefresh, HTTPStatus: 401}
	}
	l, e := r.PickLeaseWithAffinity(context.Background(), "shared-model", nil, "conversation")
	if e != nil {
		t.Fatal(e)
	}
	defer l.Release(context.Background())
	_, e = l.ChatStream(context.Background(), map[string]any{"messages": []any{map[string]any{"role": "user", "content": "test"}}}, "per-request-trace")
	if e == nil || calls != 2 || p.refreshes.Load() != 1 {
		t.Fatal("classified auth expiry was not limited to one refresh/re-sign")
	}
}

func TestSerialAuthorityDurabilityAndExclusiveOwner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "codearts-metadata.json")
	a, e := NewFileAuthority(path)
	if e != nil {
		t.Fatal(e)
	}
	if _, e := NewFileAuthority(path); e == nil {
		t.Fatal("serial authority allowed a second process owner")
	}
	if e := a.Update(context.Background(), stateKey, func(json.RawMessage) (json.RawMessage, error) { return json.RawMessage(`{"version":1}`), nil }); e != nil {
		t.Fatal(e)
	}
	if e := a.Close(); e != nil {
		t.Fatal(e)
	}
	b, e := NewFileAuthority(path)
	if e != nil {
		t.Fatal(e)
	}
	defer b.Close()
	raw, e := b.View(context.Background(), stateKey)
	if e != nil || string(raw) != `{"version":1}` {
		t.Fatal("serial authority did not recover persisted metadata")
	}
}

func TestRenewalKeepsLongStreamAdmissionPastOriginalTTL(t *testing.T) {
	a, s, p := fixtures()
	r := testRuntime(t, a, s, p)
	seedAccount(t, r, p, "ca_long", false)
	l, e := r.PickLease(context.Background(), "shared-model", nil)
	if e != nil {
		t.Fatal(e)
	}
	defer l.Release(context.Background())
	p.now = p.now.Add(50 * time.Second)
	if e := l.renew(context.Background()); e != nil {
		t.Fatal(e)
	}
	p.now = p.now.Add(20 * time.Second)
	if _, e := r.PickLease(context.Background(), "shared-model", nil); !errors.Is(e, ErrBusy) {
		t.Fatal("long lease reused after its original fixed TTL despite renewal")
	}
}

func TestMissingSerialMetadataFailsClosedAfterInitialization(t *testing.T) {
	path := filepath.Join(t.TempDir(), "metadata.json")
	a, e := NewFileAuthority(path)
	if e != nil {
		t.Fatal(e)
	}
	defer a.Close()
	if e := a.Update(context.Background(), stateKey, func(json.RawMessage) (json.RawMessage, error) { return json.RawMessage(`{"version":1}`), nil }); e != nil {
		t.Fatal(e)
	}
	if e := os.Remove(path); e != nil {
		t.Fatal(e)
	}
	if _, e := a.View(context.Background(), stateKey); !errors.Is(e, ErrAuthority) {
		t.Fatal("missing authoritative metadata silently initialized an empty registry")
	}
}

func TestInvalidAuthoritySchemaDoesNotBecomeEmptyRegistry(t *testing.T) {
	a, s, p := fixtures()
	r := testRuntime(t, a, s, p)
	a.mu.Lock()
	a.raw = json.RawMessage(`{}`)
	a.mu.Unlock()
	if _, e := r.List(context.Background()); !errors.Is(e, ErrAuthority) {
		t.Fatal("invalid schema was interpreted as an empty account registry")
	}
}

func TestSecretSaveAmbiguityReconcilesWithoutSecondSTS(t *testing.T) {
	a, s, p := fixtures()
	r := testRuntime(t, a, s, p)
	seedAccount(t, r, p, "ca_secret_ambiguous", true)
	s.mu.Lock()
	s.saveAfterError = true
	s.mu.Unlock()
	if _, e := r.credentials(context.Background(), "ca_secret_ambiguous"); !errors.Is(e, ErrRefreshUncertain) {
		t.Fatalf("expected uncertain save: %v", e)
	}
	if _, e := r.credentials(context.Background(), "ca_secret_ambiguous"); e != nil {
		t.Fatal(e)
	}
	if p.refreshes.Load() != 1 {
		t.Fatal("save ambiguity replayed a one-time refresh")
	}
}

func TestLifecycleTrackRemainsActiveAfterWaiterCancellation(t *testing.T) {
	a, s, p := fixtures()
	var tracked atomic.Int32
	r, e := New(Options{Authority: a, Secrets: s, ProtocolFactory: func(context.Context, string, string) (Protocol, error) { return p, nil }, Now: func() time.Time { return p.now }, RefreshTimeout: time.Second, Track: func() func() { tracked.Add(1); return func() { tracked.Add(-1) } }})
	if e != nil {
		t.Fatal(e)
	}
	seedAccount(t, r, p, "ca_lifecycle", true)
	started := make(chan struct{})
	release := make(chan struct{})
	p.refresh = func(ctx context.Context, c codearts.Credential) (codearts.Credential, error) {
		close(started)
		<-release
		c.ExpiresAt = p.now.Add(time.Hour)
		return c, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, e := r.credentials(ctx, "ca_lifecycle"); done <- e }()
	<-started
	cancel()
	<-done
	if tracked.Load() != 1 {
		t.Fatal("host lifecycle lost detached refresh after HTTP cancellation")
	}
	close(release)
	shutdown, cancelShutdown := context.WithTimeout(context.Background(), time.Second)
	defer cancelShutdown()
	if e := r.Shutdown(shutdown); e != nil {
		t.Fatal(e)
	}
	if tracked.Load() != 0 {
		t.Fatal("host lifecycle track was not released after durable refresh")
	}
}
