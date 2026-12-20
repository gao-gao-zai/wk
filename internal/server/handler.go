// Package server 暴露 OpenAI 兼容 HTTP 接口，内部驱动 pool 挑号 + upstream 转发。
package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	project "workbuddy2api"
	"workbuddy2api/internal/accountpolicy"
	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/cacheroute"
	"workbuddy2api/internal/codeartsruntime"
	"workbuddy2api/internal/collection"
	"workbuddy2api/internal/groups"
	"workbuddy2api/internal/growthlimit"
	"workbuddy2api/internal/haozhuma"
	"workbuddy2api/internal/haozhumah5"
	"workbuddy2api/internal/lifecycle"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/promptguard"
	"workbuddy2api/internal/raccoonruntime"
	"workbuddy2api/internal/reqproxy"
	"workbuddy2api/internal/responsehistory"
	"workbuddy2api/internal/scheduler"
	"workbuddy2api/internal/session"
	"workbuddy2api/internal/settings"
	"workbuddy2api/internal/settings/bodylimit"
	"workbuddy2api/internal/smslogin"
	"workbuddy2api/internal/traffic"
	"workbuddy2api/internal/upstream"
)

// Config handler 依赖。
type Config struct {
	// Authority is required by overlap mode. It stores only session digests and
	// unlock counters; unavailable authority never falls back to local sessions.
	Authority WebAuthority
	// RelayOnly prevents a standby release from seeding management-owned state.
	RelayOnly          bool
	Collection         *collection.Manager
	AccountJobs        *collection.Manager
	CollectionRequired bool
	AccountAdminLock   *sync.Mutex
	PromptGuard        *promptguard.Manager
	Traffic            *traffic.Tracker
	Pool               *pool.Pool
	Upstream           *upstream.Client
	CodeArts           *codeartsruntime.Runtime
	CodeArtsEnabled    bool
	Raccoon            *raccoonruntime.Runtime
	RaccoonEnabled     bool
	APIKey             string // 管理员密钥（空 = 无管理员密钥；多密钥体系下的全权限密钥）
	FrontendPassword   string // 前端控制台密码；空 = 不启用前端密码
	// Groups 分组 + 多密钥存储（可选；nil = 分组功能关闭，仅管理员密钥）。
	Groups     *groups.Store
	ConfigPath string // 配置文件路径，供控制台保存签到配置
	// WithConfigWrite reserves management authority around the final file commit.
	// It must preserve a successful closure result when authority confirmation is uncertain.
	WithConfigWrite func(func() error) error
	// Called before an uncertain persistence error leaves the commit closure. Must not reenter Handler.
	OnConfigPersistenceUncertain func(error)
	AuthDir                      string
	Region                       string
	LoginBin                     string // OAuth 登录辅助程序路径
	CheckinNow                   func()
	CreditRefreshNow             func()
	// CheckinAccount / KeepaliveAccount 按单账号执行签到/保活，供控制台手动触发。
	CheckinAccount   func(uid string) scheduler.AccountResult
	KeepaliveAccount func(uid string) scheduler.AccountResult
	// SMSLogin 短信直登（中国区）。nil = 关闭该入口，控制台回退到 OAuth 链接。
	SMSLogin *smslogin.Manager
	// ReqProxy 请求代理模块（实际请求账号的代理池；区别于 SMSLogin 的注册代理）。
	// nil = 未启用，/admin/reqproxy/* 返回 503，账号请求全部直连（零回归）。
	ReqProxy *reqproxy.Manager
	// HaozhumaClient 豪猪接码客户端（可选）。配置了 sms.haozhuma 时由 main
	// 注入；NewHandler 内部用它组装 AutoEnroll（persist/find 回调指向 handler）。
	HaozhumaClient *haozhuma.Client
	// HaozhumaSid 豪猪项目 ID（如 52283 腾讯科技[限对接]）。provider=ecode
	// 时该值语义为短信关键词 keyWord（如"腾讯科技"）。
	HaozhumaSid string
	// SetHaozhumaSid 运行时切换豪猪项目 ID。NewHandler 组装 AutoEnroll 后
	// 自动接上（见 NewHandler）；main 无需注入。nil = 自动加号未启用，
	// WebUI 改 sid 只落盘（重启后生效）。
	SetHaozhumaSid func(sid string)
	// SetHaozhumaFetch 运行时更新豪猪取号策略（author/uid/uids/isp）。
	// NewHandler 组装 AutoEnroll 后自动接上。nil = 未启用，只落盘。
	SetHaozhumaFetch func(author, uid string, uids []string, isp string)
	// ReplaceHaozhumaClient 运行时更换豪猪客户端（WebUI 改鉴权）。
	// NewHandler 组装 AutoEnroll 后自动接上。nil = 未启用，只落盘
	//（重启后生效）。
	ReplaceHaozhumaClient func(c *haozhuma.Client) error
	// FallbackModeEcho 当前兜底挂载状态回显（前端切换按钮用）。
	// NewHandler 组装后自动接上；无 AutoEnroll 时返回 false。
	FallbackModeEcho func() bool
	// HaozhumaH5 is initialized before serving, with optional encrypted storage.
	HaozhumaH5 *haozhumah5.Client
	// SetHaozhumaH5Session is retained for transient legacy callers.
	SetHaozhumaH5Session func(session string)
	// SetAutoEnrollLimits 运行时更新自动加号任务控制参数（余额阈值/熔断）。
	// NewHandler 组装 AutoEnroll 后自动接上。nil = 未启用，只落盘。
	SetAutoEnrollLimits func(minBalance float64, consecutiveFails int)
	// SetAutoEnrollRetry 运行时更新两次尝试间隔。nil = 未启用，只落盘。
	SetAutoEnrollRetry func(seconds int)
	// SetRequestLogRetention 运行时更新请求日志保留策略（main 注入：推给
	// metricsstore 的 SetRetention）。nil = 未启用持久化存储，WebUI 改
	// 保留策略只落盘（重启后生效）。
	SetRequestLogRetention func(days, rows int)
	// AutoEnroll 豪猪自动加号（NewHandler 内部组装）。nil = 未启用该端点。
	AutoEnroll *AutoEnroller
	// UIDWatcher 对接码监控值班员（main 组装后注入；与 AutoEnroll 共享
	// 加号链路）。nil = 未启用监控（GET /watch 回 503）。
	UIDWatcher *UIDWatcher
	// WatchStatePath watcher 状态文件路径（main 从 state.json 目录推导；
	// watcher 持久化额度/per-uid 基线用）。
	WatchStatePath string
	// AutoEnrollLedger 号码账本落盘路径。号码取走后会占住豪猪的并发额度，
	// 额度满了后续取号全部失败（报"余额不足,请释放拉黑后再取号"）。落盘后
	// 容器被 SIGKILL 重启也能在下次启动时补释放（见 ReclaimOrphans）。
	// 空 = 不落盘（只用内存账本，任务收尾仍会兜底释放）。
	AutoEnrollLedger string
	// SMSDebugPath SMS 诊断日志路径（state.json 同目录；空 = 关闭）。
	// 记录完整手机号与短信原文，只落本机文件不回传控制台，1 MiB 上限
	// 自动轮转。见 AutoEnroller.smsDebug。
	SMSDebugPath string
	// GrowthJobMarkPath 批跑恢复标记落盘路径（state.json 同目录；空 = 不落盘）。
	// 全部账号批跑（all 模式）开始时写入待跑账号清单，逐账号完成即划掉，
	// 全部跑完删除。进程重启后 main 检测到标记自动重新拉起剩余账号
	//（动作幂等：已完成的秒级跳过）。
	GrowthJobMarkPath string
	GrowthBudget      *growthlimit.Budget
	// GrowthLedgerPath 一次性任务台账落盘路径（state.json 同目录；空 = 纯内存）。
	// 记录每账号每任务的领取时间与积分/能量收益，重启不丢；查询端点合并
	// 上游 claimed 对账产出三态视图（完成/部分/未开始）。
	GrowthLedgerPath string
	// GrowthLedgerStore 台账 DB 后端（statestore.Store 经适配注入）。
	// 非 nil 时优先于 GrowthLedgerPath 的文件模式：逐条写库 + 启动全量加载，
	// GrowthLedgerPath 退化为"旧 JSON 的一次性导入源"。nil = 文件模式。
	GrowthLedgerStore GrowthLedgerStore
	UpdateSchedule    func(checkinHours, keepaliveHours []int)
	// ReconfigureSchedule 完整排程热更新（五类任务时点 + 开关）。控制台保存
	// schedule 卡片时调用；nil = 走 UpdateSchedule（老部署语义）。
	ReconfigureSchedule func(checkinHours, travelHours, activityHours, keepaliveHours, blackcatHours []int,
		checkinDisabled, travelDisabled, activityDisabled, keepaliveDisabled, blackcatDisabled bool)
	// TravelNow / ActivityNow 手动触发猫猫旅行巡检 / 活跃上报（控制台按钮）。
	TravelNow   func()
	ActivityNow func()
	// SchoolNow 手动触发开学季活动闭环（控制台按钮；排程每日自动跑）。
	SchoolNow func()
	// ScheduleEnabled 解析后的排程开关（main 从 config 传入；零值 = 全关，
	// 与 scheduler.Config 的 *Disabled 语义互补）。
	ScheduleEnabled struct {
		AutoenrollGrowthTasks bool
	}
	MaxRotate int // 单请求最多换号次数，默认 3
	// Session 会话粘性路由器（可选；nil = 关闭粘性，纯 Pick 轮换）。
	Session      *session.Router
	CacheRouting cacheroute.Config
	// StickyCount 返回当前粘性会话绑定数（供 /status）；nil 时报告 0。
	StickyCount func() int
	// RedisMode 观测字段（"upstash" / "noop"），供 /status 透出。
	RedisMode    string
	SoftCooldown time.Duration // 429 冷却，默认 60s
	RefreshSkew  time.Duration // token 提前刷新窗口，默认 10m
	// RestrictionHold caps the regional chat protection pause after multiple
	// explicit account restrictions. <= 0 disables regional pauses; a single
	// explicit restriction always stops the current request without rotation.
	RestrictionHold time.Duration
	// FrontendDir 静态控制台资源目录（默认 "frontend"，相对进程工作目录）。
	// 只放行 index.html 与 assets/index-<hash>.{js,css}，见 staticConsole。
	FrontendDir string
	// TrustedProxies 是允许其 X-Forwarded-For / X-Real-IP 生效的反向代理地址，
	// 支持单地址或 CIDR。空 = 谁都不信（安全默认，直接用 RemoteAddr）。
	// 只有确定服务一定在代理后面、且直连不可达时才配置，否则攻击者可以伪造
	// 头来绕开基于 IP 的解锁锁定。
	TrustedProxies  []string
	ResponseStore   ResponseStore
	ResponseHistory responsehistory.Policy
	MetricsStore    MetricsStore
	RequestLogStore RequestLogStore
	CompletionStore CompletionStore // optional atomic writer replacing separate metric/log writes
	CreditPolicy    CreditPolicy
	Passthrough     bool
	// DisableResponses 关闭 Responses 端点（/v1/responses、/responses
	// 返回 404）。反转语义（而不是 ResponsesAPI）是因为 Config 零值必须
	// 保持"端点开"——大量单测直接构造 Config{}，默认关会全部打挂。
	// main 从 features.responses_api 反转后传入。
	DisableResponses bool
	AnthropicAPI     bool
	// Zero value permits the default strict-tool downgrade policy.
	RejectAnthropicStrict bool
	// SetSanitizeFingerprints / SetCodexCompat / SetDSHCompat 把 WebUI 保存的特性开关
	// 推到 upstream Client（运行时即时生效）。可选：nil 时仅更新 handler 本地副本。
	SetSanitizeFingerprints func(bool)
	SetCodexCompat          func(bool)
	SetDSHCompat            func(bool)
	// SetUpstreamTimeouts 把 WebUI 保存的上游超时推到 upstream Client。
	// 参数单位：秒；streamTotal/streamIdle 0 = 不限/不查（与 config 语义一致，
	// 但不支持 -1 关闭——WebUI 上「0」即代表关闭，落盘时再翻译回 -1）。
	// 可选：nil 时仅落盘（重启后生效）。
	SetUpstreamTimeouts func(requestSecs, streamTotalSecs, streamIdleSecs int)
	// MaxRequestBodyBytes 请求体大小上限（字节）。0 = 默认 8 MB。
	// main 从 config.json 的 max_request_body_mb 解析（MB → 字节）后传入；
	// WebUI 保存后经 featuresMu 保护的 h.maxRequestBody 即时生效。
	MaxRequestBodyBytes int
}

// ResponseStore is the optional persistence used by
// previous_response_id across restarts and replicas.
type ResponseStore interface {
	SaveResponse(id string, data []byte, ttl time.Duration)
	LoadResponse(id string) ([]byte, bool)
}

// Handler 主路由。
type Handler struct {
	monitor trafficMonitor
	// Optional per-handler provider inventory. The zero value uses the built-in providers.
	providerRoutes    *providerRegistry
	inferenceResults  completionCounters
	webAuthority      webAuthorityState
	requestCapture    captureManager
	restrictions      restrictionGate
	waf               wafIPGate
	wafRetryWait      func(context.Context) error // optional deterministic test wait
	cacheRouter       *cacheroute.Router
	sessionResolver   *session.Resolver
	cfg               Config
	mux               *http.ServeMux
	sessionsMu        sync.Mutex
	sessions          map[string]time.Time
	configMu          settings.Store
	configDrainedUIDs pendingUIDRemovals
	accountAdminMu    *sync.Mutex // shared with collection credential commits
	accountTransferMu sync.Mutex  // bounds concurrent password derivation work
	handoffPeerRateMu sync.Mutex
	handoffPeerRates  handoffPeerRateState
	responsesMu       sync.Mutex
	responseHistory   map[string]*storedResponse
	responseBytes     int64
	responseOrder     responseHistoryHeap
	responseExpiry    responseExpiryHeap
	responsePolicy    responsehistory.Policy
	unlockRateMu      sync.Mutex
	unlockAttempts    map[string]unlockAttempt
	// 全局解锁失败窗口（跨 IP），见 recordGlobalUnlockFailureLocked。
	unlockGlobalFailures     int
	unlockGlobalWindowStart  time.Time
	unlockGlobalBlockedUntil time.Time

	// featuresMu 保护运行时可变的特性开关与费率（WebUI 保存即时生效，
	// 同时落盘 config.json 供重启后保持）。读侧在请求热路径，写侧仅管理
	// 端点，锁竞争可忽略。
	featuresMu               sync.RWMutex
	h5Mu                     sync.RWMutex
	h5UpdateMu               sync.Mutex
	passthrough              bool
	responsesOff             bool
	anthropicAPI             bool
	anthropicStrictDowngrade bool
	creditPolicy             CreditPolicy
	// maxRequestBody 请求体大小上限（字节）。WebUI「请求体大小限制」卡片
	// 保存后即时生效（下一个请求按新上限判定）。与特性开关共用 featuresMu：
	// 读侧在每条 chat/responses 请求的入口，纯内存读，锁开销可忽略。
	maxRequestBody int
	sanitizeHooks  struct {
		// upstream SetSanitizeFingerprints / SetCodexCompat / SetDSHCompat 回调；nil 时
		// （如单测直接构造 Handler）仅更新本地副本，不外呼。
		setSanitize func(bool)
		setCodex    func(bool)
		setDSH      func(bool)
	}

	// growthLocks 成长任务 per-account 互斥（growthtasks.go）。
	growthLocks growthTaskLocks
	// growthRunner 成长任务执行池（growthrunner.go）：所有触发源共用的
	// 单队列串行执行器。
	growthRunner growthRunner
	// ledgerReconCache 台账上游对账结果缓存（growthledger.go）：领奖时
	// 主动失效，TTL 10 分钟兜上游侧手动领奖的窗口。
	ledgerReconCache ledgerCache
	// growthJobs 一键完成异步任务注册表（growthjobs.go）。
	growthJobs growthJobRegistry
	// growthLedger 一次性任务持久台账（growthledger.go）：领取记录 + 积分收益。
	// nil = 不落盘（测试里可能不初始化，record 前判空）。
	growthLedger *growthLedger
}

type unlockAttempt struct {
	windowStart  time.Time
	failures     int
	blockedUntil time.Time
}

