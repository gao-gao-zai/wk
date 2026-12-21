// Package codeartsruntime owns CodeArts account identity, admission, and the
// durable boundary between one-time token exchanges and the OS secret backend.
// It does not perform optional background probes, rewards, or sign-in tasks.
package codeartsruntime

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	"workbuddy2api/internal/credentialstore"
	"workbuddy2api/internal/providers/codearts"
)

const stateKey = "providers/codearts/runtime/v1"

const (
	maxRuntimeAccounts = 10000
	maxRuntimeHandoffs = 10000
)

var (
	ErrAuthority        = errors.New("CodeArts authority unavailable")
	ErrClosed           = errors.New("CodeArts runtime is stopping")
	ErrNotFound         = errors.New("CodeArts account not found")
	ErrUnavailable      = errors.New("CodeArts account unavailable")
	ErrBusy             = errors.New("CodeArts account is busy")
	ErrRefreshUncertain = errors.New("CodeArts refresh outcome uncertain; reauthorization required")
	ErrCredential       = errors.New("CodeArts secure credential unavailable")
	ErrLogin            = errors.New("CodeArts authorization session invalid or consumed")
	ErrDuplicate        = errors.New("CodeArts subject already registered")
	ErrModels           = errors.New("CodeArts model is not permitted")
	ErrModelDiscovery   = errors.New("CodeArts model discovery unavailable")
	ErrHandoff          = errors.New("CodeArts account is paused for credential handoff")
	ErrHandoffTicket    = errors.New("CodeArts handoff ticket is invalid or expired")
	ErrHandoffUnknown   = errors.New("CodeArts handoff outcome requires status recovery")
	ErrHandoffCleanup   = errors.New("CodeArts source credential cleanup is pending")
)

type Protocol interface {
	NewOAuthSession(string) (*codearts.OAuthSession, error)
	CompleteOAuth(context.Context, *codearts.OAuthSession, string) (codearts.Credential, error)
	VerifySubject(context.Context, codearts.Credential) (codearts.VerifiedSubject, error)
	Refresh(context.Context, codearts.Credential) (codearts.Credential, error)
	ChatStream(context.Context, codearts.Credential, codearts.ChatRequest) (io.ReadCloser, error)
}

type Options struct {
	Authority Authority
	Secrets   credentialstore.Store
	// Shared requires the caller's existing coordination.Store, not FileAuthority.
	Shared          bool
	ProtocolFactory func(context.Context, string, string) (Protocol, error)
	// ReleaseLoginProxy is idempotent and receives the temporary OAuth session ID.
	ReleaseLoginProxy func(string) error
	RefreshTimeout    time.Duration
	LeaseTTL          time.Duration
	MaxConcurrency    int
	// MaxInFlight is an alias for MaxConcurrency for startup configuration.
	MaxInFlight          int
	QueueCapacity        int
	QueueWait            time.Duration
	SoftReserveTTL       time.Duration
	SoftReserveLimit     int
	Now                  func() time.Time
	ModelRefreshInterval time.Duration
	ModelRefreshTimeout  time.Duration
	// ModelRefreshAdmission is checked separately before each periodic account.
	ModelRefreshAdmission func() (func(), bool)
	// RunModelTask is synchronous: on return the closure is no longer using
	// runtime state. Its caller already owns lifecycle admission.
	RunModelTask func(context.Context, string, bool, func(context.Context) error) error
	// ModelWorkers caps outstanding periodic submissions. The shared executor
	// enforces the live global concurrency limit across providers.
	ModelWorkers func() int
	// Track joins the host lifecycle's pending work before detaching a worker.
	Track func() func()
	// HandoffQuiesce proves exclusive management ownership and that older
	// processes have drained their admitted handoff HTTP/I/O. Shared recovery
	// fails closed without this guard; an expired attempt is not such proof.
	HandoffQuiesce func(context.Context) (func(), error)
}

type Account struct {
	ID               string               `json:"account_id"`
	SourceRef        string               `json:"source_ref,omitempty"`
	Provider         string               `json:"provider"`
	Subject          string               `json:"subject"`
	Tenant           string               `json:"tenant,omitempty"`
	Scope            string               `json:"scope,omitempty"`
	Label            string               `json:"label"`
	Region           string               `json:"region"`
	CredentialRef    string               `json:"credential_ref"`
	Enabled          bool                 `json:"enabled"`
	Models           []string             `json:"models"`
	ManualModels     []string             `json:"manual_models"`
	DiscoveredModels []codearts.ModelInfo `json:"discovered_models"`
	ModelDiscovery   ModelDiscoveryState  `json:"model_discovery"`
	State            string               `json:"state"`
	ExpiresAt        time.Time            `json:"expires_at"`
	Generation       uint64               `json:"generation"`
	CreatedAt        time.Time            `json:"created_at"`
	DeletedAt        *time.Time           `json:"deleted_at,omitempty"`
	Capabilities     Capabilities         `json:"capabilities"`
	// The following fields are derived from one authoritative read for admin
	// projections. They are never serialized into runtime metadata.
	InFlight           int          `json:"-"`
	CooldownUntil      *time.Time   `json:"-"`
	BlockedModels      []string     `json:"-"`
	CredentialStatus   string       `json:"-"`
	Availability       string       `json:"-"`
	AvailabilityReason string       `json:"-"`
	RefreshStatus      string       `json:"-"`
	RefreshError       *StatusError `json:"-"`
	LastError          *StatusError `json:"-"`
}

