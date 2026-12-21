package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"workbuddy2api/internal/codeartsruntime"
	"workbuddy2api/internal/collection"
	"workbuddy2api/internal/coordination"
	"workbuddy2api/internal/credentialstore"
	"workbuddy2api/internal/lifecycle"
	"workbuddy2api/internal/providers/codearts"
	"workbuddy2api/internal/reqproxy"
	"workbuddy2api/internal/upstream"
)

// A nil config is omitted during JSON encoding, preserving the pre-CodeArts
// overlap fingerprint byte-for-byte for existing installations.
type CodeArtsConfig struct {
	Enabled              bool   `json:"enabled"`
	CredentialBackend    string `json:"credential_backend"`
	BackendIdentity      string `json:"backend_identity"`
	PassDirectory        string `json:"pass_directory,omitempty"`
	GNUPGHome            string `json:"gnupg_home,omitempty"`
	StateFile            string `json:"state_file,omitempty"`
	MaxInFlight          int    `json:"max_in_flight,omitempty"`
	QueueCapacity        int    `json:"queue_capacity,omitempty"`
	QueueWait            string `json:"queue_wait,omitempty"`
	RefreshTimeout       string `json:"refresh_timeout,omitempty"`
	LeaseTTL             string `json:"lease_ttl,omitempty"`
	ModelRefreshInterval string `json:"model_refresh_interval,omitempty"`
	ModelRefreshTimeout  string `json:"model_refresh_timeout,omitempty"`
}

func (c *CodeArtsConfig) validate() error {
	if c.MaxInFlight < 0 || c.MaxInFlight > 100 || c.QueueCapacity < 0 || c.QueueCapacity > 10000 {
		return errors.New("invalid CodeArts admission limit")
	}
	for _, value := range []struct {
		raw      string
		min, max time.Duration
	}{{c.RefreshTimeout, time.Second, 3 * time.Minute}, {c.LeaseTTL, 15 * time.Second, 10 * time.Minute}, {c.QueueWait, time.Millisecond, time.Minute},
		{c.ModelRefreshInterval, time.Minute, 24 * time.Hour}, {c.ModelRefreshTimeout, 5 * time.Second, 3 * time.Minute}} {
		if value.raw != "" {
			d, e := time.ParseDuration(value.raw)
			if e != nil || d < value.min || d > value.max {
				return errors.New("invalid CodeArts duration")
			}
		}
	}
	if !c.Enabled {
		return nil
	}
	if strings.TrimSpace(c.BackendIdentity) == "" || len(c.BackendIdentity) > 200 {
		return errors.New("codearts.backend_identity is required")
	}
	switch c.CredentialBackend {
	case "pass":
		if !filepath.IsAbs(c.PassDirectory) {
			return errors.New("codearts.pass_directory must be absolute")
		}
		if c.GNUPGHome != "" && !filepath.IsAbs(c.GNUPGHome) {
			return errors.New("codearts.gnupg_home must be absolute")
		}
	case "windows-credential-manager":
		if runtime.GOOS != "windows" {
			return errors.New("CodeArts Windows credential backend requires Windows")
		}
	default:
		return errors.New("CodeArts requires pass or windows-credential-manager; plaintext credentials are unsupported")
	}
	if c.StateFile != "" && !filepath.IsAbs(c.StateFile) {
		return errors.New("codearts.state_file must be absolute")
	}
	return nil
}

// standardCodeArtsTransport uses the same per-account proxy resolver as the
// existing gateway but never applies Tencent headers or TLS impersonation.
type standardCodeArtsTransport struct {
	manager    *reqproxy.Manager
	mu         sync.Mutex
	transports map[string]*http.Transport
}

func (t *standardCodeArtsTransport) client(ctx context.Context, id, purpose string) (*http.Client, error) {
	return t.accountClient(ctx, id, purpose, false)
}
func (t *standardCodeArtsTransport) accountClient(ctx context.Context, id, purpose string, raccoon bool) (*http.Client, error) {
	var proxy *url.URL
	var err error
	// NewOAuthSession only constructs the local authorization URL.
	if t.manager != nil && (raccoon || id != "" || purpose != "login") {
		// A login session reserves its own stable egress identity until the
		// verified account ID exists. It never borrows a WorkBuddy credential.
		if raccoon {
			id = "raccoon/" + id
		} else if id == "" {
			id = "codearts-login"
		} else if !strings.HasPrefix(id, "ca_") {
			id = "codearts-login-" + id
		}
		proxy, err = t.manager.DialProxy(id, "cn")
		if err != nil {
			return nil, codeartsruntime.ErrUnavailable
		}
	}
	if purpose == "chat" {
		upstream.ObserveSelectedProxy(ctx, proxy)
	}
	key := "direct"
	if proxy != nil {
		key = proxy.String()
	}
	if raccoon {
		key = id + "\x00" + key
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.transports == nil {
		t.transports = map[string]*http.Transport{}
	}
	tr := t.transports[key]
	if tr == nil {
		tr = &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			ForceAttemptHTTP2: true, MaxIdleConns: 256, MaxIdleConnsPerHost: 64, IdleConnTimeout: 90 * time.Second, TLSHandshakeTimeout: 15 * time.Second, ResponseHeaderTimeout: 30 * time.Second}
		if proxy != nil {
			tr.Proxy = http.ProxyURL(proxy)
		}
		t.transports[key] = tr
	}
	timeout := 45 * time.Second
	if purpose == "chat" {
		timeout = 0
	}
	return &http.Client{Transport: tr, Timeout: timeout}, nil
}
func (t *standardCodeArtsTransport) Close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, tr := range t.transports {
		tr.CloseIdleConnections()
	}
}

