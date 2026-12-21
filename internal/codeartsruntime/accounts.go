package codeartsruntime

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"workbuddy2api/internal/credentialstore"
	"workbuddy2api/internal/providers/codearts"
)

func randomID(prefix string) (string, error) {
	var b [20]byte
	if _, e := rand.Read(b[:]); e != nil {
		return "", ErrUnavailable
	}
	return prefix + hex.EncodeToString(b[:]), nil
}
func cloneAccount(a Account) Account {
	// Adapter support is available to existing accounts without rewriting their
	// credential generation. Individual model vision support remains upstream.
	a.Capabilities.Images = true
	a.Capabilities.Balance = true
	a.Capabilities.SignIn = true
	a.Models = append([]string{}, a.Models...)
	a.ManualModels = append([]string{}, a.ManualModels...)
	a.DiscoveredModels = codearts.CloneModelInfos(a.DiscoveredModels)
	a.ModelDiscovery.Sources = append([]ModelSourceState{}, a.ModelDiscovery.Sources...)
	for i := range a.ModelDiscovery.Sources {
		a.ModelDiscovery.Sources[i].Models = codearts.CloneModelInfos(a.ModelDiscovery.Sources[i].Models)
	}
	return a
}
func normalizeModels(in []string) ([]string, error) {
	return normalizeModelIDs(in, 200)
}
func normalizeModelIDs(in []string, limit int) ([]string, error) {
	if len(in) > limit {
		return nil, ErrModels
	}
	seen := map[string]bool{}
	out := []string{}
	for _, m := range in {
		m = strings.TrimSpace(m)
		if m == "" || len(m) > 160 || strings.ContainsAny(m, "/\\\r\n\x00") {
			return nil, ErrModels
		}
		if !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}
	sort.Strings(out)
	return out, nil
}
func validLabel(label string) bool {
	return len(label) <= 200 && !strings.ContainsAny(label, "\r\n\x00")
}

// ValidatePatch performs the same input-only validation as Update without
// changing account state. HTTP handlers may call it before changing group state.
func ValidatePatch(patch Patch) error {
	if patch.Label != nil && !validLabel(*patch.Label) {
		return ErrUnavailable
	}
	if patch.Models != nil {
		_, err := normalizeModels(*patch.Models)
		return err
	}
	return nil
}
func hasModel(a Account, m string) bool {
	for _, id := range a.Models {
		if id == m {
			return true
		}
	}
	return false
}