// StatusError is a whitelist-only diagnostic category, never an upstream body.
type StatusError struct {
	Kind       string `json:"kind"`
	HTTPStatus int    `json:"http_status,omitempty"`
	Scope      string `json:"scope"`
	Action     string `json:"action"`
}

// Capabilities describes the adapter's available operations, not entitlement
// or vision support for every model in an account's catalog.
type Capabilities struct {
	Chat    bool `json:"chat"`
	Tools   bool `json:"tools"`
	Images  bool `json:"images"`
	SignIn  bool `json:"sign_in"`
	Balance bool `json:"balance"`
}

type Patch struct {
	Enabled *bool
	Label   *string
	Models  *[]string
}
type Model struct {
	ID       string `json:"id"`
	Provider string `json:"provider"`
	NativeID string `json:"native_id"`
	OwnedBy  string `json:"owned_by"`
}
type Login struct {
	SessionID    string    `json:"session_id"`
	AuthorizeURL string    `json:"authorize_url"`
	ExpiresAt    time.Time `json:"expires_at"`
}
type LoginResult struct {
	Status       string   `json:"status"`
	SessionID    string   `json:"session_id,omitempty"`
	AuthorizeURL string   `json:"authorize_url,omitempty"`
	AccountID    string   `json:"account_id,omitempty"`
	Account      *Account `json:"account,omitempty"`
}

type refreshIntent struct {
	AttemptID string `json:"attempt_id"`
	TargetRef string `json:"target_ref,omitempty"`
	From, To  uint64
	Deadline  time.Time `json:"deadline"`
	Phase     string    `json:"phase"`
}
type accountRecord struct {
	Account
	Handoff                   *accountHandoff       `json:"handoff,omitempty"`
	Refresh                   *refreshIntent        `json:"refresh,omitempty"`
	InstallAttempt            string                `json:"install_attempt,omitempty"`
	InstallDeadline           time.Time             `json:"install_deadline,omitempty"`
	InstallResume             bool                  `json:"install_resume,omitempty"`
	CommittedAttempt          string                `json:"committed_attempt,omitempty"`
	SecretRefs                []string              `json:"secret_refs,omitempty"`
	CredentialCleanupComplete bool                  `json:"credential_cleanup_complete,omitempty"`
	RefreshFailure            *codearts.Error       `json:"refresh_failure,omitempty"`
	RefreshRequired           uint64                `json:"refresh_required,omitempty"`
	NextAllowed               time.Time             `json:"next_allowed,omitempty"`
	ModelBlocked              map[string]bool       `json:"model_blocked,omitempty"`
	LastFailure               *codearts.Error       `json:"last_failure,omitempty"`
	Entitlements              EntitlementState      `json:"entitlements,omitempty"`
	EntitlementSuccessorID    string                `json:"entitlement_successor_id,omitempty"`
	EntitlementTask           *entitlementIntent    `json:"entitlement_task,omitempty"`
	ModelTask                 *modelDiscoveryIntent `json:"model_task,omitempty"`
}
type leaseRecord struct {
	ID         string    `json:"id"`
	AccountID  string    `json:"account_id"`
	Model      string    `json:"model"`
	Generation uint64    `json:"generation"`
	ExpiresAt  time.Time `json:"expires_at"`
}
type affinityRecord struct {
	AccountID string    `json:"account_id"`
	ExpiresAt time.Time `json:"expires_at"`
	SoftUntil time.Time `json:"soft_until,omitempty"`
}
type runtimeState struct {
	Version         int                       `json:"version"`
	BackendKind     string                    `json:"backend_kind"`
	BackendIdentity string                    `json:"backend_identity"`
	Accounts        map[string]*accountRecord `json:"accounts"`
	Leases          map[string]leaseRecord    `json:"leases"`
	Affinities      map[string]affinityRecord `json:"affinities"`
	Waiters         map[string]waiterRecord   `json:"waiters,omitempty"`
	QueueSequence   uint64                    `json:"queue_sequence,omitempty"`
	Handoffs        map[string]*handoffRecord `json:"handoffs,omitempty"`
}
type loginSession struct {
	value      *codearts.OAuthSession
	busy       bool
	metadataID string
	expiry     *time.Timer
}
type flight struct {
	done chan struct{}
	err  error
}