func openCodeArts(cfg *Config, shared *coordination.Store, manager *reqproxy.Manager) (*codeartsruntime.Runtime, func(), error) {
	return openCodeArtsWithCollection(cfg, shared, manager, nil)
}

func openCodeArtsWithCollection(cfg *Config, shared *coordination.Store, manager *reqproxy.Manager, jobs *collection.Manager) (*codeartsruntime.Runtime, func(), error) {
	rt, closeChecked, err := openCodeArtsWithCollectionChecked(cfg, shared, manager, jobs)
	return rt, func() { _ = closeChecked() }, err
}

// The checked owner is used by process shutdown. The legacy factory remains
// source-compatible for callers that cannot consume close errors.
func openCodeArtsWithCollectionChecked(cfg *Config, shared *coordination.Store, manager *reqproxy.Manager, jobs *collection.Manager) (*codeartsruntime.Runtime, func() error, error) {
	noop := func() error { return nil }
	if cfg.CodeArts == nil || !cfg.CodeArts.Enabled {
		return nil, noop, nil
	}
	c := cfg.CodeArts
	var secrets credentialstore.Store
	var err error
	if c.CredentialBackend == "pass" {
		secrets, err = credentialstore.NewPass(credentialstore.PassOptions{Identity: c.BackendIdentity, Directory: c.PassDirectory, GNUPGHome: c.GNUPGHome})
	} else {
		secrets, err = credentialstore.NewWindows(c.BackendIdentity)
	}
	if err != nil {
		return nil, noop, errors.New("CodeArts secure backend unavailable")
	}
	var authority codeartsruntime.Authority = shared
	closeAuthority := noop
	if shared == nil {
		path := c.StateFile
		if path == "" {
			path, err = filepath.Abs(filepath.Join(filepath.Dir(cfg.StateFile), "codearts", "runtime.json"))
			if err != nil {
				return nil, noop, err
			}
		}
		local, e := codeartsruntime.NewFileAuthority(path)
		if e != nil {
			return nil, noop, e
		}
		authority = local
		closeAuthority = local.Close
	}
	network := &standardCodeArtsTransport{manager: manager}
	opts := codeartsruntime.Options{Authority: authority, Secrets: secrets, Shared: shared != nil, MaxInFlight: c.MaxInFlight, Track: lifecycle.Default.Track,
		ModelRefreshAdmission: lifecycle.Default.Enter,
		ProtocolFactory: func(ctx context.Context, id, purpose string) (codeartsruntime.Protocol, error) {
			client, e := network.client(ctx, id, purpose)
			if e != nil {
				return nil, e
			}
			protocol := codearts.Config{HTTPClient: client}
			if jobs != nil && purpose == "models" {
				protocol.BeforeModelRequest = jobs.WaitRequest
			}
			return codearts.New(protocol)
		}}
	if manager != nil {
		opts.ReleaseLoginProxy = func(sessionID string) error {
			err := manager.UnbindAccount("codearts-login-" + sessionID)
			if err != nil {
				manager.Emit("warn", "CodeArts 登录代理释放失败，将在后续登录或关闭时重试")
			}
			return err
		}
	}
	if jobs != nil {
		bindCodeArtsModelTasks(&opts, jobs)
	}
	if shared != nil {
		opts.HandoffQuiesce = codeArtsHandoffQuiesce
	}
	if c.RefreshTimeout != "" {
		opts.RefreshTimeout, _ = time.ParseDuration(c.RefreshTimeout)
	}
	if c.QueueCapacity > 0 {
		opts.QueueCapacity = c.QueueCapacity
	}
	if c.QueueWait != "" {
		opts.QueueWait, _ = time.ParseDuration(c.QueueWait)
	}
	if c.LeaseTTL != "" {
		opts.LeaseTTL, _ = time.ParseDuration(c.LeaseTTL)
	}
	if c.ModelRefreshInterval != "" {
		opts.ModelRefreshInterval, _ = time.ParseDuration(c.ModelRefreshInterval)
	}
	if c.ModelRefreshTimeout != "" {
		opts.ModelRefreshTimeout, _ = time.ParseDuration(c.ModelRefreshTimeout)
	}
	rt, err := codeartsruntime.New(opts)
	if err != nil {
		network.Close()
		return nil, noop, errors.Join(err, closeAuthority())
	}
	var once sync.Once
	var closeErr error
	closeAll := func() error {
		once.Do(func() {
			closeErr = rt.Shutdown(context.Background())
			network.Close()
			closeErr = errors.Join(closeErr, closeAuthority())
		})
		return closeErr
	}
	return rt, closeAll, nil
}

// Model flights retain ownership of the result, the timeout and cancellation
// of individual waiters. The queue owns only capacity and account exclusion.
func bindCodeArtsModelTasks(opts *codeartsruntime.Options, jobs *collection.Manager) {
	opts.ModelWorkers = func() int { return jobs.Settings().Concurrency }
	opts.RunModelTask = func(ctx context.Context, id string, manual bool, run func(context.Context) error) error {
		started := false
		err := jobs.RunTask(ctx, collection.TaskRequest{
			UID: "codearts/" + id, Kind: "models", Manual: manual, Admitted: true,
			Run: func(task context.Context) error {
				started = true
				return run(task)
			},
		})
		if err != nil && !started && ctx.Err() == nil {
			return codeartsruntime.ErrUnavailable
		}
		return err
	}
}

func codeArtsHandoffQuiesce(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !codeartsruntime.HasHandoffQuiescence(ctx) {
		return nil, codeartsruntime.ErrUnavailable
	}
	// overlap.manage retains the actual reservation and mutex. Re-locking it
	// here would deadlock, while checking a forwarded header would not prove it.
	return func() {}, nil
}