type storedResponseWire struct {
	Messages  []map[string]any `json:"messages"`
	Owner     string           `json:"owner,omitempty"`
	ParentID  string           `json:"parent_id,omitempty"`
	RouteKey  string           `json:"route_key"`
	CreatedAt int64            `json:"created_at_unix_ms,omitempty"`
	ExpiresAt int64            `json:"expires_at_unix_ms,omitempty"`
}

const (
	// Handler 未注入上限时使用配置包的默认值。
	defaultMaxRequestBodyBytes = bodylimit.DefaultMB * bodylimit.BytesPerMB
	unlockFailureLimit         = 5
	unlockFailureWindow        = time.Minute
	unlockBlockDuration        = 5 * time.Minute
	// 全局解锁上限：per-IP 锁定挡不住换 IP 的暴力破解，这一层让整体速率有上界。
	unlockGlobalFailureLimit  = 50
	unlockGlobalWindow        = 5 * time.Minute
	unlockGlobalBlockDuration = 15 * time.Minute
)

// NewHandler 构建 handler。
func NewHandler(cfg Config) *Handler {
	if cfg.MaxRotate <= 0 {
		cfg.MaxRotate = 3
	}
	if cfg.SoftCooldown <= 0 {
		cfg.SoftCooldown = 60 * time.Second
	}
	if cfg.RefreshSkew <= 0 {
		cfg.RefreshSkew = accountpolicy.DefaultRenewBefore
	}
	if cfg.GrowthBudget == nil {
		cfg.GrowthBudget = growthlimit.New(growthlimit.Default)
	}
	h := &Handler{cfg: cfg, mux: http.NewServeMux(), sessions: make(map[string]time.Time), responseHistory: make(map[string]*storedResponse), unlockAttempts: make(map[string]unlockAttempt)}
	if cfg.Session != nil {
		h.sessionResolver = cfg.Session.Resolver()
	} else {
		secret := cfg.APIKey
		if secret == "" {
			secret = cfg.FrontendPassword
		}
		var salt []byte
		if secret != "" {
			sum := sha256.Sum256([]byte("wb2api/session-salt/v1\x00" + secret))
			salt = sum[:]
		}
		h.sessionResolver = session.NewResolver(salt)
	}
	h.accountAdminMu = cfg.AccountAdminLock
	if h.accountAdminMu == nil {
		h.accountAdminMu = &sync.Mutex{}
	}
	policy := cfg.ResponseHistory
	if policy == (responsehistory.Policy{}) {
		policy = responsehistory.Default()
	}
	if err := policy.Validate(); err != nil {
		panic(err) // main validates configuration before constructing a handler.
	}
	if cfg.RelayOnly {
		// A candidate reads history but cannot overwrite the active owner's
		// retention policy with its startup configuration.
		h.responsePolicy = policy
	} else {
		h.setResponseHistoryPolicy(policy)
	}
	if h.cfg.Traffic == nil {
		h.cfg.Traffic = traffic.New(nil)
	}
	if cfg.Session != nil && !cfg.CacheRouting.Disabled {
		var err error
		h.cacheRouter, err = cacheroute.New(cfg.CacheRouting)
		if err != nil {
			log.Printf("cache routing disabled: %v", err)
		}
	}
	if cfg.Pool != nil && h.cacheRouter != nil && !cfg.RelayOnly {
		c := h.cacheRouter.Config()
		cfg.Pool.ConfigureAdmission(pool.AdmissionConfig{
			Enabled:              !c.Shadow && !c.ProtectionDisabled,
			FairQueue:            !c.Shadow && !c.FairQueueDisabled,
			LeaseMin:             c.LeaseMin,
			LeaseMax:             c.LeaseMax,
			ReservedSlots:        c.ReservedSlots,
			QueueAging:           c.QueueAging,
			MaxSessions:          c.MaxEntries,
			MaxPendingPerSession: c.MaxPendingPerSession,
		})
	}
	ledgerImportPath := cfg.GrowthLedgerPath
	if cfg.RelayOnly {
		ledgerImportPath = "" // Importing legacy state is a management-owner action.
	}
	h.growthLedger = newGrowthLedger(ledgerImportPath, cfg.GrowthLedgerStore)
	// 运行时特性开关/费率从启动配置拷贝一份；WebUI 保存时经 updateFeatures
	// 同时改这里和 upstream Client（见 saveAdminConfig）。sanitizeHooks 为 nil
	// 时（单测直接构造 Handler）只更新本地副本。
	h.passthrough = cfg.Passthrough
	h.responsesOff = cfg.DisableResponses
	h.anthropicAPI = cfg.AnthropicAPI
	h.anthropicStrictDowngrade = !cfg.RejectAnthropicStrict
	h.creditPolicy = cfg.CreditPolicy
	// 请求体上限同样拷贝一份运行时副本：cfg 未注入（老部署/单测零值）时
	// 零值 Config 使用默认 8 MB。
	h.maxRequestBody = cfg.MaxRequestBodyBytes
	if h.maxRequestBody <= 0 {
		h.maxRequestBody = defaultMaxRequestBodyBytes
	}
	// 真实首字测速的账号来源：分组存储 + 账号池都在 Handler 手里，这里注入。
	if cfg.ReqProxy != nil && cfg.Pool != nil {
		cfg.ReqProxy.SetTTFBAccounts(ttfbAccountSource{h: h})
		cfg.ReqProxy.SetTTFBRefresher(ttfbTokenRefresher{h: h})
	}
	// 代理分组解析器：账号归属分组 → 绑定的代理分组并集（D4）。
	// Groups 或 ReqProxy 未启用时不注入（Pool.groupResolver=nil = 不限制）。
	if cfg.ReqProxy != nil && cfg.Groups != nil {
		cfg.ReqProxy.SetGroupResolver(proxyGroupResolver{h: h})
		// 默认绑定种子：default 账号分组首次没有代理绑定时自动绑定到
		// 默认代理分组（pg_default）。仅在该键不存在时写入——管理员
		// 之后可改可清空（清空 = 回到"不限制"），种子不再复活。
		if binds := cfg.Groups.ProxyBindingsOf(groups.DefaultGroup); !cfg.RelayOnly && len(binds) == 0 {
			// 区分"键不存在"与"键存在但为空列表"：后者是管理员显式
			// 清空过的，尊重之。SnapshotProxyBindings 里两者都表现为
			// 空，这里直接看原始存储。
			if !cfg.Groups.HasProxyBindings(groups.DefaultGroup) {
				if err := cfg.Groups.SetProxyBindings(groups.DefaultGroup, []string{reqproxy.DefaultProxyGroupID}); err == nil {
					log.Printf("[groups] default 账号分组初始绑定到默认代理分组 %s（可在管理页修改）", reqproxy.DefaultProxyGroupID)
				}
			}
		}
	}
	h.featuresMu.Lock()
	h.sanitizeHooks.setSanitize = cfg.SetSanitizeFingerprints
	h.sanitizeHooks.setCodex = cfg.SetCodexCompat
	h.sanitizeHooks.setDSH = cfg.SetDSHCompat
	h.featuresMu.Unlock()
	legal := project.ReleaseLegalHandler()
	h.mux.Handle("/legal", legal)
	h.mux.Handle("/legal/", legal)
	h.mux.HandleFunc("POST /v1/messages", h.withAnthropicAuth(h.anthropicMessages))
	h.mux.HandleFunc("POST /v1/chat/completions", h.withAuth(h.chatCompletions))
	h.mux.HandleFunc("POST /v1/responses", h.withAuth(h.responses))
	h.mux.HandleFunc("GET /v1/models", h.withModelsAuth(h.models))
	h.mux.HandleFunc("GET /v1/models/{model...}", h.withModelsAuth(h.model))
	// Some OpenAI-compatible clients append endpoint paths to a bare base URL.
	// Route these aliases through exactly the same authentication and handlers.
	h.mux.HandleFunc("POST /chat/completions", h.withAuth(h.chatCompletions))
	h.mux.HandleFunc("POST /responses", h.withAuth(h.responses))
	h.mux.HandleFunc("GET /models", h.withModelsAuth(h.models))
	h.mux.HandleFunc("GET /models/{model...}", h.withModelsAuth(h.model))
	h.mux.HandleFunc("GET /status", h.withAuth(h.status))
	h.mux.HandleFunc("GET /stats", h.withAuth(h.stats))
	h.mux.HandleFunc("GET /admin/traffic", h.withFrontend(h.trafficStats))
	h.mux.HandleFunc("GET /admin/model-cycles", h.withFrontend(h.modelCycles))
	h.mux.HandleFunc("GET /admin/model-forecast", h.withFrontend(h.modelForecast))
	h.mux.HandleFunc("PUT /admin/model-forecast", h.withFrontend(h.saveModelForecast))
	h.mux.HandleFunc("GET /admin/traffic/live", h.withFrontend(h.trafficStream))
	h.mux.HandleFunc("GET /requests", h.withAuth(h.requests))
	h.mux.HandleFunc("GET /v1/requests", h.withAuth(h.requests))
	h.mux.HandleFunc("GET /healthz", h.healthz)
	h.mux.HandleFunc("POST /admin/unlock", h.unlock)
	h.mux.HandleFunc("GET /admin/config", h.withFrontend(h.adminConfig))
	// Console metadata has its own admin-only route. Public model APIs may be
	// disabled at the ingress without preventing the console from loading.
	h.mux.HandleFunc("GET /admin/models", h.withFrontend(h.models))
	h.mux.HandleFunc("GET /admin/playground/options", h.withFrontend(h.playgroundOptions))
	h.mux.HandleFunc("POST /admin/playground/responses", h.withFrontend(h.playgroundResponses))
	h.mux.HandleFunc("POST /admin/playground/chat/completions", h.withFrontend(h.playgroundChat))
	h.mux.HandleFunc("POST /admin/config", h.withFrontend(h.saveAdminConfig))
	h.mux.HandleFunc("GET /admin/request-capture", h.withFrontend(h.requestCaptureAPI))
	h.mux.HandleFunc("GET /admin/request-capture/{id}", h.withFrontend(h.requestCaptureAPI))
	h.mux.HandleFunc("POST /admin/request-capture", h.withFrontend(h.requestCaptureAPI))
	h.mux.HandleFunc("DELETE /admin/request-capture", h.withFrontend(h.requestCaptureAPI))
	h.registerPromptGuard()
	h.registerCollection()
	h.registerCodeArts()
	h.registerRaccoon()
	h.registerCodeArtsEntitlements()
	h.registerCodeArtsHandoffs()
	h.registerAccountRegistry(h.mux)
	// 分组 + 密钥管理（多密钥体系）。分组存储未启用时端点回 503。
	h.mux.HandleFunc("GET /admin/groups", h.withFrontend(h.adminGroups))
	h.mux.HandleFunc("POST /admin/groups", h.withFrontend(h.adminGroups))
	h.mux.HandleFunc("PUT /admin/groups/{name}", h.withFrontend(h.adminGroup))
	h.mux.HandleFunc("DELETE /admin/groups/{name}", h.withFrontend(h.adminGroup))
	h.mux.HandleFunc("GET /admin/groups/{name}/proxy-bindings", h.withFrontend(h.adminGroupProxyBindings))
	h.mux.HandleFunc("PUT /admin/groups/{name}/proxy-bindings", h.withFrontend(h.adminGroupProxyBindings))
	h.mux.HandleFunc("POST /admin/groups/auto-detect-regions", h.withFrontend(h.adminAutoDetectRegions))
	h.mux.HandleFunc("GET /admin/accounts/{uid}/groups", h.withFrontend(h.adminAccountGroups))
	h.mux.HandleFunc("PUT /admin/accounts/{uid}/groups", h.withFrontend(h.adminAccountGroups))
	h.mux.HandleFunc("GET /admin/keys", h.withFrontend(h.adminKeys))
	h.mux.HandleFunc("POST /admin/keys", h.withFrontend(h.adminKeys))
	h.mux.HandleFunc("PUT /admin/keys/{id}", h.withFrontend(h.adminKey))
	h.mux.HandleFunc("DELETE /admin/keys/{id}", h.withFrontend(h.adminKey))
	h.mux.HandleFunc("POST /admin/checkin", h.withFrontend(h.runCheckin))
	h.mux.HandleFunc("POST /admin/credits/refresh", h.withFrontend(h.refreshCredits))
	h.mux.HandleFunc("POST /admin/account/url", h.withFrontend(h.accountURL))
	h.mux.HandleFunc("GET /admin/account/{uid}/details", h.withFrontend(h.accountDetails))
	h.mux.HandleFunc("POST /admin/account/poll", h.withFrontend(h.accountPoll))
	// 短信直登：发码 + 验码落盘，省掉浏览器授权。
	h.mux.HandleFunc("POST /admin/account/sms/send", h.withFrontend(h.accountSMSSend))
	h.mux.HandleFunc("POST /admin/account/sms/verify", h.withFrontend(h.accountSMSVerify))
	h.mux.HandleFunc("POST /admin/account/sms/captcha", h.withFrontend(h.accountSMSSubmitCaptcha))
	h.mux.HandleFunc("POST /admin/account/sms/auto-enroll", h.withFrontend(h.accountSMSAutoEnroll))
	h.mux.HandleFunc("GET /admin/account/sms/auto-enroll", h.withFrontend(h.accountSMSAutoEnrollStatus))
	h.mux.HandleFunc("POST /admin/account/sms/auto-enroll/stop", h.withFrontend(h.accountSMSAutoEnrollStop))
	// 一键释放豪猪名下所有占用号码（cancelAllRecv）：额度被旧号占满时的
	// 手动兜底，对齐豪猪后台的"释放全部"按钮。
	h.mux.HandleFunc("POST /admin/account/sms/release-all", h.withFrontend(h.accountSMSReleaseAll))
	// 豪猪凭据验证（不保存）+ 账户概览（余额/占用/账本）。
	h.mux.HandleFunc("POST /admin/account/sms/haozhuma/verify", h.withFrontend(h.haozhumaVerify))
	h.mux.HandleFunc("GET /admin/account/sms/platforms/{provider}/summary", h.withFrontend(h.smsProfileProbe))
	h.mux.HandleFunc("POST /admin/account/sms/platforms/{provider}/verify", h.withFrontend(h.smsProfileProbe))
	h.mux.HandleFunc("GET /admin/account/sms/haozhuma/summary", h.withFrontend(h.haozhumaSummary))
	// 豪猪 H5 增强（P1，可选）：粘贴 PHPSESSID / 项目搜索 / 对接码列表。
	// HaozhumaH5 为 nil 时三个端点统一 503（前端退化为手填模式）。
	h.mux.HandleFunc("POST /admin/account/sms/haozhuma/h5-session", h.withFrontend(h.haozhumaH5Session))
	h.mux.HandleFunc("GET /admin/account/sms/haozhuma/projects", h.withFrontend(h.haozhumaProjects))
	h.mux.HandleFunc("GET /admin/account/sms/haozhuma/uids", h.withFrontend(h.haozhumaUIDs))
	h.mux.HandleFunc("POST /admin/account/sms/haozhuma/add-uid", h.withFrontend(h.haozhumaAddUID))
	h.mux.HandleFunc("GET /admin/account/sms/haozhuma/my-uids", h.withFrontend(h.haozhumaMyUIDs))
	// 对接码监控 + 额度化自动加号（UID Watcher）。UIDWatcher 为 nil（豪猪
	// H5 或自动加号未配置）时 GET 返回 503 语义的可用性标记。
	h.mux.HandleFunc("PATCH /admin/account/sms/haozhuma/watch", h.withFrontend(h.monitorEnabledPatch))
	h.mux.HandleFunc("GET /admin/account/sms/haozhuma/watch", h.withFrontend(h.haozhumaWatchGet))
	h.mux.HandleFunc("PUT /admin/account/sms/haozhuma/watch", h.withFrontend(h.haozhumaWatchPut))
	h.mux.HandleFunc("POST /admin/account/sms/haozhuma/watch/budget", h.withFrontend(h.haozhumaWatchBudget))
	h.mux.HandleFunc("GET /admin/proxy/status", h.withFrontend(h.proxyStatus))
	// 请求代理模块（reqproxy）：与上面的登录代理池完全独立的新命名空间。
	h.mux.HandleFunc("GET /admin/reqproxy/config", h.withFrontend(h.reqproxyConfigGet))
	h.mux.HandleFunc("PUT /admin/reqproxy/config", h.withFrontend(h.reqproxyConfigPut))
	h.mux.HandleFunc("GET /admin/reqproxy/subscriptions", h.withFrontend(h.reqproxySubsGet))
	h.mux.HandleFunc("POST /admin/reqproxy/subscriptions", h.withFrontend(h.reqproxySubsPost))
	h.mux.HandleFunc("PUT /admin/reqproxy/subscriptions/{id}", h.withFrontend(h.reqproxySubPutDelete))
	h.mux.HandleFunc("DELETE /admin/reqproxy/subscriptions/{id}", h.withFrontend(h.reqproxySubPutDelete))
	h.mux.HandleFunc("POST /admin/reqproxy/subscriptions/{id}/refresh", h.withFrontend(h.reqproxySubRefresh))
	h.mux.HandleFunc("POST /admin/reqproxy/subscriptions/preview", h.withFrontend(h.reqproxySubPreview))
	// 代理分组管理 + 手动节点归组。
	h.mux.HandleFunc("GET /admin/reqproxy/groups", h.withFrontend(h.reqproxyGroupsGet))
	h.mux.HandleFunc("POST /admin/reqproxy/groups", h.withFrontend(h.reqproxyGroupsPost))
	h.mux.HandleFunc("PUT /admin/reqproxy/groups/{id}", h.withFrontend(h.reqproxyGroupPutDelete))
	h.mux.HandleFunc("DELETE /admin/reqproxy/groups/{id}", h.withFrontend(h.reqproxyGroupPutDelete))
	h.mux.HandleFunc("PUT /admin/reqproxy/nodes/{id}/group", h.withFrontend(h.reqproxyNodeGroup))
	h.mux.HandleFunc("PUT /admin/reqproxy/nodes/group", h.withFrontend(h.reqproxyNodesGroupBatch))
	h.mux.HandleFunc("GET /admin/reqproxy/nodes", h.withFrontend(h.reqproxyNodesGet))
	h.mux.HandleFunc("POST /admin/reqproxy/nodes/import", h.withFrontend(h.reqproxyNodesImport))
	h.mux.HandleFunc("DELETE /admin/reqproxy/nodes/{id}", h.withFrontend(h.reqproxyNodeDelete))
	h.mux.HandleFunc("GET /admin/reqproxy/slots", h.withFrontend(h.reqproxySlotsGet))
	h.mux.HandleFunc("PUT /admin/reqproxy/slots/{id}", h.withFrontend(h.reqproxySlotPut))
	h.mux.HandleFunc("GET /admin/reqproxy/bindings", h.withFrontend(h.reqproxyBindingsGet))
	h.mux.HandleFunc("PUT /admin/reqproxy/bindings/{uid}", h.withFrontend(h.reqproxyBindingPut))
	h.mux.HandleFunc("POST /admin/reqproxy/health/run", h.withFrontend(h.reqproxyHealthRun))
	h.mux.HandleFunc("POST /admin/reqproxy/health/run/{node_id}", h.withFrontend(h.reqproxyHealthRun))
	h.mux.HandleFunc("POST /admin/reqproxy/ttfb/run", h.withFrontend(h.reqproxyTTFBRun))
	h.mux.HandleFunc("POST /admin/reqproxy/rebalance", h.withFrontend(h.reqproxyRebalancePost))
	h.mux.HandleFunc("POST /admin/reqproxy/prewarm", h.withFrontend(h.reqproxyPrewarmPost))
	h.mux.HandleFunc("POST /admin/reqproxy/compact", h.withFrontend(h.reqproxyCompactPost))
	h.mux.HandleFunc("POST /admin/reqproxy/reassign", h.withFrontend(h.reqproxyReassignPost))
	h.mux.HandleFunc("GET /admin/reqproxy/jobs", h.withFrontend(h.reqproxyJobsGet))
	h.mux.HandleFunc("GET /admin/reqproxy/events", h.withFrontend(h.reqproxyEventsGet))
	h.mux.HandleFunc("POST /admin/reqproxy/rules/preview", h.withFrontend(h.reqproxyRulesPreview))
	h.mux.HandleFunc("POST /admin/account/{uid}/enable", h.withFrontend(h.enableAccount))
	h.mux.HandleFunc("POST /admin/accounts/batch", h.withFrontend(h.accountBatch))
	h.mux.HandleFunc("POST /admin/account/{uid}/disable", h.withFrontend(h.disableAccount))
	h.mux.HandleFunc("POST /admin/account/{uid}/clear-cooldown", h.withFrontend(h.clearCooldownAccount))
	h.mux.HandleFunc("POST /admin/account/{uid}/checkin", h.withFrontend(h.checkinAccount))
	h.mux.HandleFunc("POST /admin/account/{uid}/keepalive", h.withFrontend(h.keepaliveAccount))
	h.mux.HandleFunc("DELETE /admin/account/{uid}", h.withFrontend(h.deleteAccount))
	h.mux.HandleFunc("POST /admin/accounts/export", h.withFrontend(h.exportAccounts))
	h.mux.HandleFunc("POST /admin/accounts/import/preview", h.withFrontend(h.previewAccountImport))
	h.mux.HandleFunc("POST /admin/accounts/import", h.withFrontend(h.importAccounts))
	// 成长任务中心：任务列表 / 接受 / 领奖 / 一键完成（单任务/全量/全部账号）。
	h.mux.HandleFunc("GET /admin/account/{uid}/tasks", h.withFrontend(h.accountTasks))
	h.mux.HandleFunc("POST /admin/account/{uid}/tasks/accept", h.withFrontend(h.accountTaskAccept))
	h.mux.HandleFunc("POST /admin/account/{uid}/tasks/accept_all", h.withFrontend(h.accountTaskAcceptAll))
	h.mux.HandleFunc("POST /admin/account/{uid}/tasks/claim", h.withFrontend(h.accountTaskClaim))
	h.mux.HandleFunc("POST /admin/account/{uid}/tasks/auto", h.withFrontend(h.accountTaskAuto))
	h.mux.HandleFunc("POST /admin/account/{uid}/tasks/auto_all", h.withFrontend(h.accountTaskAutoAll))
	h.mux.HandleFunc("POST /admin/tasks/auto_all", h.withFrontend(h.allAccountsTaskAutoAll))
	// 手动触发猫猫旅行巡检 / 活跃上报。
	h.mux.HandleFunc("POST /admin/travel", h.withFrontend(h.runTravel))
	h.mux.HandleFunc("POST /admin/activity", h.withFrontend(h.runActivity))
	// 开学季活动：手动触发全账号闭环（排程每日自动跑，端点供即时补跑）+ 状态查询。
	h.mux.HandleFunc("POST /admin/school", h.withFrontend(h.runSchool))
	h.mux.HandleFunc("GET /admin/school/status", h.withFrontend(h.schoolStatus))
	// 成长任务异步 job 进度查询（一键完成的后台任务状态）。
	h.mux.HandleFunc("GET /admin/growth/jobs", h.withFrontend(h.growthJobList))
	h.mux.HandleFunc("GET /admin/growth/jobs/{id}", h.withFrontend(h.growthJobStatus))
	// 成长任务持久台账：一次性任务完成情况 + 积分收益（三态统计）。
	h.mux.HandleFunc("GET /admin/growth/ledger", h.withFrontend(h.growthLedgerOverview))
	h.startGrowthJobSweeper()
	// 先组装待配置的加号器；供应商启动失败时仍允许从控制台配置 E码云。
	// 验证通过后由 ApplySMSUpdate 原子发布客户端，无需重启。
	if cfg.SMSLogin != nil {
		h.cfg.AutoEnroll = NewAutoEnroller(
			cfg.SMSLogin, cfg.HaozhumaClient, cfg.HaozhumaSid,
			func(cred accountCredential, region string) (map[string]any, int, error) {
				return h.persistAccount(cred, region)
			},
			func(mobile string) (string, bool) {
				st, ok := h.findAccountByMobile(mobile)
				if !ok {
					return "", false
				}
				return st.Nickname, true
			},
			func(uid string, gs []string) error {
				if h.cfg.Groups == nil {
					return nil // 分组存储未启用：登记是无操作
				}
				// 区域校验：自动加号拉的都是中国区账号，目标分组区域
				// 必须兼容 cn（default/all 或 cn 分组）。
				return h.setAccountGroupsChecked(uid, gs)
			},
		)
		h.cfg.AutoEnroll.SetLedgerPath(cfg.AutoEnrollLedger)
		h.cfg.AutoEnroll.SetSMSDebugPath(cfg.SMSDebugPath)
		// 成长任务联动：schedule.autoenroll_growth_tasks 开启时，加号成功
		// 即自动跑一遍 17 项任务自动化。默认关（任务链含真实短对话）。
		// 提交到全局执行池（与手动批跑共用队列）：排队串行执行、进度卡/
		// jobs 列表可见、不与其它触发源并发撞同一账号。
		if cfg.ScheduleEnabled.AutoenrollGrowthTasks {
			h.cfg.AutoEnroll.SetOnAccountEnrolled(func(uid string) {
				a := h.cfg.Pool.AuthByUID(uid)
				if a == nil || a.Region() == "global" {
					return
				}
				job := h.growthJobs.newJob(uid, "account")
				if h.growthSubmitAccount(job, a) {
					log.Printf("auto-enroll: 新号 %s 已入队自动成长任务（autoenroll_growth_tasks=on）", uid)
				} else if message := job.admissionFailure(); message != "" {
					log.Printf("auto-enroll: 新号 %s 成长任务未入队：%s", uid, message)
				} else {
					log.Printf("auto-enroll: 新号 %s 已在执行队列中，跳过重复入队", uid)
				}
			})
		}
		// WebUI 运行时切换项目 ID 直接推给 AutoEnroll（组装在 NewHandler
		// 内部，main 拿不到指针，这里自接回调最省事）。
		h.cfg.SetHaozhumaSid = h.cfg.AutoEnroll.SetSid
		// 取号策略热改（author/uid/uids/isp）与任务控制参数同理；ReplaceClient
		// 的运行态保护（ErrBusyAuth）在 AutoEnroller 内部。
		h.cfg.SetHaozhumaFetch = h.cfg.AutoEnroll.UpdateFetchOptions
		// 对接码池自动生命周期：失效码出池后，从 config 的 uids 删掉 +
		// 经 H5 type=41 从豪猪账户移出（"用完自动移出账户"）。
		h.cfg.AutoEnroll.SetOnUIDsDrained(func(uids []string) {
			if len(uids) == 0 {
				return
			}
			if err := h.persistDrainedUIDs(uids); err != nil {
				log.Printf("[haozhuma] 对接码池出池后写回 config 失败: %v", err)
			}
			// 2) 豪猪账户：H5 type=41 移出（H5 未配置时跳过——账户侧残留
			// 无害，用户下次保存配置时同步逻辑会清掉）。
			if c := h.H5Client(); c != nil {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				if err := c.RemoveUIDs(ctx, uids); err != nil {
					log.Printf("[haozhuma] 对接码 %v 从账户移出失败: %v", uids, err)
				} else {
					log.Printf("[haozhuma] 对接码 %v 已自动移出豪猪账户（用完/失效）", uids)
				}
			}
		})
		h.cfg.ReplaceHaozhumaClient = h.cfg.AutoEnroll.ReplaceClient
		h.cfg.FallbackModeEcho = h.cfg.AutoEnroll.FallbackMounted
		h.cfg.SetAutoEnrollLimits = h.cfg.AutoEnroll.SetLimits
		h.cfg.SetAutoEnrollRetry = func(seconds int) {
			h.cfg.AutoEnroll.SetRetryDelay(time.Duration(seconds) * time.Second)
		}
	}
	// Static console assets are served through an explicit allow-list (see
	// staticConsoleHandler) instead of http.FileServer(http.Dir("frontend")).
	// FileServer applied no filtering at all: it served every regular file under
	// the directory and generated an HTML index for any subdirectory lacking
	// index.html. Since the directory is resolved relative to the process working
	// directory, anything that landed in frontend/ — editor backups, a copied
	// config.json, an auth dumps file — became downloadable, and the whole
	// console bundle was readable without authenticating.
	h.mux.Handle("/", h.staticConsole())
	return h
}