type Runtime struct {
	opts                 Options
	mu                   sync.Mutex
	closed               bool
	wg                   sync.WaitGroup
	logins               map[string]*loginSession
	pendingLoginReleases map[string]bool
	flights              map[string]*flight
	modelFlights         map[modelFlightKey]*modelFlight
	handoffIO            chan struct{}
}

// Lease holds no database lock while a request streams.
type Lease struct {
	Account        Account
	ID             string
	Model          string
	ConversationID string
	runtime        *Runtime
	mu             sync.Mutex
	released       bool
	streaming      bool
	stop           chan struct{}
	done           chan struct{}
	once           sync.Once
	cancel         context.CancelFunc
	stream         io.ReadCloser
	publication    *accountRecord
	attempts       int
	lost           bool
	releaseErr     error
}

func (r *Runtime) now() time.Time { return r.opts.Now().UTC() }
func (r *Runtime) start() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return ErrClosed
	}
	r.wg.Add(1)
	return nil
}
func (r *Runtime) end() { r.wg.Done() }
func (r *Runtime) protocol(ctx context.Context, id, purpose string) (Protocol, error) {
	p, e := r.opts.ProtocolFactory(ctx, id, purpose)
	if e != nil || p == nil {
		return nil, ErrUnavailable
	}
	return p, nil
}

