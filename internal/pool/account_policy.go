package pool

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"time"
	"workbuddy2api/internal/accountpolicy"
	"workbuddy2api/internal/auth"
)

var ErrPolicyChanged = errors.New("account_policy_changed")

func loadPolicy(s *accountpolicy.Scheduling) accountpolicy.Scheduling {
	if s == nil {
		return accountpolicy.Scheduling{}
	}
	return s.Clone()
}
func (e *entry) savedPolicy() *accountpolicy.Scheduling {
	if !e.policy.Custom() {
		return nil
	}
	v := e.policy.Clone()
	return &v
}

func (e *entry) reservedSpent() float64 {
	if e.policy.ReserveCredits != nil && *e.policy.ReserveCredits > 0 {
		return e.spent
	}
	return 0
}
func (e *entry) policyRevision(uid string) string {
	raw, _ := json.Marshal([]any{uid, e.label, e.savedPolicy()})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
func (e *entry) policyBlock(model string) string {
	if e.deleting {
		return "deletion_pending"
	}
	if len(e.pendingGroups) != 0 {
		return "group_required"
	}
	return e.policy.Block(normalizeModel(model), float64(e.credits)-e.spent, !e.creditUpdatedAt.IsZero() && e.unknownCharges == 0, false)
}

// UpdatePolicy changes only local metadata. Never rewrite the provider's identity.
func (p *Pool) UpdatePolicy(uid, revision string, policy *accountpolicy.Scheduling, label *string) error {
	// A serial flusher must not publish an older snapshot after our commit.
	// Do not hold the admission lock over local file or database I/O.
	if !p.SharedEnabled() {
		p.persistMu.Lock()
		defer p.persistMu.Unlock()
	}
	p.mu.Lock()
	e := p.byUID[uid]
	if e == nil || e.deleting || revision == "" || e.policyRevision(uid) != revision {
		p.mu.Unlock()
		if err := p.SharedError(); err != nil {
			return err
		}
		return ErrPolicyChanged
	}
	proposed, name := e.policy.Clone(), e.label
	if policy != nil {
		proposed = policy.Clone()
	}
	if label != nil {
		name = *label
	}
	if p.SharedEnabled() {
		e.policy, e.label = proposed, name
		p.noteChangeLocked(uid)
		p.mu.Unlock()
		return p.SharedError()
	}

	// Stage the candidate in the persisted representation only. Readers keep
	// seeing the committed policy until the write has actually succeeded.
	candidate := p.stateAccountOfLocked(e)
	candidate.Scheduling = nil
	if proposed.Custom() {
		candidate.Scheduling = &proposed
	}
	candidate.Label, candidate.ReservedSpent = name, 0
	if proposed.ReserveCredits != nil && *proposed.ReserveCredits > 0 {
		candidate.ReservedSpent = e.spent
	}
	db := p.persister
	var sf stateFile
	if db == nil {
		sf = p.stateOverviewLocked()
		sf.Accounts[uid] = candidate
	}
	p.mu.Unlock()
	var err error
	if db == nil {
		err = p.persistSnapshot(sf)
	} else {
		err = p.writeDirtyRows(db, map[string]stateAccount{uid: candidate}, nil)
	}
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.byUID[uid] != e || e.deleting || e.policyRevision(uid) != revision {
		// An intervening removal or replacement owns the next flush.
		if p.byUID[uid] != nil {
			p.noteChangeLocked(uid)
		} else {
			p.markDirtyDeleteLocked(uid)
			p.dirty.Store(true)
		}
		return ErrPolicyChanged
	}
	e.policy, e.label = proposed, name
	// Preserve intervening activity, including charges recorded while the
	// previous policy did not yet have a reserve.
	p.noteChangeLocked(uid)
	return nil
}

// BalanceRead is tied to the original credential object and consumption epoch.
// The pool lock is never held during a network call.
type BalanceRead struct {
	account  *auth.Auth
	revision uint64
	spent    float64
	updated  time.Time
}

func (p *Pool) BeginBalance(a *auth.Auth) (BalanceRead, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	e := p.byUID[a.UID]
	if e == nil || e.a != a || e.deleting || e.inFlight.Load() != 0 {
		return BalanceRead{}, false
	}
	return BalanceRead{a, e.chargeRevision, e.spent, e.creditUpdatedAt}, true
}
func (p *Pool) CommitBalance(read BalanceRead, detail CreditDetail) bool {
	return read.account != nil && p.applyCreditDetail(read.account.UID, detail, &read) && p.SharedError() == nil
}
func (p *Pool) RecordCharge(uid string, amount float64, known bool) {
	_ = p.RecordChargeChecked(uid, amount, known)
}

var errNoLocalLease = errors.New("local inference lease not held")

// RecordChargeChecked acknowledges the charge entry, including an explicit
// unknown amount. A shared commit failure is sticky and must not be retried.
func (p *Pool) RecordChargeChecked(uid string, amount float64, known bool) error {
	p.mu.Lock()
	found := false
	if e := p.byUID[uid]; e != nil {
		found = true
		e.chargeRevision++
		if !known || amount < 0 || math.IsNaN(amount) || math.IsInf(e.spent+amount, 0) {
			known = false
			e.unknownCharges++
		} else {
			e.spent += amount
		}
		if e.policy.ReserveCredits != nil || !known {
			p.noteChangeLocked(uid)
		}
	}
	p.mu.Unlock()
	if err := p.SharedError(); err != nil {
		return err
	}
	if !found {
		return errors.New("charge account no longer present")
	}
	return nil
}

// DispatchAllowed rechecks non-borrowable constraints after a queue wait or
// credential exchange. A reserved slot must not be counted against itself.
func (p *Pool) DispatchAllowed(a *auth.Auth, model string) bool {
	if a == nil {
		return false
	}
	var allowed bool
	p.readCurrent(func() {
		allowed = p.dispatchAllowedLocked(a, a.UID, model)
	})
	return allowed && p.SharedError() == nil
}

// DispatchAllowedContext bounds the final account validity check without
// applying that admission budget to the inference response stream.
func (p *Pool) DispatchAllowedContext(ctx context.Context, a *auth.Auth, model string) (bool, error) {
	if a == nil {
		return false, ctx.Err()
	}
	uid := a.Snapshot().UID
	var allowed bool
	if err := p.readCurrentContext(ctx, func() { allowed = p.dispatchAllowedLocked(a, uid, model) }); err != nil {
		return false, err
	}
	if err := p.SharedError(); err != nil {
		return false, err
	}
	return allowed, nil
}

func (p *Pool) dispatchAllowedLocked(a *auth.Auth, uid, model string) bool {
	e := p.byUID[uid]
	now := time.Now()
	return e != nil && e.a == a && !e.disabled && e.policyBlock(model) == "" && !e.authRecovering && !now.Before(e.authUntil) && !e.modelCooldownActive(model, now) && !(now.Before(e.until) && (e.coolKind == CoolHard || e.coolKind == CoolRateLimit))
}

func (p *Pool) CompleteGroups(uid string, expected []string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.byUID[uid]
	if e == nil || !e.disabled || e.deleting || !slices.Equal(e.pendingGroups, expected) {
		return false
	}
	e.pendingGroups = nil
	p.noteChangeLocked(uid)
	return true
}

// A deletion tombstone is never an ordinary disabled account.
func (p *Pool) CollectionEligible(uid string, includeDisabled bool) bool {
	p.mu.RLock()
	e := p.byUID[uid]
	ok := e != nil && !e.deleting && (includeDisabled || !e.disabled)
	p.mu.RUnlock()
	return ok && p.SharedError() == nil
}

// BeginDelete freezes the original record before external cleanup. Keep it
// visible for idempotent retry if the credential or membership store fails.
func (p *Pool) BeginDelete(uid string) (*auth.Auth, bool, error) {
	p.mu.Lock()
	e := p.byUID[uid]
	if e == nil || e.inFlight.Load() > 0 || e.authRecovering {
		p.mu.Unlock()
		return nil, e != nil, p.SharedError()
	}
	e.disabled = true
	e.deleting = true
	e.reason = "deletion pending"
	p.forgetRouteLocked(uid)
	p.noteChangeLocked(uid)
	a := e.a
	p.mu.Unlock()
	if p.SharedEnabled() {
		return a, false, p.SharedError()
	}
	return a, false, p.FlushWithError()
}

// ClearLocal leaves upstream-imposed limits, credential quarantine and credit
// exhaustion intact. Legacy ClearCooldown retains its historical behavior.
func (p *Pool) ClearLocal(uid string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.byUID[uid]
	if e == nil || e.deleting {
		return false
	}
	e.fails, e.retryCount, e.breakerUntil = 0, 0, time.Time{}
	if e.coolKind == CoolSoft {
		e.until = time.Time{}
		e.coolKind = 0
		if !e.disabled {
			e.reason = ""
		}
	}
	p.noteChangeLocked(uid)
	return true
}

// ReplaceVerified serializes just the local commit with admission. Identity
// verification finishes before the file authority and pool are locked.
func (p *Pool) ReplaceVerified(a *auth.Auth, before, next auth.Credentials) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.byUID[before.UID]
	if e == nil || e.a != a || e.deleting || e.authRecovering || e.inFlight.Load() != 0 || len(e.pendingGroups) != 0 {
		return auth.ErrStaleCredentials
	}
	if err := a.ReplaceVerified(before, next); err != nil {
		return err
	}
	e.credentialGeneration++
	e.chargeRevision++
	p.noteChangeLocked(before.UID)
	return nil
}

// Reject a late maintenance failure after a manual update or concurrent refresh.
func (p *Pool) DisableIfCurrent(a *auth.Auth, before auth.Credentials, reason string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.byUID[before.UID]
	if e == nil || e.a != a || e.disabled || e.deleting {
		return false
	}
	current := a.Snapshot()
	if current.AccessToken != before.AccessToken || current.RefreshToken != before.RefreshToken || current.ExpiresAt != before.ExpiresAt || current.Domain != before.Domain || current.EnterpriseID != before.EnterpriseID || current.Authority != before.Authority {
		return false
	}
	e.disabled = true
	e.reason, e.disableCause = reason, reason
	p.noteChangeLocked(before.UID)
	return true
}