// Console asset allow-list.
//
// Only the Vite build output is reachable: the HTML shell, and hashed
// JS/CSS bundles under assets/. Everything else under FrontendDir — including
// any stray file an operator or a backup tool happens to drop there — is 404.
// Hashed asset names are matched by pattern rather than enumerated, so a rebuild
// that changes the content hash does not require a code change.
var (
	consoleAssetNamePattern = regexp.MustCompile(`^index-[A-Za-z0-9_-]{6,}\.(js|css)$`)
	consoleAssetTypes       = map[string]string{
		".js":  "text/javascript; charset=utf-8",
		".css": "text/css; charset=utf-8",
	}
)

// staticConsole serves the console shell and its built assets from an allow-list.
// AutoEnroller 返回组装好的自动加号器（未启用豪猪时为 nil）。
// main 需要在开始服务前调用 ReclaimOrphans 补释放上次遗留的号码。
func (h *Handler) AutoEnroller() *AutoEnroller {
	return h.cfg.AutoEnroll
}

// SetHaozhumaH5 installs the client; the session endpoint updates it in place.
func (h *Handler) SetHaozhumaH5(c *haozhumah5.Client) {
	h.h5Mu.Lock()
	defer h.h5Mu.Unlock()
	h.cfg.HaozhumaH5 = c
	if c != nil {
		h.cfg.SetHaozhumaH5Session = c.Session
	} else {
		h.cfg.SetHaozhumaH5Session = nil
	}
}

// H5Client 返回注入的 H5 客户端（main 组装 UIDWatcher 用；nil = 未配置）。
func (h *Handler) H5Client() *haozhumah5.Client {
	h.h5Mu.RLock()
	defer h.h5Mu.RUnlock()
	return h.cfg.HaozhumaH5
}

// SetUIDWatcher main 组装监控值班员后注入。
func (h *Handler) SetUIDWatcher(w *UIDWatcher) {
	h.cfg.UIDWatcher = w
	if w != nil {
		w.configured = func() bool { return platformReady(h.currentSMSSettings(), "haozhuma") }
		w.prepare = func(ctx context.Context) error {
			return w.en.prepareMonitorClient(ctx, func(ctx context.Context) (*haozhuma.Client, error) {
				return h.buildTaskSMS(ctx, "haozhuma")
			})
		}
	}
}

// UIDWatcher 返回监控值班员（nil = 未组装）。
func (h *Handler) UIDWatcher() *UIDWatcher {
	return h.cfg.UIDWatcher
}

func (h *Handler) staticConsole() http.Handler {
	dir := h.cfg.FrontendDir
	if dir == "" {
		dir = "frontend"
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			// A catch-all GET-only static route must not double as a sink for
			// arbitrary methods destined for unknown paths.
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		name := path.Clean("/" + r.URL.Path)
		switch {
		case name == "/" || name == "/index.html":
			serveConsoleFile(w, r, filepath.Join(dir, "index.html"), "text/html; charset=utf-8")
		case strings.HasPrefix(name, "/assets/"):
			// Reject a trailing slash before taking path.Base: Base("/assets/x.js/")
			// is "x.js", which would let the odd path through the pattern below.
			if strings.HasSuffix(r.URL.Path, "/") {
				http.NotFound(w, r)
				return
			}
			asset := path.Base(name)
			// path.Clean collapsed any "../" already, and the pattern admits no
			// separator, so this cannot escape the assets/ directory.
			if !consoleAssetNamePattern.MatchString(asset) {
				http.NotFound(w, r)
				return
			}
			// The legacy v1 console (app.js/admin.css/styles.css) is deliberately
			// NOT served: its inline API keys and unauthenticated endpoints are the
			// subject of separate findings, and the React console replaces it.
			serveConsoleFile(w, r, filepath.Join(dir, "assets", asset), consoleAssetTypes[path.Ext(asset)])
		default:
			http.NotFound(w, r)
		}
	})
}