func (r *Runtime) List(ctx context.Context) ([]Account, error) {
	s, e := r.view(ctx)
	if e != nil {
		return nil, e
	}
	out := []Account{}
	for _, a := range s.Accounts {
		if a.DeletedAt == nil {
			out = append(out, cloneAccount(a.Account))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}
func (r *Runtime) Get(ctx context.Context, id string) (Account, error) {
	s, e := r.view(ctx)
	if e != nil {
		return Account{}, e
	}
	a := s.Accounts[id]
	if a == nil || a.DeletedAt != nil {
		return Account{}, ErrNotFound
	}
	return cloneAccount(a.Account), nil
}
func (r *Runtime) Models(ctx context.Context, allow map[string]bool) ([]Model, error) {
	state, e := r.view(ctx)
	if e != nil {
		return nil, e
	}
	out := []Model{}
	seen := map[string]bool{}
	for _, a := range state.Accounts {
		if a.DeletedAt != nil || !a.Enabled || allow != nil && !allow[a.ID] || a.State == "pending_credential" || a.State == "credential_error" || a.State == "refresh_rejected" {
			continue
		}
		for _, m := range a.Models {
			if !seen[m] && !a.ModelBlocked[m] {
				seen[m] = true
				out = append(out, Model{ID: "codearts/" + m, Provider: "codearts", NativeID: m, OwnedBy: "codearts"})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (r *Runtime) BeginLogin(ctx context.Context, redirectURI string) (Login, error) {
	if e := r.start(); e != nil {
		return Login{}, e
	}
	defer r.end()
	p, e := r.protocol(ctx, "", "login")
	if e != nil {
		return Login{}, e
	}
	session, e := p.NewOAuthSession(redirectURI)
	if e != nil || session == nil || session.ID == "" || session.AuthorizeURL == "" {
		return Login{}, ErrLogin
	}
	r.mu.Lock()
	defer func() {
		r.mu.Unlock()
		_ = r.retryLoginReleases()
	}()
	if r.closed {
		return Login{}, ErrClosed
	}
	r.collectIdleLoginsLocked()
	if len(r.logins) >= 100 || r.logins[session.ID] != nil {
		return Login{}, ErrBusy
	}
	r.logins[session.ID] = &loginSession{value: session}
	return Login{SessionID: session.ID, AuthorizeURL: session.AuthorizeURL, ExpiresAt: session.ExpiresAt}, nil
}

// CompleteLogin consumes only the explicitly selected in-memory session. Its
// bounded worker survives the HTTP waiter's cancellation so a consumed code can
// still be safely persisted; Shutdown tracks the entire operation.
func (r *Runtime) CompleteLogin(ctx context.Context, sessionID, callbackURL, label string, models []string) (LoginResult, error) {
	models, e := normalizeModels(models)
	if e != nil || !validLabel(label) {
		return LoginResult{}, ErrModels
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return LoginResult{}, ErrClosed
	}
	s := r.logins[sessionID]
	if s == nil || s.busy || !r.now().Before(s.value.ExpiresAt) {
		r.mu.Unlock()
		return LoginResult{}, ErrLogin
	}
	s.busy = true
	if s.expiry != nil {
		s.expiry.Stop()
	}
	r.wg.Add(1)
	trackDone := r.opts.Track()
	r.mu.Unlock()
	type result struct {
		value LoginResult
		err   error
	}
	done := make(chan result, 1)
	go func() {
		defer r.end()
		defer trackDone()
		opctx, cancel := context.WithTimeout(context.Background(), r.opts.RefreshTimeout)
		defer cancel()
		value, err := r.completeLogin(opctx, s, callbackURL, label, models)
		r.finishLogin(s, err == nil && value.Status == "continue")
		if err == nil && value.Status == "done" {
			// OAuth is already committed. Discovery failure must never make a
			// caller exchange the consumed authorization code again.
			discoveryWait, cancelDiscovery := context.WithTimeout(context.Background(), r.opts.ModelRefreshTimeout+15*time.Second)
			_, _ = r.refreshModels(discoveryWait, value.AccountID, "login", true)
			cancelDiscovery()
			readback, cancelReadback := context.WithTimeout(context.Background(), 10*time.Second)
			if current, getErr := r.Get(readback, value.AccountID); getErr == nil {
				value.Account = &current
			}
			cancelReadback()
		}
		done <- result{value, err}
	}()
	select {
	case res := <-done:
		return res.value, res.err
	case <-ctx.Done():
		return LoginResult{}, ctx.Err()
	}
}

// The worker owns the proxy until exchange and verification finish, even if
// its HTTP waiter leaves. Only a continuation can reuse that identity.
func (r *Runtime) finishLogin(s *loginSession, continuation bool) {
	id := s.value.ID
	r.mu.Lock()
	if remaining := s.value.ExpiresAt.Sub(r.now()); continuation && !r.closed && remaining > 0 {
		s.busy = false
		s.expiry = time.AfterFunc(remaining, func() {
			r.mu.Lock()
			if r.closed || r.logins[id] != s || s.busy {
				r.mu.Unlock()
				return
			}
			delete(r.logins, id)
			r.wg.Add(1)
			r.mu.Unlock()
			defer r.end()
			_ = r.releaseLoginProxy(id)
		})
		r.mu.Unlock()
		return
	}
	delete(r.logins, id)
	r.mu.Unlock()
	_ = r.releaseLoginProxy(id)
}

// Before the first callback a session has no proxy. Idle continuations
// own one until expiry or shutdown. Busy sessions belong to their workers.
func (r *Runtime) collectIdleLoginsLocked() {
	now := r.now()
	for id, s := range r.logins {
		if s.busy || (!r.closed && now.Before(s.value.ExpiresAt)) {
			continue
		}
		if s.expiry != nil {
			s.expiry.Stop()
			r.queueLoginReleaseLocked(id)
		}
		delete(r.logins, id)
	}
}

func (r *Runtime) queueLoginReleaseLocked(id string) {
	if r.pendingLoginReleases == nil {
		r.pendingLoginReleases = make(map[string]bool)
	}
	r.pendingLoginReleases[id] = true
}

// Failure must not turn a committed login into a request to replay its code.
func (r *Runtime) releaseLoginProxy(id string) error {
	if r.opts.ReleaseLoginProxy == nil {
		return nil
	}
	err := r.opts.ReleaseLoginProxy(id)
	if err != nil {
		r.mu.Lock()
		r.queueLoginReleaseLocked(id)
		r.mu.Unlock()
	}
	return err
}

func (r *Runtime) retryLoginReleases() error {
	r.mu.Lock()
	pending := r.pendingLoginReleases
	r.pendingLoginReleases = nil
	r.mu.Unlock()
	var err error
	for id := range pending {
		err = errors.Join(err, r.releaseLoginProxy(id))
	}
	return err
}

func (r *Runtime) completeLogin(ctx context.Context, s *loginSession, callbackURL, label string, models []string) (LoginResult, error) {
	p, e := r.protocol(ctx, s.value.ID, "login")
	if e != nil {
		return LoginResult{}, e
	}
	cred, e := p.CompleteOAuth(ctx, s.value, callbackURL)
	if e != nil {
		var continuation *codearts.CallbackContinuationError
		if errors.As(e, &continuation) {
			return LoginResult{Status: "continue", SessionID: s.value.ID, AuthorizeURL: continuation.AuthorizeURL}, nil
		}
		return LoginResult{}, ErrLogin
	}
	subject, e := p.VerifySubject(ctx, cred)
	if e != nil || strings.TrimSpace(subject.Subject) == "" || strings.TrimSpace(subject.Tenant) == "" || strings.TrimSpace(subject.Scope) == "" || len(subject.Subject) > 512 || len(subject.Tenant) > 512 || len(subject.Scope) > 512 {
		return LoginResult{}, ErrLogin
	}
	if cred.ExpiresAt.IsZero() || !r.now().Before(cred.ExpiresAt) {
		return LoginResult{}, ErrCredential
	}
	id, e := randomID("ca_")
	if e != nil {
		return LoginResult{}, e
	}
	attempt, e := randomID("register_")
	if e != nil {
		return LoginResult{}, e
	}
	// Recover a save-before-commit crash before reserving a replacement. No
	// secret backend operation occurs while holding the shared metadata lock.
	snapshot, e := r.view(ctx)
	if e != nil {
		return LoginResult{}, e
	}
	var metadata *accountRecord
	if s.metadataID != "" {
		metadata = snapshot.Accounts[s.metadataID]
		if !stagedMetadata(metadata) {
			return LoginResult{}, ErrUnavailable
		}
		id = metadata.ID
		if label == "" {
			label = metadata.Label
		}
		if len(models) == 0 {
			models = append([]string{}, metadata.ManualModels...)
		}
	}
	for _, current := range snapshot.Accounts {
		if current.DeletedAt == nil && current.Subject == subject.Subject && current.Tenant == subject.Tenant && current.Scope == subject.Scope && current.InstallAttempt != "" {
			if handoffBlocks(current) {
				return LoginResult{}, ErrHandoff
			}
			if _, err := r.reconcileInstall(ctx, current.ID); err != nil && r.now().Before(current.InstallDeadline) {
				return LoginResult{}, err
			}
		}
	}
	a := Account{ID: id, Provider: "codearts", Subject: subject.Subject, Tenant: subject.Tenant, Scope: subject.Scope, Label: label, Region: "cn-north-4", CredentialRef: credentialRef(id, attempt), Models: models, ManualModels: append([]string{}, models...), DiscoveredModels: []codearts.ModelInfo{}, State: "pending_credential", ExpiresAt: cred.ExpiresAt, Generation: 1, CreatedAt: r.now(), Capabilities: Capabilities{Chat: true, Tools: true, Images: true}}
	if metadata != nil {
		a.SourceRef = metadata.SourceRef
		a.CreatedAt = metadata.CreatedAt
		a.Generation = metadata.Generation + 1
	}
	resumeEnabled := false
	e = r.update(ctx, func(state *runtimeState) error {
		for _, current := range state.Accounts {
			if current.DeletedAt == nil && current.Subject == a.Subject && current.Tenant == a.Tenant && current.Scope == a.Scope {
				if handoffBlocks(current) {
					return ErrHandoff
				}
				if metadata != nil {
					return ErrDuplicate
				}
				if current.InstallAttempt != "" && r.now().Before(current.InstallDeadline) {
					return ErrBusy
				}
				if current.Refresh != nil && current.Refresh.Phase == "pending" && r.now().Before(current.Refresh.Deadline) {
					return ErrBusy
				}
				if err := recoverExpiredEntitlementIntent(current, r.now()); err != nil {
					return err
				}
				if err := inheritDeletedEntitlements(state, current, r.now()); err != nil {
					return err
				}
				// A fresh, verified OAuth grant is the explicit recovery path for an
				// uncertain one-time refresh. Retain identity and administrator state.
				a = cloneAccount(current.Account)
				id = a.ID
				resumeEnabled = a.Enabled
				if current.InstallAttempt != "" {
					resumeEnabled = current.InstallResume
				}
				rememberSecret(current, current.CredentialRef)
				a.Enabled = false
				a.Generation++
				a.CredentialRef = credentialRef(id, attempt)
				a.ExpiresAt = cred.ExpiresAt
				a.State = "pending_credential"
				if label != "" {
					a.Label = label
				}
				if len(models) > 0 {
					a.ManualModels = append([]string{}, models...)
				}
				mergeAccountModels(&a)
				a.ModelDiscovery.NextRefresh = time.Time{}
				current.Account = a
				current.Refresh = nil
				current.RefreshRequired = 0
				current.RefreshFailure = nil
				current.LastFailure = nil
				current.ModelTask = nil
				current.EntitlementTask = nil
				markEntitlementsGenerationChanged(&current.Entitlements, r.now())
				current.NextAllowed = time.Time{}
				current.ModelBlocked = nil
				current.InstallAttempt = attempt
				current.InstallDeadline = r.now().Add(r.opts.RefreshTimeout + 10*time.Second)
				current.InstallResume = resumeEnabled
				current.CommittedAttempt = ""
				rememberSecret(current, a.CredentialRef)
				return nil
			}
		}
		if metadata != nil && !stagedMetadata(state.Accounts[id]) {
			return ErrUnavailable
		}
		if state.Accounts[id] != nil && metadata == nil {
			return ErrDuplicate
		}
		if state.Accounts[id] == nil && len(state.Accounts) >= maxRuntimeAccounts {
			return ErrUnavailable
		}
		created := &accountRecord{Account: a, InstallAttempt: attempt, InstallDeadline: r.now().Add(r.opts.RefreshTimeout + 10*time.Second), SecretRefs: []string{a.CredentialRef}}
		if err := inheritDeletedEntitlements(state, created, r.now()); err != nil {
			return err
		}
		state.Accounts[id] = created
		return nil
	})
	if e != nil {
		return LoginResult{}, e
	}
	raw, e := json.Marshal(cred)
	if e != nil {
		return LoginResult{}, ErrCredential
	}
	secretErr := r.opts.Secrets.Save(ctx, a.CredentialRef, credentialstore.Record{Version: 1, Generation: a.Generation, AttemptID: attempt, Payload: raw})
	// Persistence survives the waiter's cancellation and the OAuth deadline.
	// A late OS write is isolated under its attempt's immutable target.
	commit, cancelCommit := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancelCommit()
	e = r.update(commit, func(state *runtimeState) error {
		current := state.Accounts[id]
		if current != nil && current.DeletedAt == nil && current.CredentialRef == a.CredentialRef && current.Generation == a.Generation && current.CommittedAttempt == attempt {
			a = cloneAccount(current.Account)
			return nil
		}
		if current == nil || current.DeletedAt != nil || current.CredentialRef != a.CredentialRef || current.Generation != a.Generation || current.InstallAttempt != attempt {
			return ErrUnavailable
		}
		if handoffBlocks(current) {
			// A credential install admitted before the handoff pause may finish,
			// but must never restore routing or enable the account afterward.
			current.InstallResume = false
		}
		if secretErr != nil {
			current.State = "credential_error"
		} else {
			current.State = "ready"
			current.Enabled = current.InstallResume
			current.InstallResume = false
			current.CommittedAttempt = attempt
			current.InstallAttempt = ""
			current.InstallDeadline = time.Time{}
		}
		a = cloneAccount(current.Account)
		return nil
	})
	if e != nil {
		r.cleanupSuperseded(id, a.CredentialRef)
		return LoginResult{}, e
	}
	if secretErr != nil {
		return LoginResult{}, ErrCredential
	}
	return LoginResult{Status: "done", AccountID: id, Account: &a}, nil
}

// inheritDeletedEntitlements moves ownership of reward guards in the same
// authority transaction as the new verified publication. Old IDs and their
// provenance remain tombstones; transferred ancestors are never imported again
// after a successor resolves an uncertain outcome.
func inheritDeletedEntitlements(s *runtimeState, target *accountRecord, now time.Time) error {
	merged, previous, err := planDeletedEntitlements(s, target, now)
	if err != nil {
		return err
	}
	target.Entitlements = merged
	for _, recovered := range previous {
		old := s.Accounts[recovered.ID]
		old.Entitlements = recovered.Entitlements
		old.EntitlementTask = recovered.EntitlementTask
		old.EntitlementSuccessorID = target.ID
	}
	return nil
}

// Planning uses private task maps: an unverified receive placeholder may check
// admission without moving guard ownership or recovering the original intent.
func planDeletedEntitlements(s *runtimeState, target *accountRecord, now time.Time) (EntitlementState, []accountRecord, error) {
	ids := []string{}
	for id, old := range s.Accounts {
		// A receiver stores the peer's claimed identity and ledger before it
		// verifies the credential. Revoking that placeholder cannot turn the
		// untrusted ledger into a verified local identity. A completed handoff
		// remains verified even if later OAuth installation clears its commit.
		if old != nil && old.Handoff != nil && old.Handoff.Role == "target" && old.Handoff.Phase != "complete" && old.CommittedAttempt == "" {
			continue
		}
		if old != nil && old.ID != target.ID && old.DeletedAt != nil && old.EntitlementSuccessorID == "" && old.Subject == target.Subject && old.Tenant == target.Tenant && old.Scope == target.Scope {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	merged := target.Entitlements
	previous := make([]accountRecord, 0, len(ids))
	for _, id := range ids {
		old := *s.Accounts[id]
		old.Entitlements.Tasks = make(map[string]RewardTask, len(old.Entitlements.Tasks))
		for key, task := range s.Accounts[id].Entitlements.Tasks {
			old.Entitlements.Tasks[key] = task
		}
		if err := recoverExpiredEntitlementIntent(&old, now); err != nil {
			return EntitlementState{}, nil, err
		}
		if err := mergeInheritedRewardLedger(&merged, old.Entitlements); err != nil {
			return EntitlementState{}, nil, err
		}
		previous = append(previous, old)
	}
	return merged, previous, nil
}

func rewardGuardRank(task RewardTask) int {
	switch task.Status {
	case "unknown", "verification_required":
		return 4
	case "awaiting_confirmation":
		return 3
	case "claimed":
		return 2
	default:
		return 1
	}
}

func mergeInheritedRewardTask(a, b RewardTask) RewardTask {
	selected, other := a, b
	if rewardGuardRank(b) > rewardGuardRank(a) || rewardGuardRank(b) == rewardGuardRank(a) && (b.UpdatedAt.After(a.UpdatedAt) || b.UpdatedAt.Equal(a.UpdatedAt) && b.AttemptID > a.AttemptID) {
		selected, other = b, a
	}
	// An uncertain confirmation must keep its stronger guard: CLAIMED can
	// resolve an uncertain claim but cannot prove that confirmation failed.
	if rewardGuardRank(selected) == 4 && rewardGuardRank(other) == 4 && other.Kind == "confirm" {
		selected.Kind = "confirm"
	}
	if other.NextClaimNotBefore.After(selected.NextClaimNotBefore) {
		selected.NextClaimNotBefore = other.NextClaimNotBefore
	}
	if selected.Claim == nil && other.Claim != nil {
		selected.Claim = other.Claim
	}
	return selected
}

func mergeInheritedRewardLedger(target *EntitlementState, old EntitlementState) error {
	tasks := make(map[string]RewardTask, len(target.Tasks)+len(old.Tasks))
	appendState := func(state EntitlementState) error {
		appendTask := func(key string, task RewardTask) error {
			if key != rewardKey(task.Kind, task.CampaignID) {
				return ErrEntitlements
			}
			if _, err := receiveRewardTask(handoffRewardTask(task)); err != nil {
				return err
			}
			if previous, exists := tasks[key]; exists {
				tasks[key] = mergeInheritedRewardTask(previous, task)
				return nil
			}
			if len(tasks) >= 1000 {
				return ErrEntitlements
			}
			tasks[key] = task
			return nil
		}
		for key, task := range state.Tasks {
			if err := appendTask(key, task); err != nil {
				return err
			}
		}
		if state.LastTask != nil {
			key := rewardKey(state.LastTask.Kind, state.LastTask.CampaignID)
			if _, exists := state.Tasks[key]; !exists {
				return appendTask(key, *state.LastTask)
			}
		}
		return nil
	}
	if err := appendState(*target); err != nil {
		return err
	}
	if err := appendState(old); err != nil {
		return err
	}
	var last *RewardTask
	for _, task := range tasks {
		if last == nil || task.UpdatedAt.After(last.UpdatedAt) || task.UpdatedAt.Equal(last.UpdatedAt) && rewardKey(task.Kind, task.CampaignID) > rewardKey(last.Kind, last.CampaignID) {
			copy := task
			last = &copy
		}
	}
	target.Tasks = tasks
	target.LastTask = last
	return nil
}

func (r *Runtime) SetEnabled(ctx context.Context, id string, enabled bool) error {
	return r.Update(ctx, id, Patch{Enabled: &enabled})
}
func (r *Runtime) Update(ctx context.Context, id string, patch Patch) error {
	if e := ValidatePatch(patch); e != nil {
		return e
	}
	if e := r.start(); e != nil {
		return e
	}
	defer r.end()
	if patch.Label != nil && !validLabel(*patch.Label) {
		return ErrUnavailable
	}
	var models []string
	if patch.Models != nil {
		var e error
		models, e = normalizeModels(*patch.Models)
		if e != nil {
			return e
		}
	}
	if patch.Enabled != nil && *patch.Enabled {
		state, err := r.view(ctx)
		if err != nil {
			return err
		}
		if handoffBlocks(state.Accounts[id]) {
			return ErrHandoff
		}
		if _, err := r.reconcileInstall(ctx, id); err != nil {
			return err
		}
	}
	return r.update(ctx, func(s *runtimeState) error {
		a := s.Accounts[id]
		if a == nil || a.DeletedAt != nil {
			return ErrNotFound
		}
		if handoffBlocks(a) {
			return ErrHandoff
		}
		if patch.Enabled != nil {
			if *patch.Enabled && (a.State == "pending_credential" || a.State == "credential_error" || a.State == "refresh_uncertain" || a.State == "refresh_rejected") {
				return ErrCredential
			}
			a.Enabled = *patch.Enabled
			if !*patch.Enabled && a.InstallAttempt != "" {
				a.InstallResume = false
			}
		}
		if patch.Label != nil {
			a.Label = *patch.Label
		}
		if patch.Models != nil {
			a.ManualModels = append([]string{}, models...)
			mergeAccountModels(&a.Account)
			a.ModelBlocked = nil
		}
		return nil
	})
}

// Delete commits its tombstone before removing the secret, preventing a stale
// response or a second OAuth registration from resurrecting this account ID.
func (r *Runtime) Delete(ctx context.Context, id string) error {
	if e := r.start(); e != nil {
		return e
	}
	defer r.end()
	for {
		var pending bool
		e := r.update(ctx, func(s *runtimeState) error {
			a := s.Accounts[id]
			if a == nil {
				return ErrNotFound
			}
			if a.DeletedAt != nil {
				return nil
			}
			if handoffBlocks(a) {
				return ErrBusy
			}
			// Deletion must never truncate an admitted stream. Check the shared
			// lease authority in the same transaction as the tombstone.
			for _, lease := range s.Leases {
				if lease.AccountID == id && r.now().Before(lease.ExpiresAt) {
					return ErrBusy
				}
			}
			if a.Refresh != nil && a.Refresh.Phase == "pending" && r.now().Before(a.Refresh.Deadline) {
				pending = true
				return nil
			}
			now := r.now()
			a.DeletedAt = &now
			a.Enabled = false
			a.State = "deleted"
			return nil
		})
		if e != nil {
			return e
		}
		if !pending {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	// Cleanup has an independent deadline: HTTP cancellation cannot strand a
	// successful tombstone with an untracked cleanup operation.
	cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, e := r.view(cleanup)
	if e != nil {
		return e
	}
	a := s.Accounts[id]
	if a == nil || a.DeletedAt == nil {
		return ErrUnavailable
	}
	refs := map[string]bool{a.CredentialRef: true}
	for _, ref := range a.SecretRefs {
		refs[ref] = true
	}
	if a.Refresh != nil && a.Refresh.TargetRef != "" {
		refs[a.Refresh.TargetRef] = true
	}
	for ref := range refs {
		if err := r.opts.Secrets.Delete(cleanup, ref); err != nil && !errors.Is(err, credentialstore.ErrNotFound) {
			return ErrCredential
		}
	}
	return r.update(cleanup, func(state *runtimeState) error {
		current := state.Accounts[id]
		if current == nil || current.DeletedAt == nil || current.Generation != a.Generation || current.CredentialRef != a.CredentialRef {
			return ErrUnavailable
		}
		current.CredentialCleanupComplete = true
		return nil
	})
}

func (r *Runtime) Shutdown(ctx context.Context) error {
	r.mu.Lock()
	r.closed = true
	r.collectIdleLoginsLocked()
	r.mu.Unlock()
	done := make(chan error, 1)
	go func() {
		r.wg.Wait()
		done <- r.retryLoginReleases()
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}