func New(opts Options) (*Runtime, error) {
	if opts.Authority == nil || opts.Secrets == nil || opts.Secrets.Identity() == "" || opts.ProtocolFactory == nil {
		return nil, ErrUnavailable
	}
	if opts.Shared {
		if _, ok := opts.Authority.(*FileAuthority); ok {
			return nil, ErrAuthority
		}
		if shared, ok := opts.Authority.(interface{ Domain() string }); !ok || strings.TrimSpace(shared.Domain()) == "" {
			return nil, ErrAuthority
		}
	}
	if opts.RefreshTimeout == 0 {
		opts.RefreshTimeout = 45 * time.Second
	}
	if opts.RefreshTimeout < time.Second || opts.RefreshTimeout > 3*time.Minute {
		return nil, ErrUnavailable
	}
	if opts.LeaseTTL == 0 {
		opts.LeaseTTL = time.Minute
	}
	if opts.ModelRefreshInterval == 0 {
		opts.ModelRefreshInterval = time.Hour
	}
	if opts.ModelRefreshInterval < time.Minute || opts.ModelRefreshInterval > 24*time.Hour {
		return nil, ErrUnavailable
	}
	if opts.ModelRefreshTimeout == 0 {
		opts.ModelRefreshTimeout = 45 * time.Second
	}
	if opts.ModelRefreshTimeout < 5*time.Second || opts.ModelRefreshTimeout > 3*time.Minute {
		return nil, ErrUnavailable
	}
	if opts.LeaseTTL < 15*time.Second || opts.LeaseTTL > 10*time.Minute {
		return nil, ErrUnavailable
	}
	if opts.MaxInFlight != 0 {
		if opts.MaxConcurrency != 0 && opts.MaxConcurrency != opts.MaxInFlight {
			return nil, ErrUnavailable
		}
		opts.MaxConcurrency = opts.MaxInFlight
	}
	if opts.MaxConcurrency == 0 {
		opts.MaxConcurrency = 1
	}
	if opts.MaxConcurrency < 1 || opts.MaxConcurrency > 100 {
		return nil, ErrUnavailable
	}
	if opts.QueueCapacity == 0 {
		opts.QueueCapacity = 128
	}
	if opts.QueueWait == 0 {
		opts.QueueWait = 10 * time.Second
	}
	if opts.QueueCapacity < 1 || opts.QueueCapacity > 10000 || opts.QueueWait < time.Millisecond || opts.QueueWait > time.Minute {
		return nil, ErrUnavailable
	}
	if opts.SoftReserveTTL == 0 {
		opts.SoftReserveTTL = 10 * time.Second
	}
	if opts.SoftReserveLimit == 0 {
		opts.SoftReserveLimit = 1
	}
	if opts.SoftReserveTTL < time.Millisecond || opts.SoftReserveTTL > time.Minute || opts.SoftReserveLimit < 1 || opts.SoftReserveLimit > 100 {
		return nil, ErrUnavailable
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Track == nil {
		opts.Track = func() func() { return func() {} }
	}
	r := &Runtime{opts: opts, logins: map[string]*loginSession{}, flights: map[string]*flight{}, modelFlights: map[modelFlightKey]*modelFlight{}, handoffIO: make(chan struct{}, 1)}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := r.update(ctx, func(*runtimeState) error { return nil }); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *Runtime) decode(raw json.RawMessage) (runtimeState, error) {
	s := runtimeState{Version: 1, BackendKind: r.opts.Secrets.Kind(), BackendIdentity: r.opts.Secrets.Identity(), Accounts: map[string]*accountRecord{}, Leases: map[string]leaseRecord{}, Affinities: map[string]affinityRecord{}}
	if len(raw) > 0 && string(raw) != "null" {
		var persisted runtimeState
		if json.Unmarshal(raw, &persisted) != nil || persisted.Version != 1 && persisted.Version != 2 {
			return s, ErrAuthority
		}
		// Version 1 writers ignore unknown JSON fields. Refuse any already
		// published handoff state under v1, then move to v2 atomically before
		// the first new handoff record is committed.
		if persisted.Version == 1 {
			if len(persisted.Handoffs) != 0 {
				return s, ErrAuthority
			}
			for _, account := range persisted.Accounts {
				if account != nil && account.Handoff != nil {
					return s, ErrAuthority
				}
			}
		}
		s = persisted
	}
	if s.BackendKind != r.opts.Secrets.Kind() || s.BackendIdentity != r.opts.Secrets.Identity() || s.Accounts == nil || s.Leases == nil || s.Affinities == nil {
		return s, ErrAuthority
	}
	if len(s.Accounts) > maxRuntimeAccounts || len(s.Leases) > 10000 || len(s.Affinities) > 100000 {
		return s, ErrAuthority
	}
	if s.Handoffs == nil {
		s.Handoffs = map[string]*handoffRecord{}
	}
	if err := validateHandoffState(s); err != nil {
		return s, err
	}
	for id, a := range s.Accounts {
		if a == nil || a.ID != id || !strings.HasPrefix(id, "ca_") || a.Provider != "codearts" || !validAccountRef(id, a.CredentialRef) || a.Generation == 0 {
			return s, ErrAuthority
		}
		if a.EntitlementSuccessorID != "" {
			next := s.Accounts[a.EntitlementSuccessorID]
			if a.DeletedAt == nil || a.EntitlementSuccessorID == id || !validCodeArtsAccountID(a.EntitlementSuccessorID) || next == nil || a.Subject == "" || a.Tenant == "" || a.Scope == "" || next.Subject != a.Subject || next.Tenant != a.Tenant || next.Scope != a.Scope {
				return s, ErrAuthority
			}
		}
		if a.CommittedAttempt != "" && a.CredentialRef != credentialRef(id, a.CommittedAttempt) || a.InstallAttempt != "" && a.CredentialRef != credentialRef(id, a.InstallAttempt) && a.CredentialRef != legacyCredentialRef(id) {
			return s, ErrAuthority
		}
		if a.Refresh != nil && a.Refresh.TargetRef != "" && a.Refresh.TargetRef != credentialRef(id, a.Refresh.AttemptID) {
			return s, ErrAuthority
		}
		for _, ref := range a.SecretRefs {
			if !validAccountRef(id, ref) {
				return s, ErrAuthority
			}
		}
		if _, e := normalizeModelIDs(a.Models, 6200); e != nil {
			return s, ErrAuthority
		}
		if err := migrateModelState(a); err != nil {
			return s, err
		}
	}
	return s, nil
}
func (r *Runtime) update(ctx context.Context, fn func(*runtimeState) error) error {
	var callbackErr error
	err := r.opts.Authority.Update(ctx, stateKey, func(raw json.RawMessage) (json.RawMessage, error) {
		s, e := r.decode(raw)
		if e != nil {
			callbackErr = e
			return nil, e
		}
		if e = fn(&s); e != nil {
			callbackErr = e
			return nil, e
		}
		// Refuse a capacity-changing mutation before publishing state that the
		// next authoritative read would reject, including permanent tombstones.
		if len(s.Accounts) > maxRuntimeAccounts || len(s.Handoffs) > maxRuntimeHandoffs {
			callbackErr = ErrUnavailable
			return nil, callbackErr
		}
		return json.Marshal(s)
	})
	if callbackErr != nil {
		return callbackErr
	}
	if err != nil {
		return ErrAuthority
	}
	return nil
}
func (r *Runtime) view(ctx context.Context) (runtimeState, error) {
	raw, e := r.opts.Authority.View(ctx, stateKey)
	if e != nil {
		return runtimeState{}, ErrAuthority
	}
	return r.decode(raw)
}