// serveConsoleFile writes one allow-listed file, or 404 when it is absent.
func serveConsoleFile(w http.ResponseWriter, r *http.Request, filename, contentType string) {
	info, err := os.Stat(filename)
	if err != nil || info.IsDir() {
		http.NotFound(w, r)
		return
	}
	if contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	// The shell is what selects a hashed bundle, so it must not be cached
	// blindly; hashed assets are immutable by construction.
	if strings.HasSuffix(filename, "index.html") {
		w.Header().Set("Cache-Control", "no-cache")
	} else {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	http.ServeFile(w, r, filename)
}

// securityHeaders 统一给每个响应补上基础安全头。
//
// 这些不是"锦上添花"：控制台是一个能查看账号/改配置的页面，没有
// nosniff 时浏览器可能把 assets 当 HTML 解析，没有 frame-ancestors 时
// 任何站点都能把它套进 iframe 做点击劫持，没有 Referrer-Policy 时
// 控制台 URL 会随着外链把信息带出去。
func securityHeaders(h http.Header) {
	h.Set("X-Content-Type-Options", "nosniff")
	// SAMEORIGIN 而不是 DENY：控制台自身没有需要嵌套的页面，
	// 但同源内嵌在本地部署（反代同名域）下是常见用法。
	h.Set("X-Frame-Options", "SAMEORIGIN")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	// API 响应返回 JSON，不应被任何页面当作脚本执行。
	//
	// style-src 必须带 'unsafe-inline'：Ant Design 用 cssinjs 在运行时注入
	// <style>，一律禁止会让控制台布局整个失效。样式注入的利用价值远低于脚本
	// 注入，这里是有意的取舍；script-src 依然保持 'self'（Vite 产物是外部文件，
	// 不需要内联脚本），那才是真正要守住的一条。
	h.Set("Content-Security-Policy",
		"default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; "+
			"img-src 'self' data:; connect-src 'self'; frame-ancestors 'self'; "+
			"object-src 'none'; base-uri 'none'; form-action 'self'")
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if protocol := workBuddyOutputProtocol(r); protocol != "" {
		var output *workBuddyOutput
		r, output = withWorkBuddyOutput(r, protocol)
		defer output.log(r.Context())
	}
	securityHeaders(w.Header())
	w.Header().Add("Link", `</legal/license>; rel="license", </legal>; rel="describedby"`)
	h.mux.ServeHTTP(w, r)
}

// authOK reports whether the request carries a valid credential.
//
// It is deliberately deny-by-default: if no credential is configured, neither
// validAPIKey nor frontendSession can validate anything, so every request is
// refused. An unconfigured service must never be an open service — the previous
// positive guard (`APIKey != ""`) made "no credential configured" mean "no
// authentication required", which turned every route public.
func (h *Handler) authOK(r *http.Request) bool {
	return h.validAPIKey(r) || h.frontendSession(r)
}

// requestScope 是一次请求的鉴权结果：密钥身份 + 分组作用域。
//
//   - admin（管理员）：config 全局 APIKey 命中或前端会话。可选所有分组
//     的账号；管理端点只对管理员开放（密钥即使是分组密钥也不能进管理面）。
//   - group（分组密钥）：keys.json 里的密钥命中。只能用绑定分组的账号；
//     不能访问 /admin/*。
type requestScope struct {
	kind       string          // "admin" | "group" | "playground"
	group      string          // group 密钥的绑定分组（"" = 不限，但 kind=group 时恒非空）
	keyID      string          // 密钥 id（日志归因用）
	keyName    string          // Safe display name; never the Bearer credential.
	adminKey   bool            // true = 命中 config 全局 APIKey
	accountUID string          // Explicit playground account; never permits fallback to another UID.
	selection  map[string]bool // Playground admission snapshot; may only shrink.
	providers  []string        // nil historical key grants WorkBuddy only
}

type scopeKey struct{}

// scopeFromRequest 取请求的鉴权作用域；withAuth 已保证非 nil。
func scopeFromRequest(r *http.Request) requestScope {
	if s, ok := r.Context().Value(scopeKey{}).(requestScope); ok {
		return s
	}
	// 未走 withAuth 的路径（理论上不存在）按最保守处理：空分组 = 选不到任何账号。
	return requestScope{kind: "group", group: ""}
}

// resolveScope 解析 Bearer 密钥 → 作用域。顺序：
//  1. config 全局 APIKey（管理员）
//  2. keys.json 分组密钥
//
// 不命中返回 false。
func (h *Handler) resolveScope(r *http.Request) (requestScope, bool) {
	authz := r.Header.Get("Authorization")
	if !strings.HasPrefix(authz, "Bearer ") {
		return requestScope{}, false
	}
	token := strings.TrimPrefix(authz, "Bearer ")
	if h.cfg.APIKey != "" && token == h.cfg.APIKey {
		return requestScope{kind: "admin", adminKey: true}, true
	}
	if h.cfg.Groups != nil {
		if k, err := h.cfg.Groups.LookupKey(token); err == nil {
			if k.Group == "" {
				// 不绑分组的密钥按管理员语义（全池可用）。创建入口
				// 不再产生这种密钥，但旧数据/手改文件可能存在。
				return requestScope{kind: "admin", keyID: k.ID, keyName: k.Name, providers: k.Providers}, true
			}
			return requestScope{kind: "group", group: k.Group, keyID: k.ID, keyName: k.Name, providers: k.Providers}, true
		}
	}
	return requestScope{}, false
}

// allowSet 把作用域转成选号过滤集合。管理员/无分组存储返回 nil（不过滤）；
// 分组密钥返回该分组的 uid 集合（可能为空 map = 该分组无账号，选号直接 nil）。
func (h *Handler) allowSet(s requestScope) map[string]bool {
	if s.kind == "playground" {
		return h.playgroundAllow(s)
	}
	if s.kind != "group" || h.cfg.Groups == nil {
		return nil
	}
	return h.cfg.Groups.AccountsInGroup(s.group)
}

func (h *Handler) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Bearer 密钥（管理员或分组密钥）→ 解析作用域注入 context。
		// 前端会话没有 Bearer，走管理语义（控制台本身不受分组限制）。
		scope, ok := h.resolveScope(r)
		if !ok && h.frontendSession(r) {
			scope, ok = requestScope{kind: "admin"}, true
		}
		if !ok {
			writeOpenAIError(w, http.StatusUnauthorized, "invalid_api_key", "missing or invalid API key")
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), scopeKey{}, scope))
		if r.Method == http.MethodPost && (r.URL.Path == "/v1/chat/completions" || r.URL.Path == "/chat/completions" || r.URL.Path == "/v1/responses" || r.URL.Path == "/responses") {
			h.observeClientRequest(next, w, r)
			return
		}
		next(w, r)
	}
}

func (h *Handler) validAPIKey(r *http.Request) bool {
	if h.cfg.APIKey == "" {
		return false
	}
	authz := r.Header.Get("Authorization")
	return strings.HasPrefix(authz, "Bearer ") && strings.TrimPrefix(authz, "Bearer ") == h.cfg.APIKey
}

func (h *Handler) frontendSession(r *http.Request) bool {
	if h.cfg.FrontendPassword == "" && h.cfg.APIKey == "" {
		return false
	}
	c, err := r.Cookie("wb2api_frontend")
	if err != nil {
		return false
	}
	if h.cfg.Authority != nil {
		return h.sharedFrontendSession(r.Context(), c.Value)
	}
	h.sessionsMu.Lock()
	defer h.sessionsMu.Unlock()
	expires, ok := h.sessions[sessionDigest(c.Value)]
	if !ok || time.Now().After(expires) {
		delete(h.sessions, sessionDigest(c.Value))
		return false
	}
	return true
}

func (h *Handler) withFrontend(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Admin endpoints accept only the admin credential (global API key or
		// frontend session cookie). Group keys deliberately cannot reach the
		// management plane. Deny-by-default: see authOK.
		if !h.validAPIKey(r) && !h.frontendSession(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": map[string]string{"code": "frontend_locked", "message": "admin credential required"}})
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), scopeKey{}, requestScope{kind: "admin"})))
	}
}

func (h *Handler) unlock(w http.ResponseWriter, r *http.Request) {
	if h.cfg.Authority != nil {
		h.sharedUnlock(w, r)
		return
	}
	// 用 clientHost 而不是裸的 RemoteAddr：只有配置了可信代理时才采信 XFF，
	// 否则攻击者能靠换头把每次尝试放进新的限流桶，锁定形同虚设。
	clientKey := h.clientHost(r)
	if retryAfter := h.unlockRetryAfter(clientKey); retryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"ok": false, "error": "尝试次数过多，请稍后重试"})
		return
	}
	var req struct {
		Password string `json:"password"`
		// Key 管理员密钥（config api_key）。多密钥体系下控制台解锁的主路径：
		// 分组密钥不能解锁控制台（管理面只认管理员）。
		Key string `json:"key"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		h.recordUnlockFailure(clientKey)
		writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "请求格式不正确"})
		return
	}
	// 双通道：管理员密钥（主）或前端密码（兼容保留——老部署的 config 里
	// 只配了 frontend_password 时仍可登录）。
	ok := req.Key != "" && h.cfg.APIKey != "" && req.Key == h.cfg.APIKey
	if !ok && h.cfg.FrontendPassword != "" && req.Password != "" && req.Password == h.cfg.FrontendPassword {
		ok = true
	}
	if !ok {
		h.recordUnlockFailure(clientKey)
		writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "密钥或密码错误"})
		return
	}
	h.clearUnlockFailures(clientKey)
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		http.Error(w, "session error", 500)
		return
	}
	token := hex.EncodeToString(b)
	h.sessionsMu.Lock()
	h.sessions[sessionDigest(token)] = time.Now().Add(24 * time.Hour)
	h.sessionsMu.Unlock()
	// Secure：仅在请求确实走 HTTPS 时设置。无条件设置会让纯 HTTP 的本地部署
	// 完全无法登录（浏览器直接丢弃 cookie）。TLS 可能终止在反向代理上，所以
	// 当且仅当对端是可信代理时才采信 X-Forwarded-Proto，否则攻击者只要加一个
	// 头就能让我们发出 Secure cookie 从而让控制台登录静默失效。
	secure := r.TLS != nil || (h.isTrustedProxy(remoteHost(r.RemoteAddr)) &&
		strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https"))
	http.SetCookie(w, &http.Cookie{
		Name: "wb2api_frontend", Value: token, Path: "/",
		HttpOnly: true, Secure: secure, SameSite: http.SameSiteStrictMode, MaxAge: 86400,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// clientHost returns the address the request should be attributed to.
//
// r.RemoteAddr is the only value an attacker cannot forge, so it is the default.
// X-Forwarded-For / X-Real-IP are honoured **only** when the immediate peer is a
// configured trusted proxy: otherwise a client could pick its own rate-limit
// bucket per request by rotating a header, which defeats the unlock lockout
// entirely. Trusting XFF unconditionally (the common mistake) is strictly worse
// than ignoring it.
func (h *Handler) clientHost(r *http.Request) string {
	peer := remoteHost(r.RemoteAddr)
	if !h.isTrustedProxy(peer) {
		return peer
	}
	// Walk XFF right-to-left and return the first untrusted hop: the rightmost
	// entry is the one appended by our own trusted proxy, so it cannot be spoofed.
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		parts := strings.Split(xff, ",")
		for i := len(parts) - 1; i >= 0; i-- {
			candidate := remoteHost(strings.TrimSpace(parts[i]))
			if candidate == "" {
				continue
			}
			if !h.isTrustedProxy(candidate) {
				return candidate
			}
		}
	}
	if realIP := remoteHost(strings.TrimSpace(r.Header.Get("X-Real-IP"))); realIP != "" {
		return realIP
	}
	return peer
}

// isTrustedProxy reports whether host is one of the configured trusted proxies.
// An empty TrustedProxies list means "trust nobody" (the safe default).
func (h *Handler) isTrustedProxy(host string) bool {
	if host == "" {
		return false
	}
	for _, entry := range h.cfg.TrustedProxies {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if entry == host {
			return true
		}
		// Allow a CIDR entry so an operator can trust a whole subnet.
		if _, network, err := net.ParseCIDR(entry); err == nil {
			if ip := net.ParseIP(host); ip != nil && network.Contains(ip) {
				return true
			}
		}
	}
	return false
}

// remoteHost strips the port from a host:port pair, tolerating a bare host and
// bracketed IPv6 literals.
func remoteHost(addr string) string {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return host
	}
	return strings.Trim(addr, "[]")
}

func (h *Handler) unlockRetryAfter(key string) int {
	if h.cfg.FrontendPassword == "" {
		return 0
	}
	now := time.Now()
	h.unlockRateMu.Lock()
	defer h.unlockRateMu.Unlock()
	h.cleanupUnlockAttemptsLocked(now)
	// 全局窗口：per-IP 锁定可以被换 IP / 换 XFF 绕过，这里再加一道总量限制，
	// 让分布式暴力破解也只能以很低的速率推进。
	if now.Before(h.unlockGlobalBlockedUntil) {
		seconds := int(time.Until(h.unlockGlobalBlockedUntil).Seconds())
		if seconds < 1 {
			seconds = 1
		}
		return seconds
	}
	attempt := h.unlockAttempts[key]
	if now.Before(attempt.blockedUntil) {
		seconds := int(time.Until(attempt.blockedUntil).Seconds())
		if seconds < 1 {
			seconds = 1
		}
		return seconds
	}
	return 0
}

func (h *Handler) recordUnlockFailure(key string) {
	if h.cfg.FrontendPassword == "" {
		return
	}
	now := time.Now()
	h.unlockRateMu.Lock()
	defer h.unlockRateMu.Unlock()
	h.cleanupUnlockAttemptsLocked(now)
	attempt := h.unlockAttempts[key]
	if attempt.windowStart.IsZero() || now.Sub(attempt.windowStart) >= unlockFailureWindow {
		attempt = unlockAttempt{windowStart: now}
	}
	attempt.failures++
	if attempt.failures >= unlockFailureLimit {
		attempt.blockedUntil = now.Add(unlockBlockDuration)
	}
	h.unlockAttempts[key] = attempt
	h.recordGlobalUnlockFailureLocked(now)
}

// recordGlobalUnlockFailureLocked 累计跨 IP 的失败数并触发全局封锁。
func (h *Handler) recordGlobalUnlockFailureLocked(now time.Time) {
	if h.unlockGlobalWindowStart.IsZero() || now.Sub(h.unlockGlobalWindowStart) >= unlockGlobalWindow {
		h.unlockGlobalWindowStart = now
		h.unlockGlobalFailures = 0
	}
	h.unlockGlobalFailures++
	if h.unlockGlobalFailures >= unlockGlobalFailureLimit {
		h.unlockGlobalBlockedUntil = now.Add(unlockGlobalBlockDuration)
		h.unlockGlobalFailures = 0
		h.unlockGlobalWindowStart = now
	}
}

func (h *Handler) clearUnlockFailures(key string) {
	h.unlockRateMu.Lock()
	delete(h.unlockAttempts, key)
	h.unlockRateMu.Unlock()
}

func (h *Handler) cleanupUnlockAttemptsLocked(now time.Time) {
	for key, attempt := range h.unlockAttempts {
		if now.Sub(attempt.windowStart) >= unlockFailureWindow && !now.Before(attempt.blockedUntil) {
			delete(h.unlockAttempts, key)
		}
	}
}

// haozhumaBase 豪猪 API 基址。变量而非常量：测试里指到 fakeHZM。
var haozhumaBase = "https://api.haozhuma.com/sms/"

// buildHaozhumaClient 按给定凭据构建豪猪客户端并**真调一次**验证可用性：
//   - 有账密：login 换 token（失败但配了 token 时退回 token 模式，
//     与 main 启动链同语义）；
//   - 只有 token：New + Summary 验活。
//
// 取号参数（author/uid/isp）原样带上，保证替换后行为不漂移。
// 返回的客户端已通过至少一次完整调用，可安全交给 ReplaceClient。
//
// login 不走 haozhuma.Login（它把真实 Base 写死在构造里）：用
// NewWithCredentials + Relogin 组合，客户端的 Base 可被测试替换。
func (h *Handler) buildHaozhumaClient(user, pass, token, author, uid, isp string) (*haozhuma.Client, error) {
	setup := func(c *haozhuma.Client) *haozhuma.Client {
		c.Author = strings.TrimSpace(author)
		c.SetUID(strings.TrimSpace(uid))
		c.ISP = strings.TrimSpace(isp)
		return c
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	// 验证读取当前文件配置，避免热切换后仍使用启动时的 provider。
	smsSettings := h.currentSMSSettings()
	if smsSettings.Provider == "ecode" {
		smsSettings.Credentials = nil // 临时验证使用草稿，不复用保存的凭据。
		smsSettings.Token, smsSettings.User, smsSettings.Pass = token, "", ""
		return haozhuma.Build(ctx, smsSettings, haozhumaBase, nil, true)
	}
	if user != "" && pass != "" {
		c := haozhuma.NewWithCredentials(token, user, pass)
		c.Base = haozhumaBase
		if err := c.Relogin(); err != nil {
			if token != "" {
				// login 失败但手里有 token：先让任务能跑（token 可能还有效），
				// 与 main 的 newHaozhumaClient 同语义。
				c2 := setup(haozhuma.NewWithCredentials(token, user, pass))
				c2.Base = haozhumaBase
				if _, serr := c2.Summary(ctx); serr != nil {
					return nil, fmt.Errorf("登录失败（%v），且 token 验证也失败（%v）", err, serr)
				}
				return setup(c2), nil
			}
			return nil, err
		}
		return setup(c), nil
	}
	if token != "" {
		c := setup(haozhuma.New(token))
		c.Base = haozhumaBase
		if _, serr := c.Summary(ctx); serr != nil {
			return nil, fmt.Errorf("token 无效：%v", serr)
		}
		return c, nil
	}
	return nil, errors.New("账号与 token 至少要填一个")
}

// haozhumaVerify 验证豪猪凭据（WebUI「验证连接」按钮）。不保存、不碰
// 运行态：构建临时客户端真调一次，把结果原样带回。错误信息走豪猪 client
// 的脱敏链（redactNetErr），不会把 token 带进日志/响应。
func (h *Handler) haozhumaVerify(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Mode  string `json:"mode"`
		User  string `json:"user"`
		Pass  string `json:"pass"`
		Token string `json:"token"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确"})
		return
	}
	user := strings.TrimSpace(req.User)
	token := strings.TrimSpace(req.Token)
	if user == "" && token == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "账号与 token 至少填一个"})
		return
	}
	// 草稿验证不带 author/uid/isp：它们不影响凭据有效性，别让一个填错的
	// 对接码把"验证连接"也搞失败。
	c, err := h.buildHaozhumaClient(user, req.Pass, token, "", "", "")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	s, err := c.Summary(ctx)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "凭据可用但查询余额失败：" + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "balance": s.Balance, "occupied": s.Occupied})
}

// haozhumaSummary 账户卡片数据源：余额/占用/本地账本/当前取号配置。
// 前端手动刷新或慢轮询用（免费接口，但没必要高频打）。
func (h *Handler) haozhumaSummary(w http.ResponseWriter, r *http.Request) {
	if h.cfg.AutoEnroll == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "自动加号不可用：短信直登模块未启用"})
		return
	}
	if !h.cfg.AutoEnroll.SMSConfigured() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "请先在接码平台配置中选择豪猪或 E码云，验证并保存凭据"})
		return
	}
	s, err := h.cfg.AutoEnroll.Summary(r.Context())
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, s)
}

// haozhumaH5Session validates a Web token, then commits storage before activation.
// Clearing is persisted without contacting the provider.
func (h *Handler) haozhumaH5Session(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Session string  `json:"session"`
		Token   *string `json:"token"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req) != nil {
		writeJSON(w, 400, map[string]string{"error": "请求格式不正确"})
		return
	}
	token := strings.TrimSpace(req.Session)
	if req.Token != nil {
		token = strings.TrimSpace(*req.Token)
	}
	if len(token) > 4096 || strings.ContainsAny(token, "\r\n") {
		writeJSON(w, 400, map[string]string{"error": "令牌格式不正确"})
		return
	}
	h.h5UpdateMu.Lock()
	defer h.h5UpdateMu.Unlock()
	c := h.H5Client()
	if token == "" {
		if c != nil {
			if err := c.SaveSession(""); err != nil {
				writeJSON(w, 500, map[string]string{"error": err.Error()})
				return
			}
		}
		writeJSON(w, 200, map[string]any{"ok": true, "cleared": true})
		return
	}
	probe := haozhumah5.New(token)
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if err := probe.Ping(ctx); err != nil {
		writeJSON(w, 400, map[string]string{"error": "Web 登录令牌验证失败：" + err.Error()})
		return
	}
	if c == nil {
		h.SetHaozhumaH5(probe)
	} else {
		if err := c.SaveSession(token); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
	}
	info := h.H5Client().Info()
	writeJSON(w, 200, map[string]any{"ok": true, "storage": info.Storage, "persisted": info.Persisted})
}

// haozhumaProjects 项目搜索（代理 H5 type=30）。q 为搜索关键词。
func (h *Handler) haozhumaProjects(w http.ResponseWriter, r *http.Request) {
	c := h.H5Client()
	if c == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "项目搜索未启用（需在增强设置里粘贴 Web 登录令牌）"})
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少搜索关键词 q"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	projects, err := c.Projects(ctx, q)
	if err != nil {
		writeH5Error(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"projects": projects})
}

// haozhumaUIDs 对接码列表（代理 H5 type=8）。sid 支持 16 位 hex 会话
// 标识与数字项目 ID 两种（上游两者都收）。
func (h *Handler) haozhumaUIDs(w http.ResponseWriter, r *http.Request) {
	c := h.H5Client()
	if c == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "对接码列表未启用（需在增强设置里粘贴 Web 登录令牌）"})
		return
	}
	sid := strings.TrimSpace(r.URL.Query().Get("sid"))
	if sid == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少项目标识 sid"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	uids, err := c.UIDs(ctx, sid)
	if err != nil {
		writeH5Error(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"uids": uids})
}

// haozhumaAddUID 把对接码加入豪猪账户（代理 H5 type=4）。POST 防止
// 被当链接点/预取——这是写操作。
//
// 背景：官方 getPhone?uid= 只认**已加入账户**的对接码；市场列表里
// 看到的码必须先加入才能取号（否则报「没有这个[xxx]专属码」）。
// 前端选码后调用本端点完成"加入"，再保存配置。
func (h *Handler) haozhumaAddUID(w http.ResponseWriter, r *http.Request) {
	c := h.H5Client()
	if c == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "对接码增强未启用（需粘贴 PHPSESSID）"})
		return
	}
	var req struct {
		UID string `json:"uid"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体必须是 JSON"})
		return
	}
	uid := strings.TrimSpace(req.UID)
	if uid == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少对接码 uid"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if err := c.AddUID(ctx, uid); err != nil {
		writeH5Error(w, err)
		return
	}
	// AddUID 内部已作废"我的对接码"缓存，前端下次拉取即见新状态。
	writeJSON(w, http.StatusOK, map[string]any{"added": uid})
}

// haozhumaMyUIDs 我账户已加入的对接码（代理 H5 type=3）。前端用它
// 标注市场列表里哪些码"已加入可直接取号"。
func (h *Handler) haozhumaMyUIDs(w http.ResponseWriter, r *http.Request) {
	c := h.H5Client()
	if c == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "对接码增强未启用（需粘贴 PHPSESSID）"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	uids, err := c.MyUIDs(ctx, strings.TrimSpace(r.URL.Query().Get("q")))
	if err != nil {
		writeH5Error(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"uids": uids})
}

// writeH5Error H5 调用错误的统一出口：会话失效 410（前端据此弹"重新粘贴"
// 并退化手填），网络/上游错误 502，参数问题 400。
func writeH5Error(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, haozhumah5.ErrNoSession):
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
	case errors.Is(err, haozhumah5.ErrSessionExpired):
		writeJSON(w, http.StatusGone, map[string]string{"error": err.Error()})
	default:
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
	}
}

// ---- 对接码监控（UID Watcher）----

// haozhumaWatchGet GET /admin/account/sms/haozhuma/watch：配置 + 状态 +
// 最近日志。watcher 未组装（豪猪 H5 或自动加号缺失）时回 503 + 原因，
// 前端显示"监控不可用"而不是空白。
func (h *Handler) haozhumaWatchGet(w http.ResponseWriter, r *http.Request) {
	if h.cfg.UIDWatcher == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error":     "监控不可用：需配置豪猪接码账号并粘贴 H5 会话",
			"available": false,
		})
		return
	}
	writeJSON(w, http.StatusOK, h.cfg.UIDWatcher.Status())
}

// haozhumaWatchPut PUT /admin/account/sms/haozhuma/watch：整体更新监控
// 配置。校验（WatchConfig.Validate）→ 落盘 config.json（autoenroll.watch
// 节整体替换）→ 热生效（Reconfigure 重建 ticker）。
func (h *Handler) haozhumaWatchPut(w http.ResponseWriter, r *http.Request) {
	if h.cfg.UIDWatcher == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error":     "监控不可用：需配置豪猪接码账号并粘贴 H5 会话",
			"available": false,
		})
		return
	}
	var req WatchConfig
	if err := json.NewDecoder(io.LimitReader(r.Body, 16384)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确"})
		return
	}
	clean, err := req.Validate()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	// 分组存在性（与手动启动同一规则：启动时校验比成功后失败好）。
	if h.cfg.Groups != nil && len(clean.Groups) > 0 {
		known := map[string]bool{}
		for _, g := range h.cfg.Groups.List() {
			known[g] = true
		}
		for _, g := range clean.Groups {
			if !known[g] || !groups.RegionCompatible(h.cfg.Groups.RegionOf(g), groups.RegionCN) {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "分组 " + g + " 不存在或不兼容中国区账号"})
				return
			}
		}
	}
	// 落盘：config.json 的 autoenroll.watch 整体替换（configMu 互斥，
	// 与 saveAdminConfig 同一原子写链）。
	if err := h.persistAndApplyWatchConfig(clean); err != nil {
		if settings.IsUncertain(err) {
			writeConfigPersistenceError(w, err)
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "保存失败：" + err.Error()})
		return
	}
	// Status invokes the configured callback installed by SetUIDWatcher, which
	// reads currentSMSSettings. Never call it while configMu is held.
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "watch": h.cfg.UIDWatcher.Status()})
}

// haozhumaWatchBudget POST /admin/account/sms/haozhuma/watch/budget：
// {add: 10} 充值 或 {set: 5} 重置。充值会清除"额度耗尽"暂停。
func (h *Handler) haozhumaWatchBudget(w http.ResponseWriter, r *http.Request) {
	if h.cfg.UIDWatcher == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error":     "监控不可用：需配置豪猪接码账号并粘贴 H5 会话",
			"available": false,
		})
		return
	}
	var req struct {
		Add *float64 `json:"add"`
		Set *float64 `json:"set"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 512)).Decode(&req); err != nil || (req.Add == nil && req.Set == nil) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求需带 add（充值金额）或 set（重置额度）"})
		return
	}
	rem, err := h.cfg.UIDWatcher.AddBudget(derefFloat(req.Add), req.Set)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "budget_remaining": rem})
}

func derefFloat(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}

func (h *Handler) runCheckin(w http.ResponseWriter, r *http.Request) {
	if h.cfg.CheckinNow == nil {
		writeJSON(w, 503, map[string]string{"error": "签到服务不可用"})
		return
	}
	lifecycle.Go(h.cfg.CheckinNow)
	writeJSON(w, 202, map[string]any{"ok": true, "message": "签到任务已启动"})
}

func (h *Handler) refreshCredits(w http.ResponseWriter, r *http.Request) {
	if h.cfg.Collection != nil {
		j, err := h.cfg.Collection.Submit(collection.Request{Resources: []string{"balance"}, Source: "manual"})
		if err != nil {
			writeJSON(w, 503, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 202, map[string]any{"ok": true, "job_id": j.ID, "job": j, "message": "积分采集已排队，可在采集中心查看进度"})
		return
	}
	if h.cfg.CreditRefreshNow == nil {
		writeJSON(w, 503, map[string]string{"error": "积分刷新服务不可用"})
		return
	}
	lifecycle.Go(h.cfg.CreditRefreshNow)
	writeJSON(w, 202, map[string]any{"ok": true, "message": "上游积分刷新已启动"})
}

func normalizeLoginRegion(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "cn", "china":
		return "cn", nil
	case "global", "overseas", "international", "intl":
		return "global", nil
	default:
		return "", fmt.Errorf("登录区域只能选择 cn 或 global")
	}
}

func (h *Handler) loginRegion(r *http.Request) (string, error) {
	if raw := strings.TrimSpace(r.URL.Query().Get("region")); raw != "" {
		return normalizeLoginRegion(raw)
	}
	h.configMu.Lock()
	configured := strings.ToLower(strings.TrimSpace(h.cfg.Region))
	h.configMu.Unlock()
	if configured == "global" {
		return "global", nil
	}
	// all means the pool is mixed, but an OAuth request still needs one
	// concrete upstream host. Keep the historical CN default for API callers
	// that do not send the new query parameter.
	return "cn", nil
}

func (h *Handler) loginCommand(ctx context.Context, arg, region string) ([]byte, error) {
	bin := h.cfg.LoginBin
	if bin == "" {
		bin = "./login"
	}
	cmd := exec.CommandContext(ctx, bin, arg)
	cmd.Dir = filepath.Dir(h.cfg.ConfigPath)
	cmd.Env = setCommandEnv(os.Environ(), "WB2A_LOGIN_REGION", region)
	if up := h.cfg.Upstream; up != nil {
		for key, value := range map[string]string{
			"WB2A_ENDPOINT_PROFILE": up.EndpointProfile, "WB2A_CHAT_BASE_CN": up.ChatBaseCN, "WB2A_CHAT_BASE_GLOBAL": up.ChatBaseGlobal, "WB2A_WEB_BASE_CN": up.WebBaseCN, "WB2A_LOGIN_ORIGIN_CN": up.LoginOriginCN,
			// 版本号必须一起传：只改配置里的 client_version 时，扫码程序的 UA
			// 不能还停在默认值（否则两处报的版本会不一致）。
			"WB2A_CLIENT_VERSION_CN": up.ClientVersionCN, "WB2A_CLIENT_VERSION_GLOBAL": up.ClientVersionGlobal, "WB2A_CLI_VERSION": up.CLIVersion,
		} {
			cmd.Env = setCommandEnv(cmd.Env, key, value)
		}
	}
	return cmd.Output()
}

func setCommandEnv(env []string, key, value string) []string {
	prefix := key + "="
	updated := false
	for i, item := range env {
		if strings.HasPrefix(item, prefix) {
			env[i] = prefix + value
			updated = true
		}
	}
	if !updated {
		env = append(env, prefix+value)
	}
	return env
}

func loginCommandFailure(err error) (int, string) {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		var failure auth.LoginFailure
		if len(exitErr.Stderr) <= 4096 && json.Unmarshal(exitErr.Stderr, &failure) == nil && failure.Valid() {
			if failure.Pending() {
				return http.StatusConflict, failure.Error()
			}
			return http.StatusBadGateway, failure.Error()
		}
	}
	return http.StatusBadGateway, "登录请求失败，请重新生成授权链接或稍后重试"
}

func (h *Handler) accountURL(w http.ResponseWriter, r *http.Request) {
	if h.dispatchCodeArtsLogin(w, r, false) {
		return
	}
	region, err := h.loginRegion(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	out, err := h.loginCommand(r.Context(), "url", region)
	if err != nil {
		status, message := loginCommandFailure(err)
		writeJSON(w, status, map[string]string{"error": message})
		return
	}
	loginURL := strings.TrimSpace(string(out))
	if loginURL == "" {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "登录初始化未返回授权链接"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"url": loginURL, "region": region})
}

func (h *Handler) accountPoll(w http.ResponseWriter, r *http.Request) {
	if h.dispatchCodeArtsLogin(w, r, true) {
		return
	}
	region, err := h.loginRegion(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	out, err := h.loginCommand(r.Context(), "poll", region)
	if err != nil {
		status, message := loginCommandFailure(err)
		writeJSON(w, status, map[string]string{"error": message})
		return
	}
	var result struct {
		AccessToken        string `json:"access_token"`
		RefreshToken       string `json:"refresh_token"`
		ExpiresIn          int64  `json:"expires_in"`
		Domain             string `json:"domain"`
		Region             string `json:"region"`
		UID                string `json:"uid"`
		EnterpriseID       string `json:"enterprise_id"`
		Nickname           string `json:"nickname"`
		AccountType        string `json:"account_type"`
		OneIDAccountID     string `json:"oneid_account_id"`
		IDP                string `json:"idp"`
		DepartmentFullName string `json:"department_full_name"`
		TokenType          string `json:"token_type"`
	}
	if json.Unmarshal(out, &result) != nil || result.AccessToken == "" || result.UID == "" {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "登录凭据响应无效，请重新授权"})
		return
	}
	if result.Region != "" {
		returnedRegion, regionErr := normalizeLoginRegion(result.Region)
		if regionErr != nil || returnedRegion != region {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "授权区域与请求区域不一致，请重新生成登录链接"})
			return
		}
	}
	if region == "global" && strings.TrimSpace(result.Domain) == "" {
		// Some international OAuth responses omit domain. Persisting the global
		// host is necessary because account.Region() drives every later request.
		result.Domain = "www.workbuddy.ai"
	}
	response, status, err := h.persistAccount(accountCredential{
		Authority:    auth.Authority{AccountType: result.AccountType, OneIDAccountID: result.OneIDAccountID, IDP: result.IDP, DepartmentFullName: result.DepartmentFullName, TokenType: result.TokenType},
		UID:          result.UID,
		Nickname:     result.Nickname,
		EnterpriseID: result.EnterpriseID,
		Domain:       result.Domain,
		AccessToken:  result.AccessToken,
		RefreshToken: result.RefreshToken,
		ExpiresIn:    result.ExpiresIn,
	}, region)
	if err != nil {
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, status, response)
}

// accountCredential 是新增账号的落盘输入，OAuth 与短信直登共用。
type accountCredential struct {
	auth.Authority
	UID          string
	Nickname     string
	EnterpriseID string
	Domain       string
	AccessToken  string
	RefreshToken string
	ExpiresIn    int64
}

// persistAccount 把一份新凭证写入 auths/、热加载进账号池，并按需把配置提升为
// 混合区域。返回控制台响应体与 HTTP 状态码；err 非 nil 时 status 为其对应码。
//
// region 是本次登录所属区域，仅用于决定是否要把 config.region 提升为 all。
func (h *Handler) persistAccount(cred accountCredential, region string) (map[string]any, int, error) {
	h.accountAdminMu.Lock()
	defer h.accountAdminMu.Unlock()
	if filepath.Base(cred.UID) != cred.UID || strings.ContainsAny(cred.UID, `/\`) {
		return nil, http.StatusBadRequest, errors.New("授权返回的 UID 无效")
	}
	if err := os.MkdirAll(h.cfg.AuthDir, 0700); err != nil {
		return nil, 500, err
	}
	expiresAt := int64(0)
	if cred.ExpiresIn > 0 {
		expiresAt = time.Now().Unix() + cred.ExpiresIn
	}
	if h.cfg.Pool != nil {
		if st, ok := h.cfg.Pool.Status(cred.UID); ok && st.Deleting {
			return nil, 409, errors.New("账号正在删除，请先完成清理")
		}
	}
	path := filepath.Join(h.cfg.AuthDir, "workbuddy-"+cred.UID+".json")
	metadata, err := h.deviceForLogin(cred.UID, path)
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	doc := map[string]any{
		"auth": map[string]any{
			"accessToken": cred.AccessToken, "refreshToken": cred.RefreshToken,
			"expiresAt": expiresAt, "domain": cred.Domain,
		},
		"account": map[string]any{
			"uid": cred.UID, "enterpriseId": cred.EnterpriseID, "nickname": cred.Nickname,
		},
	}
	metadata.AddDeviceMetadata(doc)
	(auth.Credentials{Authority: cred.Authority}).AddAuthorityMetadata(doc["auth"].(map[string]any), doc["account"].(map[string]any))
	raw, _ := json.MarshalIndent(doc, "", "  ")
	if _, err := auth.Parse(raw); err != nil {
		return nil, http.StatusBadGateway, errors.New("授权返回的凭证字段无效")
	}
	credentialCtx, credentialCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer credentialCancel()
	if err := auth.WithCredentialWrite(credentialCtx, path, func() error {
		return writeFileAtomic(path, append(raw, '\n'), 0600)
	}); err != nil {
		return nil, 500, err
	}

	loadedMixed := false
	responseExisted := false
	existedDisabled := false
	if h.cfg.Pool != nil {
		// 重新登录已有账号时 upsert 只换凭证、保留 disabled/cooling 状态。
		// 若该账号此前被禁用，重登后依然不接流量，必须明确告知，否则用户
		// 以为登录成功却始终用不上。
		existed := h.cfg.Pool.AuthByUID(cred.UID) != nil
		if existed {
			responseExisted = true
			if st, ok := h.cfg.Pool.Status(cred.UID); ok && st.Disabled {
				existedDisabled = true
			}
		}
		if loaded, loadErr := auth.LoadDir(h.cfg.AuthDir, auth.RegionAll); loadErr == nil {
			regions := make(map[string]struct{}, 2)
			for _, loadedAuth := range loaded {
				regions[loadedAuth.Region()] = struct{}{}
			}
			loadedMixed = len(regions) > 1
			h.cfg.Pool.SyncToDir(loaded)
		} else {
			log.Printf("account add: reload auths failed: %v", loadErr)
		}
		h.cfg.Pool.Add(&auth.Auth{
			Authority:   cred.Authority,
			AccessToken: cred.AccessToken, RefreshToken: cred.RefreshToken, ExpiresAt: expiresAt,
			Domain: cred.Domain, UID: cred.UID, EnterpriseID: cred.EnterpriseID,
			Nickname: cred.Nickname, FilePath: path, DeviceID: metadata.DeviceID, DeviceProfile: metadata.DeviceProfile,
		})
	}
	// A newly added account may expose a different regional model catalogue.
	// Force the next /models request to fetch with the expanded pool.
	invalidateDynamicModelsCache()
	if h.cfg.Collection != nil {
		h.cfg.Collection.Forget(cred.UID)
		_, _ = h.cfg.Collection.Submit(collection.Request{UIDs: []string{cred.UID}, Resources: []string{"balance", "credential", "models", "tasks"}, Source: "action"})
	}

	response := map[string]any{"ok": true, "uid": cred.UID, "nickname": cred.Nickname, "region": region}
	if responseExisted {
		// 让控制台区分"新增账号"与"刷新已有账号凭证"。
		response["existed"] = true
		if existedDisabled {
			// upsert 有意保留 disabled，重登不会自动启用；必须提示，
			// 否则用户会以为登录成功却始终用不上这个账号。
			response["disabled"] = true
			response["notice"] = "该账号已在号池中，凭证已更新；但它当前处于禁用状态，需要在账号列表中手动启用后才会接流量。"
		} else {
			response["notice"] = "该账号已在号池中，凭证已更新（积分与冷却状态保持不变）。"
		}
	}
	var configErr error
	if loadedMixed {
		configErr = h.promoteMixedRegion()
	} else {
		configErr = h.promoteMixedRegionIfNeeded(region)
	}
	if configErr != nil {
		// The account is already usable in the current process. Return a warning
		// so an unwritable config mount does not hide the restart persistence fix.
		response["warning"] = "账号已添加，但混合区域配置未能保存：" + configErr.Error()
	}
	// 新账号登记分组归属：未登记账号读取时兜底 default，但区域化后
	// default（all）装任何区域都兼容；显式登记让计数/选号过滤可见。
	// 已登记的账号不动，包括管理员显式清空的仅管理密钥账号。
	if h.cfg.Groups != nil && h.cfg.Pool != nil {
		if account := h.cfg.Pool.AuthByUID(cred.UID); account != nil {
			if err := h.cfg.Groups.EnsureDefaultAccount(cred.UID, account.Region()); err != nil {
				log.Printf("account add: register default group failed: %v", err)
			}
		}
	}
	return response, http.StatusOK, nil
}

// findAccountByMobile 在账号池里按手机号找已存在的中国区账号。
// 中国区账号的 nickname 就是运营商号码本身（无区号），所以两边都取国内号码再比。
// 找到时返回账号状态与 true；池为空或未匹配返回零值与 false。
func (h *Handler) findAccountByMobile(mobile string) (pool.Status, bool) {
	if h.cfg.Pool == nil {
		return pool.Status{}, false
	}
	want := smslogin.NationalNumber(mobile)
	if want == "" {
		return pool.Status{}, false
	}
	for _, st := range h.cfg.Pool.List() {
		if st.Region != "" && st.Region != "cn" {
			continue
		}
		if smslogin.NationalNumber(st.Nickname) == want {
			return st, true
		}
	}
	return pool.Status{}, false
}

// accountSMSSend 短信直登第一步：向指定手机号下发 OneID 短信验证码。
// 返回 session_id，验码时凭它取回本次登录的中间状态。
func (h *Handler) accountSMSSend(w http.ResponseWriter, r *http.Request) {
	if h.cfg.SMSLogin == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "短信登录未启用"})
		return
	}
	var req struct {
		Mobile string `json:"mobile"`
		Region string `json:"region"`
		// Force 表示用户已确认"该号码已在号池中，仍要重新登录"。
		Force bool `json:"force"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确"})
		return
	}
	region, err := normalizeLoginRegion(req.Region)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	// 手机号已在号池中时先提示、不发短信：发一条短信是有成本的，而"已经有这个
	// 账号"通常意味着用户没必要重登。确认后带 force 再来，才真正走发码。
	// 注意必须在 Send 之前判断——发完码再提示等于白白消耗一条短信。
	if !req.Force {
		if st, ok := h.findAccountByMobile(req.Mobile); ok {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":    "该手机号已在号池中",
				"existing": true,
				"uid":      st.UID,
				"nickname": st.Nickname,
				"region":   st.Region,
				"disabled": st.Disabled,
			})
			return
		}
	}
	// 手机号与验证码属于敏感输入，失败原因要回给用户，但绝不写进日志。
	res, err := h.cfg.SMSLogin.Send(r.Context(), req.Mobile, region)
	if err != nil {
		writeJSON(w, smsLoginStatus(err), smsLoginErrorBody(err))
		return
	}
	writeJSON(w, http.StatusOK, smsSendBody(res))
}

// smsSendBody 统一发码回执。被要求人机校验时也要回 200：会话已经建立、
// 用户只需要接着在界面上过码，这不是错误。
func smsSendBody(res smslogin.SendResult) map[string]any {
	body := map[string]any{
		"ok": true, "session_id": res.SessionID, "mobile": res.Mobile,
		"status": res.Status, "expires_in": res.ExpiresIn, "region": res.Region,
	}
	if res.Captcha != nil {
		body["captcha"] = res.Captcha
	}
	return body
}

// accountSMSSubmitCaptcha 接收用户在界面上完成的人机校验结果，继续发码。
//
// 上游只认 captchaVerification 这个对象，不区分票据来自打码平台还是真人操作，
// 所以这里与自动过码共用同一条回灌路径。
func (h *Handler) accountSMSSubmitCaptcha(w http.ResponseWriter, r *http.Request) {
	if h.cfg.SMSLogin == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "短信登录未启用"})
		return
	}
	var req struct {
		SessionID string `json:"session_id"`
		Ticket    string `json:"ticket"`
		RandStr   string `json:"rand_str"`
		CloudType string `json:"cloud_type"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64*1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确"})
		return
	}
	res, err := h.cfg.SMSLogin.SubmitCaptcha(r.Context(), req.SessionID, req.Ticket, req.RandStr, req.CloudType)
	if err != nil {
		writeJSON(w, smsLoginStatus(err), smsLoginErrorBody(err))
		return
	}
	writeJSON(w, http.StatusOK, smsSendBody(res))
}

// accountSMSVerify 短信直登第二步：校验验证码，走完全部上游步骤并把账号落盘。
func (h *Handler) accountSMSVerify(w http.ResponseWriter, r *http.Request) {
	if h.cfg.SMSLogin == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "短信登录未启用"})
		return
	}
	var req struct {
		SessionID string `json:"session_id"`
		Code      string `json:"code"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确"})
		return
	}
	creds, err := h.cfg.SMSLogin.Verify(r.Context(), req.SessionID, req.Code)
	if err != nil {
		writeJSON(w, smsLoginStatus(err), smsLoginErrorBody(err))
		return
	}
	response, status, err := h.persistAccount(accountCredential{
		Authority:    creds.Authority,
		UID:          creds.UID,
		Nickname:     creds.Nickname,
		EnterpriseID: creds.EnterpriseID,
		Domain:       creds.Domain,
		AccessToken:  creds.AccessToken,
		RefreshToken: creds.RefreshToken,
		ExpiresIn:    creds.ExpiresIn,
	}, creds.Region)
	if err != nil {
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, status, response)
}

// accountSMSAutoEnroll 豪猪自动加号：后台循环"取号→发码→收码→验码落盘"。
// POST {"count": N, "workers": M} 启动；同一时刻只允许一个任务在跑。
// workers 并发数 1-8，默认 3（每个号一个独立代理出口，共享同一个号池）。
// accountSMSAutoEnrollStop 停止正在跑的自动加号任务。
//
// 没有这个端点时只能重启容器才能停下一个跑偏的任务（例如对接商全是空号，
// 循环一直在取号失败）。已在途的号会由各自的超时收尾，不会落半截账号。
func (h *Handler) accountSMSAutoEnrollStop(w http.ResponseWriter, r *http.Request) {
	if h.cfg.AutoEnroll == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "自动加号未启用"})
		return
	}
	var req struct {
		Reason       string `json:"reason"`
		PauseMonitor bool   `json:"pause_monitor"`
	}
	// body 可选：没有 body 也能停。
	_ = json.NewDecoder(io.LimitReader(r.Body, 1024)).Decode(&req)

	if req.PauseMonitor {
		if err := h.setMonitorEnabled(false); err != nil {
			writeJSON(w, 500, map[string]string{"error": "暂停监控失败：" + err.Error()})
			return
		}
	}
	if !h.cfg.AutoEnroll.Stop(req.Reason) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "note": "当前没有正在运行的任务"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "note": "已请求停止，正在收尾"})
}

// proxyStatus 导出登录代理池状态，供「代理池」页展示。
//
// 只报告配置与冷却情况，**绝不返回代理密码**：这些凭据对控制台没有
// 使用价值，但会留在浏览器历史/日志里。
func (h *Handler) proxyStatus(w http.ResponseWriter, r *http.Request) {
	if h.cfg.SMSLogin == nil {
		writeJSON(w, http.StatusOK, map[string]any{"enabled": false, "reason": "短信直登未启用"})
		return
	}
	st := h.cfg.SMSLogin.ProxyStatus()
	if st == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"enabled": false,
			"reason":  "未配置登录代理（直连模式）",
		})
		return
	}
	st["enabled"] = true
	writeJSON(w, http.StatusOK, st)
}

// accountSMSAutoEnroll 启动自动加号任务。
func (h *Handler) accountSMSAutoEnroll(w http.ResponseWriter, r *http.Request) {
	if h.cfg.SMSLogin == nil || h.cfg.AutoEnroll == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "自动加号不可用：短信直登模块未启用"})
		return
	}
	var req struct {
		Count   int `json:"count"`
		Workers int `json:"workers"`
		// PollCount 每个号等验证码的轮询次数（不填用后端默认 18 次 = 90s）。
		PollCount int `json:"poll_count"`
		// MaxAttempts 总尝试次数上限（不填按目标数推导：count*12，下限 20）。
		MaxAttempts int `json:"max_attempts"`
		// Groups 新账号登记的分组（多选；不填/空 = default）。
		Groups []string `json:"groups"`
		// Provider 本任务的取号平台（临时覆盖，不改全局配置）：
		// haozhuma/ecode/both/auto；空 = 用全局 mode。
		Provider          string `json:"provider"`
		UseSavedPlatforms bool   `json:"use_saved_platforms"`
		// 仅作用于本批豪猪取号，不改监控项目或 E码云设置。
		HaozhumaCardType *string `json:"haozhuma_card_type"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确"})
		return
	}
	if !req.UseSavedPlatforms && !h.cfg.AutoEnroll.SMSConfigured() {
		writeJSON(w, 400, map[string]string{"error": "请先配置接码平台凭据"})
		return
	}
	switch strings.TrimSpace(req.Provider) {
	case "", "auto", "haozhuma", "ecode", "both":
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "provider 只能是 auto/haozhuma/ecode/both"})
		return
	}
	if req.Count < 1 || req.Count > 50 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "count 需在 1-50 之间"})
		return
	}
	req.Groups = normalizeRunGroups(req.Groups)
	// 分组在启动时就校验存在性：比等到加号成功才在登记回调里失败好——
	// 那时号码已消耗，登记失败只能事后手动补。
	if h.cfg.Groups != nil {
		known := map[string]bool{}
		for _, g := range h.cfg.Groups.List() {
			known[g] = true
		}
		for _, g := range req.Groups {
			if g = strings.TrimSpace(g); g != "" && (!known[g] || !groups.RegionCompatible(h.cfg.Groups.RegionOf(g), groups.RegionCN)) {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "分组 " + g + " 不存在"})
				return
			}
		}
	}
	if req.Workers < 0 || req.Workers > 8 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "workers 需在 1-8 之间（不填默认 3）"})
		return
	}
	// 0 = 不指定（用默认）。越界直接报错而不是静默夹取：用户以为调到了 100 次，
	// 实际只有 36 次，会一直困惑为什么还是收不到码。
	if req.PollCount < 0 || req.PollCount > maxPollCount {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": fmt.Sprintf("poll_count 需在 1-%d 之间（不填默认 %d 次，约 %d 秒）",
				maxPollCount, defaultPollCount, defaultPollCount*5),
		})
		return
	}
	if req.MaxAttempts < 0 || req.MaxAttempts > maxAttemptsLimit {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": fmt.Sprintf("max_attempts 需在 1-%d 之间（不填按目标数推导）", maxAttemptsLimit),
		})
		return
	}
	var selection *haozhuma.PhoneSelection
	if req.HaozhumaCardType != nil {
		card, err := haozhuma.NormalizeCardType(*req.HaozhumaCardType)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		if card != "" && strings.TrimSpace(req.Provider) == "ecode" {
			writeJSON(w, 400, map[string]string{"error": "豪猪号码类型不适用于仅 E码云任务，请使用 E码云平台配置"})
			return
		}
		selection = &haozhuma.PhoneSelection{CardType: card}
	}
	var taskClient *haozhuma.Client
	if req.UseSavedPlatforms {
		var err error
		taskClient, err = h.buildTaskSMS(r.Context(), strings.TrimSpace(req.Provider))
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
	}
	err := h.cfg.AutoEnroll.AutoRunWith(AutoRunOptions{
		Client: taskClient, Source: "manual",
		PhoneSelection: selection,
		Want:           req.Count,
		Workers:        req.Workers,
		PollCount:      req.PollCount,
		MaxAttempts:    req.MaxAttempts,
		Groups:         req.Groups,
		ProviderMode:   strings.TrimSpace(req.Provider),
	})
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	// 回显**生效值**：前端据此显示"这次真的按几次轮询跑"。
	st := h.cfg.AutoEnroll.Status()
	writeJSON(w, http.StatusAccepted, map[string]any{
		"ok":                 true,
		"count":              req.Count,
		"workers":            st.Workers,
		"poll_count":         st.PollCount,
		"max_attempts":       st.MaxAttempts,
		"haozhuma_card_type": st.HaozhumaCardType,
		"note":               "任务已在后台运行，用 GET /admin/account/sms/auto-enroll 查看进度",
	})
}

// accountSMSAutoEnrollStatus 查询自动加号进度。
func (h *Handler) accountSMSAutoEnrollStatus(w http.ResponseWriter, r *http.Request) {
	if h.cfg.AutoEnroll == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "自动加号未启用"})
		return
	}
	st := h.cfg.AutoEnroll.Status()
	body := map[string]any{
		"enabled": h.cfg.AutoEnroll.SMSConfigured(),
		"running": st.Running, "attempts": st.Attempts,
		"ok": st.OK, "fail": st.Fail, "logs": st.Logs,
		"consumed": st.Consumed, "supplier_counts": st.SupplierCounts, "want": st.Want, "provider": st.Provider, "source": st.Source, "config_busy": st.ConfigBusy, "groups": st.Groups, "received": st.Received, "stopping": st.ManualStop,
		// held > 0 表示还有号占着豪猪额度（会拖累后续取号），控制台要能看见。
		"held": st.Held, "released": st.Released,
		"haozhuma_card_type": st.HaozhumaCardType,
	}
	if h.cfg.UIDWatcher != nil {
		body["monitor_enabled"] = h.cfg.UIDWatcher.Status().Enabled
	}
	if body["enabled"] == false {
		body["reason"] = "请在接码平台配置中选择豪猪或 E码云，验证并保存凭据后立即启用"
	}
	if st.Workers > 0 {
		body["workers"] = st.Workers
	}
	// 本次生效的轮询次数 / 尝试上限：控制台据此显示，也让"填了但被夹住"可见。
	if st.PollCount > 0 {
		body["poll_count"] = st.PollCount
	}
	if st.MaxAttempts > 0 {
		body["max_attempts"] = st.MaxAttempts
	}
	// 终止原因（余额不足/熔断/无号可取）：控制台据此提示用户，别只显示 0 成功。
	if st.StopReason != "" {
		body["stop_reason"] = st.StopReason
	}
	// 余额由独立的账户概览接口获取；任务状态轮询只读内存，不请求供应商。
	writeJSON(w, http.StatusOK, body)
}

// accountSMSReleaseAll 一键释放豪猪名下所有占用中的号码（cancelAllRecv）。
//
// 使用场景：额度被历史遗留号占满（「您的余额不足,请释放拉黑后再取号」）
// 但逐号补释放一直失败，或账本外的号（手动测试等）也占着额度。语义与
// 豪猪后台的"释放全部"按钮相同。任务运行中返回 409（在途号码会被一并
// 放掉，所有 worker 白等）。
func (h *Handler) accountSMSReleaseAll(w http.ResponseWriter, r *http.Request) {
	if h.cfg.AutoEnroll == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "自动加号未启用"})
		return
	}
	done, heldBefore, err := h.cfg.AutoEnroll.ReleaseAllHeld(r.Context())
	if errors.Is(err, ErrBusy) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "豪猪释放失败: " + err.Error()})
		return
	}
	h.cfg.AutoEnroll.AppendLog("一键释放完成：豪猪名下占用号码已全部归还（含账本外 %d 个遗留号）", heldBefore)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "released": done, "ledger_cleared": heldBefore,
	})
}

// smsLoginStatus 把登录失败映射到 HTTP 状态码：会话失效用 410，其余上游/参数
// 问题用 502 或 400，便于控制台区分"重发验证码"与"直接报错"。
func smsLoginStatus(err error) int {
	switch {
	case errors.Is(err, smslogin.ErrSessionNotFound):
		return http.StatusGone
	case errors.Is(err, smslogin.ErrSessionBusy):
		return http.StatusConflict
	case errors.Is(err, smslogin.ErrGlobalUnsupported):
		return http.StatusBadRequest
	}
	var ue *smslogin.Error
	if errors.As(err, &ue) {
		switch ue.Step {
		case "发送验证码", "校验验证码", "读取账号", "人机校验":
			return http.StatusBadRequest
		}
		return http.StatusBadGateway
	}
	return http.StatusBadRequest
}

// smsLoginErrorBody 组装错误响应，并带上 retryable 让前端决定是保留当前会话
// （验证码填错，直接重填即可）还是清空状态要求重新发码。
func smsLoginErrorBody(err error) map[string]any {
	body := map[string]any{"error": err.Error(), "retryable": false}
	var ue *smslogin.Error
	if errors.As(err, &ue) && ue.Retryable {
		body["retryable"] = true
	}
	switch {
	case errors.Is(err, smslogin.ErrCodeWrong):
		body["reason"] = "code_wrong"
	case errors.Is(err, smslogin.ErrTooFrequent):
		body["reason"] = "too_frequent"
	case errors.Is(err, smslogin.ErrSessionNotFound):
		body["reason"] = "session_expired"
	case errors.Is(err, smslogin.ErrSessionBusy):
		body["reason"] = "busy"
	case errors.Is(err, smslogin.ErrCaptchaPending):
		body["reason"] = "captcha_pending"
	case errors.Is(err, smslogin.ErrCaptchaIncomplete):
		body["reason"] = "captcha_incomplete"
	}
	if ue != nil && ue.Step == "取回凭证" && ue.Retryable {
		body["reason"] = "ticket_pending"
	}
	return body
}

func (h *Handler) checkinAccount(w http.ResponseWriter, r *http.Request) {
	uid := strings.TrimSpace(r.PathValue("uid"))
	if uid == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "账号 UID 不能为空"})
		return
	}
	if h.cfg.CheckinAccount == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "签到服务不可用"})
		return
	}
	res := h.cfg.CheckinAccount(uid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": res.OK, "uid": res.UID, "detail": res.Detail})
}

func (h *Handler) keepaliveAccount(w http.ResponseWriter, r *http.Request) {
	uid := strings.TrimSpace(r.PathValue("uid"))
	if uid == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "账号 UID 不能为空"})
		return
	}
	if h.cfg.KeepaliveAccount == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "保活服务不可用"})
		return
	}
	res := h.cfg.KeepaliveAccount(uid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": res.OK, "uid": res.UID, "detail": res.Detail})
}

func (h *Handler) removeAccountFile(uid string, account *auth.Auth) error {
	snapshot := account.Snapshot()
	path := snapshot.FilePath
	if path == "" {
		if h.cfg.AuthDir == "" || filepath.Base(uid) != uid {
			return nil
		}
		path = filepath.Join(h.cfg.AuthDir, "workbuddy-"+uid+".json")
	}
	if h.cfg.AuthDir == "" {
		return fmt.Errorf("auth_dir 未配置")
	}
	root, err := filepath.Abs(h.cfg.AuthDir)
	if err != nil {
		return err
	}
	target, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("账号文件不在 auth_dir 内")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return auth.WithCredentialWrite(ctx, target, func() error {
		return auth.RemoveCredentialFile(target)
	})
}

func (h *Handler) healthz(w http.ResponseWriter, r *http.Request) {
	total, healthy, _, _, _ := h.cfg.Pool.CountsDetailed()
	// 用 ServableNow 判定：healthy>0 但全占满在途时 chat 会 503，探活必须同口径，
	// 否则负载均衡器会把流量持续打进无法受理的实例。
	status := http.StatusOK
	if !h.cfg.Pool.ServableNow() {
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, status, map[string]any{"healthy": healthy, "total": total, "providers": map[string]any{"workbuddy": h.workBuddyHealth(), "raccoon": h.raccoonAvailability(r.Context()), "codearts": h.codeArtsAvailability(r.Context())}})
}

func (h *Handler) status(w http.ResponseWriter, r *http.Request) {
	view, err := h.cfg.Pool.ReadDisplay(r.Context(), upstream.NormalizeModelID(r.URL.Query().Get("model")))
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "account_store_unavailable"})
		return
	}
	sticky := 0
	if h.cfg.StickyCount != nil {
		sticky = h.cfg.StickyCount()
	}
	redisMode := h.cfg.RedisMode
	if redisMode == "" {
		redisMode = "noop"
	}
	// 分组归属快照（分组存储启用时）：账号列表页一次拉齐，省得逐账号 GET。
	var accountGroups map[string][]string
	if h.cfg.Groups != nil {
		accountGroups = h.cfg.Groups.SnapshotAccountGroups()
	}
	balances := map[string]collection.Snapshot{}
	if h.cfg.Collection != nil {
		uids := make([]string, 0, len(view.Accounts))
		for _, a := range view.Accounts {
			uids = append(uids, a.UID)
		}
		balances = h.cfg.Collection.SnapshotMetadata(uids, "balance")
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"accounts":           view.Accounts,
		"pool_revision":      view.Revision,
		"pool_sampled_at":    view.SampledAt,
		"providers":          map[string]any{"workbuddy": workBuddyHealthFromCounts(view.Total, view.Healthy, view.Cooling, view.Disabled, view.InFlightFull), "raccoon": h.raccoonAvailability(r.Context()), "codearts": h.codeArtsAvailability(r.Context())},
		"collection_balance": balances,
		"account_groups":     accountGroups,
		"total":              view.Total,
		"healthy":            view.Healthy,
		"cooling":            view.Cooling,
		"disabled":           view.Disabled,
		"in_flight_full":     view.InFlightFull,
		"concurrency":        view.Capacity,
		"sticky_sessions":    sticky,
		"redis_mode":         redisMode,
		"metrics":            h.metricsSnapshot(),
	})
}

func (h *Handler) stats(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, h.metricsSnapshot())
}

func (h *Handler) requests(w http.ResponseWriter, r *http.Request) {
	// 在边界处夹紧 limit。存储层各自还有一道防御性夹紧，但依赖后端实现意味着
	// 换个后端就换一套行为；"limit=100000000" 这种客户端输入不该被放行。
	const defaultRequestsLimit, maxRequestsLimit = 50, 500
	limit := defaultRequestsLimit
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if value, err := strconv.Atoi(raw); err == nil && value > 0 {
			limit = value
			if limit > maxRequestsLimit {
				limit = maxRequestsLimit
			}
		}
	}
	if h.cfg.RequestLogStore == nil {
		writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []RequestLog{}})
		return
	}
	// 控制台的请求日志页：带任何筛选参数时走数据库下推查询，支持
	// 时间窗/模型/状态/账号等多维过滤；老客户端（只传 limit）行为不变——
	// 无筛选时的 QueryRequests 与 RecentRequests 等价。
	if queryStore, ok := h.cfg.RequestLogStore.(RequestLogQueryStore); ok {
		filter, _ := parseRequestLogFilter(r, limit)
		filter.Limit = limit
		records, err := queryStore.QueryRequests(filter)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": map[string]string{"code": "request_log_unavailable", "message": err.Error()}})
			return
		}
		if records == nil {
			records = []RequestLog{}
		}
		body := map[string]any{"object": "list", "data": records}
		// include=summary 时附带全量聚合（不受 limit 截断），仪表盘的
		// 时间窗统计靠它显示精确总数。
		if strings.Contains(r.URL.Query().Get("include"), "summary") {
			summary, err := queryStore.SummarizeRequests(filter)
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": map[string]string{
					"code": "request_summary_unavailable", "message": "request summary is temporarily unavailable",
				}})
				return
			}
			body["summary"] = summary
		}
		writeJSON(w, http.StatusOK, body)
		return
	}
	records, err := h.cfg.RequestLogStore.RecentRequests(limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": map[string]string{"code": "request_log_unavailable", "message": err.Error()}})
		return
	}
	if records == nil {
		records = []RequestLog{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": records})
}

// parseRequestLogFilter decodes console filter query parameters. ok=false
// means no filter parameter was supplied at all, letting the endpoint keep
// its legacy behaviour.
func parseRequestLogFilter(r *http.Request, limit int) (RequestLogFilter, bool) {
	query := r.URL.Query()
	filter := RequestLogFilter{Limit: limit}
	seen := false
	if raw := strings.TrimSpace(query.Get("since")); raw != "" {
		if value, err := strconv.ParseInt(raw, 10, 64); err == nil {
			filter.SinceUnix = value
			seen = true
		}
	}
	if raw := strings.TrimSpace(query.Get("until")); raw != "" {
		if value, err := strconv.ParseInt(raw, 10, 64); err == nil {
			filter.UntilUnix = value
			seen = true
		}
	}
	for param, target := range map[string]*string{
		"model":   &filter.Model,
		"route":   &filter.Route,
		"account": &filter.AccountUID,
		"region":  &filter.Region,
		"code":    &filter.ErrorCode,
		"error":   &filter.ErrorCode,
		"id":      &filter.ID,
	} {
		if raw := strings.TrimSpace(query.Get(param)); raw != "" {
			*target = raw
			seen = true
		}
	}
	if raw := strings.TrimSpace(query.Get("status")); raw != "" {
		if value, err := strconv.Atoi(raw); err == nil {
			filter.Status = value
			seen = true
		}
	}
	if raw := strings.TrimSpace(query.Get("success")); raw != "" {
		value := false
		if raw == "1" || strings.EqualFold(raw, "true") {
			value = true
		} else if raw != "0" && !strings.EqualFold(raw, "false") {
			return filter, seen
		}
		filter.Success = &value
		seen = true
	}
	if raw := strings.TrimSpace(query.Get("ttfb_min")); raw != "" {
		if value, err := strconv.ParseInt(raw, 10, 64); err == nil && value > 0 {
			filter.TTFBMinMillis = value
			seen = true
		}
	}
	if raw := strings.TrimSpace(query.Get("ttfb_max")); raw != "" {
		if value, err := strconv.ParseInt(raw, 10, 64); err == nil && value > 0 {
			filter.TTFBMaxMillis = value
			seen = true
		}
	}
	return filter, seen
}

func (h *Handler) metricsSnapshot() map[string]any {
	var snapshot map[string]any
	if h.cfg.MetricsStore != nil {
		snapshot = h.cfg.MetricsStore.SnapshotMetrics()
	} else {
		snapshot = metricsSnapshot()
	}
	out := make(map[string]any, len(snapshot)+1)
	for k, v := range snapshot {
		out[k] = v
	}
	out["inference_process"] = h.inferenceResults.snapshot()
	return out
}

// 静态 WorkBuddy 模型表（动态接口失败时的回退；两种区域共用兼容别名）。
var staticModels = []map[string]any{
	{"id": "glm-5.2", "object": "model", "created": 1753600000, "owned_by": "workbuddy", "context_length": 131072},
	{"id": "glm-5.1", "object": "model", "created": 1753600000, "owned_by": "workbuddy", "context_length": 131072},
	{"id": "glm-5v-turbo", "object": "model", "created": 1753600000, "owned_by": "workbuddy", "context_length": 131072},
	{"id": "kimi-k3", "object": "model", "created": 1753600000, "owned_by": "workbuddy", "context_length": 131072},
	{"id": "kimi-k2.7-code", "object": "model", "created": 1753600000, "owned_by": "workbuddy", "context_length": 131072},
	{"id": "minimax-m3", "object": "model", "created": 1753600000, "owned_by": "workbuddy", "context_length": 131072},
	{"id": "hy3", "object": "model", "created": 1753600000, "owned_by": "workbuddy", "context_length": 131072},
	{"id": "hy3-preview", "object": "model", "created": 1753600000, "owned_by": "workbuddy", "context_length": 131072},
	{"id": "hy3-preview-agent", "object": "model", "created": 1753600000, "owned_by": "workbuddy", "context_length": 131072},
	{"id": "deepseek-v4-pro", "object": "model", "created": 1753600000, "owned_by": "workbuddy", "context_length": 131072},
	{"id": "deepseek-v4-flash", "object": "model", "created": 1753600000, "owned_by": "workbuddy", "context_length": 131072},
}

// dynamicModelsCache 动态模型缓存。
var dynamicModelsCache struct {
	sync.RWMutex
	ids      []upstream.ModelInfo
	fetched  time.Time // 最近一次成功拉取时间
	lastFail time.Time // 最近一次拉取失败时间（负缓存）
}

const (
	dynamicModelsTTL        = time.Hour
	modelsFetchFailCooldown = 5 * time.Minute
)

func invalidateDynamicModelsCache() {
	dynamicModelsCache.Lock()
	dynamicModelsCache.ids = nil
	dynamicModelsCache.fetched = time.Time{}
	dynamicModelsCache.lastFail = time.Time{}
	dynamicModelsCache.Unlock()
}

// models 返回模型列表：优先动态（缓存 1h），失败回退静态表。
func (h *Handler) models(w http.ResponseWriter, r *http.Request) {
	items := h.modelsForRequest(r)
	if isAnthropicModelsRequest(r) {
		writeAnthropicModels(w, r, items)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": items})
}

func (h *Handler) workbuddyModelsForRequest(r *http.Request) []map[string]any {
	allow := h.allowSet(scopeFromRequest(r))
	if h.cfg.Collection != nil {
		infos := h.collectedModels(allow)
		out := []map[string]any{}
		for _, mi := range infos {
			if mi.ContextWindow == 0 {
				mi.ContextWindow = 131072
			}
			out = append(out, map[string]any{"id": mi.ID, "object": "model", "created": 1753600000, "owned_by": "workbuddy", "context_length": mi.ContextWindow, "max_output_tokens": mi.MaxTokens})
		}
		if len(out) == 0 {
			out = staticModels
		}
		return h.filterWorkBuddyModels(out, allow)
	}
	return h.filterWorkBuddyModels(h.modelList(), allow)
}

// modelList 动态获取模型列表并包装成 OpenAI 格式（含 context_length）。
func (h *Handler) modelList() []map[string]any {
	if infos := h.fetchDynamicModels(); len(infos) > 0 {
		out := make([]map[string]any, 0, len(infos))
		for _, mi := range infos {
			entry := map[string]any{
				"id":                mi.ID,
				"object":            "model",
				"created":           1753600000,
				"owned_by":          "workbuddy",
				"context_length":    mi.ContextWindow,
				"max_output_tokens": mi.MaxTokens,
			}
			if mi.ContextWindow == 0 {
				entry["context_length"] = 131072 // 兜底
			}
			out = append(out, entry)
		}
		return out
	}
	return staticModels
}

// fetchDynamicModels 从池中任一健康账号拉模型列表（含 contextWindow/maxTokens），缓存 1h。
// 拉取失败记录时间戳进入 5min 负缓存，冷却期内直接用静态表，避免反复打上游。
func (h *Handler) fetchDynamicModels() []upstream.ModelInfo {
	if h.cfg.Pool == nil || h.cfg.Upstream == nil {
		return nil
	}
	if h.cfg.Collection != nil {
		return h.collectedModels(nil)
	}
	if h.cfg.CollectionRequired {
		return nil
	}
	dynamicModelsCache.RLock()
	if len(dynamicModelsCache.ids) > 0 && time.Since(dynamicModelsCache.fetched) < dynamicModelsTTL {
		out := dynamicModelsCache.ids
		dynamicModelsCache.RUnlock()
		return out
	}
	// 失败负缓存：冷却期内不再请求上游。
	if !dynamicModelsCache.lastFail.IsZero() && time.Since(dynamicModelsCache.lastFail) < modelsFetchFailCooldown {
		dynamicModelsCache.RUnlock()
		return nil
	}
	dynamicModelsCache.RUnlock()

	acct := h.cfg.Pool.Pick()
	if acct == nil {
		return nil
	}
	infos, err := h.cfg.Upstream.FetchModels(acct)
	if err != nil || len(infos) == 0 {
		// 代理池没有可用节点是池级故障，不是这个账号的错：惩罚它只会让
		// 健康账号因为代理不足被熔断。全局负缓存仍然生效，避免反复打上游。
		if !errors.Is(err, upstream.ErrNoProxyNode) {
			h.cfg.Pool.NoteError(acct.UID)
		}
		dynamicModelsCache.Lock()
		dynamicModelsCache.lastFail = time.Now()
		dynamicModelsCache.Unlock()
		return nil
	}
	dynamicModelsCache.Lock()
	dynamicModelsCache.ids = infos
	dynamicModelsCache.fetched = time.Now()
	dynamicModelsCache.lastFail = time.Time{} // 成功则清空负缓存
	dynamicModelsCache.Unlock()
	return infos
}

func (h *Handler) chatCompletions(w http.ResponseWriter, r *http.Request) {
	body, tooLarge, err := h.readRequestBody(r)
	if tooLarge {
		writeOpenAIError(w, http.StatusRequestEntityTooLarge, "request_too_large",
			fmt.Sprintf("request body exceeds %d MB limit", h.currentMaxRequestBody()/bodylimit.BytesPerMB))
		return
	}
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "read body: "+err.Error())
		return
	}
	// 请求体只做一次全量 JSON 解码，后续所有消费方（image part 校验、stream
	// 探测、统计元数据、会话键提取、上游改写）共享同一份 map。此前这里是
	// 5 次独立解码（其中 3 次是最贵的 map[string]any），成本随请求体大小
	// 与 RPS 双重放大。map 而非 json.Valid 的原因不变：必须放行对象、拒绝
	// 数组与 null。nil map 检查同理——`null` 解码成功但留下 nil。
	var bodyDoc map[string]any
	if err := json.Unmarshal(body, &bodyDoc); err != nil || bodyDoc == nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "request body must be a JSON object")
		return
	}
	if err := validateImagePartsDoc(bodyDoc); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_image", err.Error())
		return
	}
	h.dispatchProviderChat(w, r, body, bodyDoc)
}

// validateImageParts catches malformed multimodal parts before they reach the
// upstream. It intentionally leaves unknown content-part types untouched for
// provider compatibility.
func validateImageParts(body []byte) error {
	var doc struct {
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil // preserve the existing upstream handling for generic JSON errors
	}
	return validateImagePartsMessages(doc.Messages)
}

// validateImagePartsDoc 是 validateImageParts 的免解码入口：直接消费请求
// 入口已解码好的 body map（messages 字段）。
func validateImagePartsDoc(doc map[string]any) error {
	messages, _ := doc["messages"].([]any)
	var msgs []map[string]any
	for _, raw := range messages {
		if m, ok := raw.(map[string]any); ok {
			msgs = append(msgs, m)
		}
	}
	return validateImagePartsMessages(msgs)
}

func validateImagePartsMessages(doc []map[string]any) error {
	for mi, message := range doc {
		parts, ok := message["content"].([]any)
		if !ok {
			continue
		}
		for pi, raw := range parts {
			part, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			typ, _ := part["type"].(string)
			if typ != "image_url" && typ != "input_image" {
				continue
			}
			if url, ok := part["image_url"].(string); ok && strings.TrimSpace(url) != "" {
				continue
			}
			if image, ok := part["image_url"].(map[string]any); ok {
				if url, _ := image["url"].(string); strings.TrimSpace(url) != "" {
					continue
				}
				if fileID, _ := image["file_id"].(string); strings.TrimSpace(fileID) != "" {
					continue
				}
			}
			if fileID, _ := part["file_id"].(string); strings.TrimSpace(fileID) != "" {
				continue
			}
			return fmt.Errorf("messages[%d].content[%d] image part requires image_url.url or file_id", mi, pi)
		}
	}
	return nil
}

func setRequestError(st *chatStat, code, message string) {
	st.errorCode = code
	st.errorMessage = truncateRequestError(message)
}

func truncateRequestError(message string) string {
	message = strings.TrimSpace(message)
	if len(message) > 1024 {
		return message[:1024]
	}
	return message
}

func (h *Handler) requestPassthrough(r *http.Request) bool {
	if !h.currentPassthrough() {
		return false
	}
	value := strings.TrimSpace(strings.ToLower(r.Header.Get("X-WorkBuddy-Passthrough")))
	if value == "" {
		return true
	}
	return value == "1" || value == "true" || value == "yes" || value == "on"
}

// currentPassthrough 读运行时透传开关（WebUI 保存后即时变更，不再读启动配置）。
func (h *Handler) currentPassthrough() bool {
	h.featuresMu.RLock()
	defer h.featuresMu.RUnlock()
	return h.passthrough
}

// responsesAPIEnabled 读运行时 Responses 端点开关。
func (h *Handler) responsesAPIEnabled() bool {
	h.featuresMu.RLock()
	defer h.featuresMu.RUnlock()
	return !h.responsesOff
}

// currentCreditPolicy 读运行时费率（billing.* 由 WebUI 修改即时生效）。
func (h *Handler) currentCreditPolicy() CreditPolicy {
	h.featuresMu.RLock()
	defer h.featuresMu.RUnlock()
	return h.creditPolicy
}

// applyErrorPolicy 按错误分类对账号施加冷却/禁用/熔断策略（最终版状态机）。
// kind 是唯一权威分类（来自 upstream.Classify），此处不再按原始 status 二次判断。
// 仅在 chatCompletions 轮转循环内调用：调用方已准备好 lastErr 并打算 continue 换号。
//
// 六条路径，各司其职：
//   - ErrHardCredit → CooldownUntilTomorrow4AM：即时硬冷却到次日 04:00（等签到恢复）。
//   - ErrSoftRate：有模型上下文时只冷却该模型；无模型时退回账号级 CoolSoft/CoolRateLimit。
//     上游 code=6004 或带 reset 时间的限流 → 精确冷却到 reset，期间不对该模型兜底重试。
//   - ErrNotFound → Cooldown(CoolSoft)：即时账号级软冷却（404）。
//   - ErrSessionDead → Disable：session 死亡，永久禁用（需人工重登）。
//   - ErrAccountDisabled → Disable：上游明确报告账号已禁用。
//   - ErrUnauthorized：调用方隔离账号并启动一次后台刷新，然后换号重试。
//   - ErrRiskFlag → NoteRiskStrike：11140 风控连续计数，达阈值自动 Disable
//     （健康号偶发的内容审核触发会被 NoteSuccess 清零，不会连坐）。
//   - ErrServer → NoteError：喂单一连续失败计数器 fails + 累计错误 errTotal，
//     达到 breakerThreshold 触发熔断（指数退避）。
//   - 其他（default：ErrClient/ErrNone）→ 只换号不罚（防雪崩），不喂熔断。
//
// 恢复出口：账号级/模型级 CoolSoft、CoolRateLimit、CoolHard 各自到期自动恢复；熔断按其指数退避截止到期；
// 成功（NoteSuccess）清 fails/熔断；签到解冻（ReenableIfCredits→reviveCoolingLocked）只清冷却，不动熔断。
func (h *Handler) applyErrorPolicy(uid, model string, kind upstream.ErrKind, body string) {
	switch kind {
	case upstream.ErrHardCredit:
		// 402 + 余额关键词即积分耗尽：同步冷却到次日 04:00（签到任务 09/21 点恢复），
		// 不需要异步核查（冗余）。立即换号。
		h.cfg.Pool.CooldownUntilTomorrow4AM(uid, "余额不足")
	case upstream.ErrSoftRate:
		now := time.Now()
		model = strings.TrimSpace(model)
		if model == "-" {
			model = ""
		}
		if isExplicitRateLimit(body) {
			if resetAt, ok := rateLimitResetAt(body, now); ok {
				reason := rateLimitReason(body, resetAt)
				if model != "" {
					h.cfg.Pool.CooldownModelUntil(uid, model, resetAt, reasonWithModel(reason, model))
				} else {
					h.cfg.Pool.CooldownUntil(uid, pool.CoolRateLimit, resetAt, reason)
				}
			} else {
				// code=6004 without a parseable timestamp remains strict: do not
				// keep hammering the account while the upstream window is unknown.
				reason := rateLimitFallbackReason(body)
				if model != "" {
					h.cfg.Pool.CooldownModel(uid, model, h.cfg.SoftCooldown, reasonWithModel(reason, model))
				} else {
					h.cfg.Pool.Cooldown(uid, pool.CoolRateLimit, h.cfg.SoftCooldown, reason)
				}
			}
		} else {
			reason := "429 rate limit"
			if model != "" {
				h.cfg.Pool.CooldownModel(uid, model, h.cfg.SoftCooldown, reasonWithModel(reason, model))
			} else {
				h.cfg.Pool.Cooldown(uid, pool.CoolSoft, h.cfg.SoftCooldown, reason)
			}
		}
	case upstream.ErrSessionDead:
		h.cfg.Pool.Disable(uid, "12153 session dead")
	case upstream.ErrAccountDisabled:
		h.cfg.Pool.Disable(uid, "upstream account disabled")
	case upstream.ErrRiskFlag:
		// 11140 账号级风控：喂连续计数，达阈值自动 Disable（返回的 reason
		// 非空 = 本次触发禁用，打日志供运维归因）。冷却无意义——风控
		// 不自愈，余额/token 都正常，唯独 chat 通道被拒。
		if reason := h.cfg.Pool.NoteRiskStrike(uid); reason != "" {
			log.Printf("pool: account %s disabled by risk policy: %s", uid, reason)
		}
	case upstream.ErrNotFound:
		// 404 短冷却（软冷却），防雪崩。
		h.cfg.Pool.Cooldown(uid, pool.CoolSoft, h.cfg.SoftCooldown, "upstream 404")
	case upstream.ErrServer:
		// 5xx 上游故障：Classify 已把 ≥500 判为 ErrServer，在此喂熔断计数（不再手写 status>=500）。
		h.cfg.Pool.NoteError(uid)
	default:
		// 其余（ErrClient/ErrNone）：只换号不罚（防雪崩），不喂熔断。
	}
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// readRequestBody 读取请求体，超过当前配置的上限时返回 tooLarge=true。
// 上限是运行时可变的（WebUI「请求体大小限制」卡片即时生效）：每次请求
// 读取 featuresMu 保护下的副本，已读入途的请求不受后续调小的影响。
func (h *Handler) readRequestBody(r *http.Request) ([]byte, bool, error) {
	limit := h.currentMaxRequestBody()
	raw, err := io.ReadAll(io.LimitReader(r.Body, int64(limit)+1))
	if len(raw) > limit {
		return nil, true, nil
	}
	return raw, false, err
}

// currentMaxRequestBody 读运行时请求体上限（字节）。
func (h *Handler) currentMaxRequestBody() int {
	h.featuresMu.RLock()
	defer h.featuresMu.RUnlock()
	return h.maxRequestBody
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	raw, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func writeOpenAIError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    "api_error",
			"code":    code,
		},
	})
}
