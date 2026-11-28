// Package server 暴露 OpenAI 兼容 HTTP 接口，内部驱动 pool 挑号 + upstream 转发。
package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	project "workbuddy2api"
	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/cacheroute"
	"workbuddy2api/internal/collection"
	"workbuddy2api/internal/groups"
	"workbuddy2api/internal/growthlimit"
	"workbuddy2api/internal/haozhuma"
	"workbuddy2api/internal/haozhumah5"
	"workbuddy2api/internal/lifecycle"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/promptguard"
	"workbuddy2api/internal/reqproxy"
	"workbuddy2api/internal/responsehistory"
	"workbuddy2api/internal/scheduler"
	"workbuddy2api/internal/session"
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
	CollectionRequired bool
	AccountAdminLock   *sync.Mutex
	PromptGuard        *promptguard.Manager
	Traffic            *traffic.Tracker
	Pool               *pool.Pool
	Upstream           *upstream.Client
	APIKey             string // 管理员密钥（空 = 无管理员密钥；多密钥体系下的全权限密钥）
	FrontendPassword   string // 前端控制台密码；空 = 不启用前端密码
	// Groups 分组 + 多密钥存储（可选；nil = 分组功能关闭，仅管理员密钥）。
	Groups           *groups.Store
	ConfigPath       string // 配置文件路径，供控制台保存签到配置
	AuthDir          string
	Region           string
	LoginBin         string // OAuth 登录辅助程序路径
	CheckinNow       func()
	CreditRefreshNow func()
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
	webAuthority      webAuthorityState
	requestCapture    captureManager
	cacheRouter       *cacheroute.Router
	sessionResolver   *session.Resolver
	cfg               Config
	mux               *http.ServeMux
	sessionsMu        sync.Mutex
	sessions          map[string]time.Time
	configMu          sync.Mutex
	accountAdminMu    *sync.Mutex // shared with collection credential commits
	accountTransferMu sync.Mutex  // bounds concurrent password derivation work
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
	ParentID  string           `json:"parent_id,omitempty"`
	RouteKey  string           `json:"route_key"`
	CreatedAt int64            `json:"created_at_unix_ms,omitempty"`
	ExpiresAt int64            `json:"expires_at_unix_ms,omitempty"`
}

const (
	// defaultMaxRequestBodyBytes 请求体大小上限的默认值（8 MB）。运行时
	// 上限存在 h.maxRequestBody（WebUI 可改），这里只作为 Config 未注入 /
	// 零值时的兜底，以及与新上限联动校验的常量基准。
	defaultMaxRequestBodyBytes = 8 * 1_000_000
	// min/maxWebRequestBodyBytes 是 WebUI 修改请求体上限时的合法范围
	//（1 MB - 128 MB）。上限不能开放到任意大：请求体会全量读进内存做
	// 一次 JSON 解码，无界的上限等于自拒式内存耗尽。
	minWebRequestBodyBytes = 1_000_000
	maxWebRequestBodyBytes = 128 * 1_000_000
	unlockFailureLimit     = 5
	unlockFailureWindow    = time.Minute
	unlockBlockDuration    = 5 * time.Minute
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
		cfg.RefreshSkew = 10 * time.Minute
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
	h.mux.HandleFunc("GET /v1/models/{model}", h.withModelsAuth(h.model))
	// Some OpenAI-compatible clients append endpoint paths to a bare base URL.
	// Route these aliases through exactly the same authentication and handlers.
	h.mux.HandleFunc("POST /chat/completions", h.withAuth(h.chatCompletions))
	h.mux.HandleFunc("POST /responses", h.withAuth(h.responses))
	h.mux.HandleFunc("GET /models", h.withModelsAuth(h.models))
	h.mux.HandleFunc("GET /models/{model}", h.withModelsAuth(h.model))
	h.mux.HandleFunc("GET /status", h.withAuth(h.status))
	h.mux.HandleFunc("GET /stats", h.withAuth(h.stats))
	h.mux.HandleFunc("GET /admin/traffic", h.withFrontend(h.trafficStats))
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
			// 1) config.json：从 sms.haozhuma.uids 里剔除。
			if h.cfg.ConfigPath != "" {
				h.configMu.Lock()
				raw, err := os.ReadFile(h.cfg.ConfigPath)
				if err == nil {
					var doc map[string]any
					if json.Unmarshal(raw, &doc) == nil {
						if sms, _ := doc["sms"].(map[string]any); sms != nil {
							if hz, _ := sms["haozhuma"].(map[string]any); hz != nil {
								if cur, _ := hz["uids"].([]any); cur != nil {
									drop := map[string]bool{}
									for _, u := range uids {
										drop[u] = true
									}
									next := []any{}
									for _, u := range cur {
										if s, ok := u.(string); ok && !drop[s] {
											next = append(next, s)
										}
									}
									hz["uids"] = next
									if out, err := json.MarshalIndent(doc, "", "  "); err == nil {
										if err := writeFileAtomic(h.cfg.ConfigPath, append(out, '\n'), 0600); err != nil {
											log.Printf("[haozhuma] 对接码池出池后写回 config 失败: %v", err)
										}
									}
								}
							}
						}
					}
				}
				h.configMu.Unlock()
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
				return requestScope{kind: "admin", keyID: k.ID, keyName: k.Name}, true
			}
			return requestScope{kind: "group", group: k.Group, keyID: k.ID, keyName: k.Name}, true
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

func (h *Handler) adminConfig(w http.ResponseWriter, r *http.Request) {
	h.configMu.Lock()
	defer h.configMu.Unlock()
	if h.cfg.ConfigPath == "" {
		writeJSON(w, 200, map[string]any{"legacy_prompt_compat_migrated": h.legacyPromptMigrated()})
		return
	}
	raw, err := os.ReadFile(h.cfg.ConfigPath)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	var c struct {
		Schedule struct {
			CheckinHours   []int `json:"checkin_hours"`
			KeepaliveHours []int `json:"keepalive_hours"`
			TravelHours    []int `json:"travel_hours"`
			ActivityHours  []int `json:"activity_hours"`
			BlackcatHours  []int `json:"blackcat_hours"`
			// *Enabled 开关：老配置未写 = 启用，前端表单需要 true 初值。
			CheckinEnabled        *bool `json:"checkin_enabled"`
			TravelEnabled         *bool `json:"travel_enabled"`
			ActivityEnabled       *bool `json:"activity_enabled"`
			KeepaliveEnabled      *bool `json:"keepalive_enabled"`
			BlackcatEnabled       *bool `json:"blackcat_enabled"`
			AutoenrollGrowthTasks bool  `json:"autoenroll_growth_tasks"`
		} `json:"schedule"`
		Region string `json:"region"`
		// Features/Billing 是 WebUI 可改的运行时开关与费率（第一批：
		// 布尔开关和估算系数，读时生效）。凭据/路径/存储类配置仍只能改文件。
		// responses_api 默认开：老配置文件里没有该字段时 unmarshal 得到
		// 零值 false，必须在解码前预置 true。
		Features struct {
			SanitizeBlacklistFingerprints bool `json:"sanitize_blacklist_fingerprints"`
			Passthrough                   bool `json:"passthrough"`
			CodexCompat                   bool `json:"codex_compat"`
			DSHCompat                     bool `json:"dsh_compat"`
			ResponsesAPI                  bool `json:"responses_api"`
			AnthropicAPI                  bool `json:"anthropic_api"`
			AnthropicStrictDowngrade      bool `json:"anthropic_strict_downgrade"`
		} `json:"features"`
		Billing struct {
			InputCreditsPer1KTokens       float64 `json:"input_credits_per_1k_tokens"`
			OutputCreditsPer1KTokens      float64 `json:"output_credits_per_1k_tokens"`
			CachedInputCreditsPer1KTokens float64 `json:"cached_input_credits_per_1k_tokens"`
		} `json:"billing"`
		// Upstream 超时（WebUI 可改；秒）。老配置没有该节时显示默认值。
		Upstream struct {
			TimeoutSeconds       int `json:"timeout_seconds"`
			StreamTimeoutSeconds int `json:"stream_timeout_seconds"`
			StreamIdleSeconds    int `json:"stream_idle_seconds"`
		} `json:"upstream"`
		// SMS 豪猪接码配置（WebUI「自动加号」页）。sid/author/uid/isp 是
		// 明文回显（非凭据）；user/token 做脱敏、pass/token 只回"有没有"。
		SMS struct {
			Haozhuma haozhuma.Settings `json:"haozhuma"`
		} `json:"sms"`
		// AutoEnroll 任务控制参数（WebUI「高级设置」）。老配置没有该节时
		// 用当前 AutoEnroller 实例的生效值兜底回显（它包含环境变量/默认值）。
		AutoEnroll struct {
			MinBalance       *float64 `json:"min_balance"`
			ConsecutiveFails *int     `json:"consecutive_fails"`
			RetryDelaySecs   *int     `json:"retry_delay_seconds"`
		} `json:"autoenroll"`
		// 请求日志保留策略（WebUI 可改，运行时生效）。config.json 里是
		// 平级的 request_log_retention_days / _rows；对前端组装成嵌套
		// request_log_retention 对象（与 POST 补丁形状一致）。
		RetentionDays int `json:"request_log_retention_days"`
		RetentionRows int `json:"request_log_retention_rows"`
		// MaxRequestBodyMB 请求体大小上限（MB，WebUI 可改，运行时生效）。
		// config.json 里是平级的 max_request_body_mb；0 = 默认 8。
		MaxRequestBodyMB int `json:"max_request_body_mb"`
	}
	c.Features.ResponsesAPI = true
	c.Upstream.TimeoutSeconds = 120
	c.Upstream.StreamIdleSeconds = 120
	// schedule 新时点/开关的回显默认：老配置未写时给前端默认值（与 Default() 一致）。
	if len(c.Schedule.TravelHours) == 0 {
		c.Schedule.TravelHours = []int{9, 21}
	}
	if len(c.Schedule.ActivityHours) == 0 {
		c.Schedule.ActivityHours = []int{10}
	}
	if len(c.Schedule.BlackcatHours) == 0 {
		c.Schedule.BlackcatHours = []int{23}
	}
	if c.Schedule.CheckinEnabled == nil {
		on := true
		c.Schedule.CheckinEnabled = &on
	}
	if c.Schedule.TravelEnabled == nil {
		on := true
		c.Schedule.TravelEnabled = &on
	}
	if c.Schedule.ActivityEnabled == nil {
		on := true
		c.Schedule.ActivityEnabled = &on
	}
	if c.Schedule.KeepaliveEnabled == nil {
		on := true
		c.Schedule.KeepaliveEnabled = &on
	}
	if c.Schedule.BlackcatEnabled == nil {
		on := true
		c.Schedule.BlackcatEnabled = &on
	}
	if json.Unmarshal(raw, &c) != nil {
		writeJSON(w, 500, map[string]string{"error": "invalid config"})
		return
	}
	c.SMS.Haozhuma = c.SMS.Haozhuma.Normalized()
	// 老配置里 stream_idle_seconds 用 -1 表示关闭：统一成 0（=关闭）给前端，
	// 避免输入框里出现负数。落盘时再翻译回 -1。
	if c.Upstream.StreamIdleSeconds < 0 {
		c.Upstream.StreamIdleSeconds = 0
	}
	// 保留策略：老配置（两个键都不存在）显示旧默认 1 万条，让前端表单
	// 有明确的初始值；双零（显式配了 0/0）同样按兜底语义回显默认值。
	if c.RetentionDays == 0 && c.RetentionRows == 0 {
		c.RetentionRows = 10000
	}
	// 请求体上限：老配置没写（0）显示默认 8 MB；负数无意义，同样回默认。
	if c.MaxRequestBodyMB <= 0 {
		c.MaxRequestBodyMB = defaultMaxRequestBodyBytes / 1_000_000
	}
	// 回显运行时的实际限制，包含环境变量和旧配置键的兼容结果。
	c.MaxRequestBodyMB = h.currentMaxRequestBody() / 1_000_000
	h.featuresMu.RLock()
	c.Features.AnthropicAPI = h.anthropicAPI
	c.Features.AnthropicStrictDowngrade = h.anthropicStrictDowngrade
	h.featuresMu.RUnlock()
	if h.legacyPromptMigrated() {
		c.Features.CodexCompat = false
		c.Features.DSHCompat = false
	}
	resp := struct {
		LegacyPromptCompatMigrated bool   `json:"legacy_prompt_compat_migrated"`
		Schedule                   any    `json:"schedule"`
		Region                     any    `json:"region"`
		Features                   any    `json:"features"`
		Billing                    any    `json:"billing"`
		Upstream                   any    `json:"upstream"`
		SMS                        any    `json:"sms"`
		AutoEnroll                 any    `json:"autoenroll"`
		Retention                  any    `json:"request_log_retention"`
		ResponseHistory            any    `json:"response_history"`
		ResponseHistoryStorage     string `json:"response_history_storage"`
		// MaxRequestBodyMB 对前端组装成嵌套对象（与 POST 补丁形状一致）。
		MaxRequestBody    any `json:"max_request_body"`
		GrowthConcurrency int `json:"growth_concurrency"`
	}{
		GrowthConcurrency:          h.cfg.GrowthBudget.Current(),
		LegacyPromptCompatMigrated: h.legacyPromptMigrated(),
		Schedule:                   c.Schedule,
		Region:                     c.Region,
		Features:                   c.Features,
		Billing:                    c.Billing,
		Upstream:                   c.Upstream,
		SMS: map[string]any{
			"haozhuma": map[string]any{
				"sid":    c.SMS.Haozhuma.Sid,
				"author": c.SMS.Haozhuma.Author,
				"uid":    c.SMS.Haozhuma.UID,
				"uids":   c.SMS.Haozhuma.UIDs,
				"isp":    c.SMS.Haozhuma.ISP,
				// 双平台共存：模式/主 provider 明文；兜底挂载状态优先取
				// 运行时（FallbackModeEcho），配置文件值兜底。
				"mode":                 c.SMS.Haozhuma.Mode,
				"provider":             c.SMS.Haozhuma.Provider,
				"configured_platforms": map[string]bool{"haozhuma": platformReady(c.SMS.Haozhuma, "haozhuma"), "ecode": platformReady(c.SMS.Haozhuma, "ecode")},
				"platform_auth":        map[string]any{"haozhuma": map[string]any{"mode": haozhumaAuthMode(c.SMS.Haozhuma.Credentials.Haozhuma.User, c.SMS.Haozhuma.Credentials.Haozhuma.Token), "user": maskCredential(c.SMS.Haozhuma.Credentials.Haozhuma.User), "has_pass": c.SMS.Haozhuma.Credentials.Haozhuma.Pass != "", "has_token": c.SMS.Haozhuma.Credentials.Haozhuma.Token != ""}},
				"saved_platforms": map[string]bool{
					"haozhuma": c.SMS.Haozhuma.Credentials.Haozhuma.Token != "" || c.SMS.Haozhuma.Credentials.Haozhuma.User != "",
					"ecode":    c.SMS.Haozhuma.Credentials.Ecode.Token != "",
				},
				"ecode_keyword":      c.SMS.Haozhuma.EcodeKeyword,
				"ecode_base":         c.SMS.Haozhuma.EcodeBase,
				"ecode_card_type":    c.SMS.Haozhuma.EcodeCardType,
				"ecode_province":     c.SMS.Haozhuma.EcodeProvince,
				"fallback_base":      c.SMS.Haozhuma.FallbackBase,
				"fallback_card_type": c.SMS.Haozhuma.FallbackCardType,
				"fallback_province":  c.SMS.Haozhuma.FallbackProvince,
				"fallback_mounted": func() bool {
					if h.cfg.FallbackModeEcho != nil {
						return h.cfg.FallbackModeEcho()
					}
					return c.SMS.Haozhuma.Provider != "ecode" && c.SMS.Haozhuma.Fallback != ""
				}(),
				// 凭据脱敏：user 前后各 2 位（不足 5 位全 *）；pass/token
				// 只回"有没有"，值本体绝不出接口。
				"auth": map[string]any{
					"mode": func() string {
						if c.SMS.Haozhuma.Provider == "ecode" {
							return "token"
						}
						return haozhumaAuthMode(c.SMS.Haozhuma.User, c.SMS.Haozhuma.Token)
					}(),
					"user":      maskCredential(c.SMS.Haozhuma.User),
					"has_pass":  c.SMS.Haozhuma.Pass != "",
					"has_token": c.SMS.Haozhuma.Token != "",
				},
				// H5 会话（P1 增强）：同样只回"有没有/是否失效"，值本体
				// （PHPSESSID）绝不出接口。来源优先级：运行时 client 状态
				// （含 last_seen/失效判定）> 配置文件（未启动 client 时
				// 只知道配没配）。
				"h5": h.h5SessionEcho(c.SMS.Haozhuma.H5Session),
			},
		},
		AutoEnroll:             h.autoenrollEcho(c.AutoEnroll),
		Retention:              map[string]int{"days": c.RetentionDays, "rows": c.RetentionRows},
		ResponseHistory:        h.currentResponseHistoryPolicy(),
		ResponseHistoryStorage: h.responseHistoryStorage(),
		MaxRequestBody: map[string]int{
			"mb":         c.MaxRequestBodyMB,
			"min_mb":     minWebRequestBodyBytes / 1_000_000,
			"max_mb":     maxWebRequestBodyBytes / 1_000_000,
			"default_mb": defaultMaxRequestBodyBytes / 1_000_000,
		},
	}
	writeJSON(w, 200, resp)
}

// haozhumaAuthMode 凭据形态：userpass（有账密，login 换 token，可自动重登）
// / token（只有 token）/ none（都没配）。
func haozhumaAuthMode(user, token string) string {
	if user != "" {
		return "userpass"
	}
	if token != "" {
		return "token"
	}
	return "none"
}

// maskCredential 凭据脱敏回显：不足 5 位全打码；否则前 2 后 2 中间 ***。
func maskCredential(s string) string {
	if s == "" {
		return ""
	}
	rs := []rune(s)
	if len(rs) < 5 {
		return strings.Repeat("*", len(rs))
	}
	return string(rs[:2]) + "***" + string(rs[len(rs)-2:])
}

// h5SessionEcho returns status and persistence metadata, never the credential.
func (h *Handler) h5SessionEcho(_ string) map[string]any {
	echo := map[string]any{"has": false, "configured": false, "storage": "memory", "persisted": false, "auth_mode": "web_token"}
	if c := h.H5Client(); c != nil {
		info := c.Info()
		echo["has"] = info.Has
		echo["configured"] = info.Has
		echo["expired"] = info.Expired
		echo["storage"] = info.Storage
		echo["persisted"] = info.Persisted
		if info.StorageError != "" {
			echo["storage_error"] = info.StorageError
		}
		if !info.LastSeen.IsZero() {
			echo["last_seen"] = info.LastSeen.Format(time.RFC3339)
		}
		if info.LastError != "" {
			echo["last_error"] = info.LastError
		}
	}
	return echo
}

// autoenrollEcho 任务控制参数回显：配置文件显式值优先；没配的字段用
// AutoEnroller 当前生效值（含环境变量/默认值）兜底，前端表单永远有初值。
func (h *Handler) autoenrollEcho(file struct {
	MinBalance       *float64 `json:"min_balance"`
	ConsecutiveFails *int     `json:"consecutive_fails"`
	RetryDelaySecs   *int     `json:"retry_delay_seconds"`
}) map[string]any {
	mb, cf := defaultMinBalance, defaultConsecutiveFails
	if h.cfg.AutoEnroll != nil {
		mb, cf = h.cfg.AutoEnroll.Limits()
	}
	rd := 5
	if h.cfg.AutoEnroll != nil {
		if d := h.cfg.AutoEnroll.RetryDelay(); d > 0 {
			rd = int(d.Seconds())
		}
	}
	out := map[string]any{"min_balance": mb, "consecutive_fails": cf, "retry_delay_seconds": rd}
	if file.MinBalance != nil {
		out["min_balance"] = *file.MinBalance
	}
	if file.ConsecutiveFails != nil {
		out["consecutive_fails"] = *file.ConsecutiveFails
	}
	if file.RetryDelaySecs != nil {
		out["retry_delay_seconds"] = *file.RetryDelaySecs
	}
	return out
}

// featuresPatch / billingPatch 是 POST /admin/config 的可选字段组。
// 指针类型区分"未提供"与"显式 false/0"：老前端只发 schedule 时两者为 nil，
// 落盘与运行时都不碰 features/billing。
type featuresPatch struct {
	SanitizeBlacklistFingerprints *bool `json:"sanitize_blacklist_fingerprints"`
	Passthrough                   *bool `json:"passthrough"`
	CodexCompat                   *bool `json:"codex_compat"`
	DSHCompat                     *bool `json:"dsh_compat"`
	ResponsesAPI                  *bool `json:"responses_api"`
	AnthropicAPI                  *bool `json:"anthropic_api"`
	AnthropicStrictDowngrade      *bool `json:"anthropic_strict_downgrade"`
}

type billingPatch struct {
	InputCreditsPer1KTokens       *float64 `json:"input_credits_per_1k_tokens"`
	OutputCreditsPer1KTokens      *float64 `json:"output_credits_per_1k_tokens"`
	CachedInputCreditsPer1KTokens *float64 `json:"cached_input_credits_per_1k_tokens"`
}

// upstreamPatch 上游超时的可选字段组（WebUI「上游超时」卡片）。
// 三个值都是秒；语义与 config.json 的 upstream 节一致：
//   - timeout_seconds：非流式请求整请求上限（含控制面），默认 120；
//   - stream_timeout_seconds：流式总时长上限，0 = 不限（默认）；
//   - stream_idle_seconds：流式空闲上限，默认 120；-1 = 关闭检查。
type upstreamPatch struct {
	TimeoutSeconds       *int `json:"timeout_seconds"`
	StreamTimeoutSeconds *int `json:"stream_timeout_seconds"`
	StreamIdleSeconds    *int `json:"stream_idle_seconds"`
}

// smsPatch 豪猪接码设置的可选字段组（WebUI「自动加号」页）。凭据字段
// （user/pass/token）走"验证通过才落盘 + ReplaceClient"链路（见
// saveAdminConfig 内的处理），取号字段（sid/author/uid/uids/isp）直接热改。
type smsPatch struct {
	Haozhuma struct {
		Sid    *string   `json:"sid"`
		Author *string   `json:"author"`
		UID    *string   `json:"uid"`
		UIDs   *[]string `json:"uids"`
		ISP    *string   `json:"isp"`
		User   *string   `json:"user"`
		Pass   *string   `json:"pass"`
		Token  *string   `json:"token"`
		// provider=ecode 系（E码云/D1）取号参数。nil = 不改。
		Provider      *string `json:"provider"`
		Profile       *string `json:"profile"`
		EcodeBase     *string `json:"ecode_base"`
		EcodeKeyword  *string `json:"ecode_keyword"`
		EcodeCardType *string `json:"ecode_card_type"`
		EcodeProvince *string `json:"ecode_province"`
		// Mode 双平台选择模式（前端热切换）：auto/haozhuma/ecode/both。
		// 独立于 provider——provider 定主客户端构建形态，mode 定运行时
		// 取号路由。nil = 不改。
		Mode *string `json:"mode"`
		// Fallback 兜底平台（E码云系）API token。nil = 不改；""= 清空
		//（摘掉兜底）。非空时验证通过才落盘（与主凭据同链路）。
		Fallback         *string `json:"fallback"`
		FallbackBase     *string `json:"fallback_base"`
		FallbackCardType *string `json:"fallback_card_type"`
		FallbackProvince *string `json:"fallback_province"`
		FallbackEnabled  *bool   `json:"fallback_enabled"`
	} `json:"haozhuma"`
}

// autoEnrollPatch 自动加号任务控制参数（WebUI「高级设置」）。
type autoEnrollPatch struct {
	MinBalance       *float64 `json:"min_balance"`
	ConsecutiveFails *int     `json:"consecutive_fails"`
	RetryDelaySecs   *int     `json:"retry_delay_seconds"`
}

// haozhumaUIDPattern 对接码格式：项目数字 ID - 字母数字（豪猪后台实测，
// 如 52283-WW9L2J4WOL）。
var haozhumaUIDPattern = regexp.MustCompile(`^[0-9]+-[A-Za-z0-9]+$`)

// validISPList 校验豪猪官方现行运营商值，空串表示不限。
func validISPList(s string) bool {
	_, err := haozhuma.NormalizeISP(s)
	return err == nil
}

// haozhumaAuthPatchPresent 请求是否带了鉴权字段（user/pass/token 任一）。
// 鉴权字段走独立的"验证→构建→替换"链路，与取号字段分开处理。
func (h *Handler) haozhumaAuthPatchPresent(p *smsPatch) bool {
	return p != nil && (p.Haozhuma.User != nil || p.Haozhuma.Pass != nil || p.Haozhuma.Token != nil)
}

// retentionPatch 请求日志保留策略（WebUI「日志保留」卡片）。
// 指针区分"未提供"与"显式 0"：days=0 或 rows=0 表示对应条件不限。
type retentionPatch struct {
	Days *int `json:"days"`
	Rows *int `json:"rows"`
}

// maxRequestBodyPatch 请求体大小上限（WebUI「请求体大小限制」卡片）。
// mb 单位是 MB；nil = 未提供（保留 config.json 现值）。指针类型与
// retentionPatch 同理，区分"未提供"与"显式 0"（0 非法，校验里拒绝）。
type maxRequestBodyPatch struct {
	MB        *int `json:"mb"`
	LegacyMiB *int `json:"mib"`
}

func (h *Handler) saveAdminConfig(w http.ResponseWriter, r *http.Request) {
	h.configMu.Lock()
	defer h.configMu.Unlock()
	var req struct {
		// CheckinHours / KeepaliveHours 历史上必填（整体替换）。2026-10 起改
		// 指针语义：nil = 未提供（保留 config.json 现值）——否则任何局部
		// PATCH（如 sms.haozhuma.mode 热切换）都会被小时校验 400 挡掉。
		// 老前端带这两字段时行为不变（仍整体替换）。
		CheckinHours   *[]int `json:"checkin_hours"`
		KeepaliveHours *[]int `json:"keepalive_hours"`
		// Schedule 完整排程补丁（五类任务时点 + 开关）。指针语义：nil = 未提供
		// （保留 config.json 现值），给出数组 = 整体替换该时点集。
		TravelHours           *[]int                `json:"travel_hours"`
		ActivityHours         *[]int                `json:"activity_hours"`
		BlackcatHours         *[]int                `json:"blackcat_hours"`
		CheckinEnabled        *bool                 `json:"checkin_enabled"`
		TravelEnabled         *bool                 `json:"travel_enabled"`
		ActivityEnabled       *bool                 `json:"activity_enabled"`
		KeepaliveEnabled      *bool                 `json:"keepalive_enabled"`
		BlackcatEnabled       *bool                 `json:"blackcat_enabled"`
		AutoenrollGrowthTasks *bool                 `json:"autoenroll_growth_tasks"`
		Features              *featuresPatch        `json:"features"`
		Billing               *billingPatch         `json:"billing"`
		Upstream              *upstreamPatch        `json:"upstream"`
		SMS                   *smsPatch             `json:"sms"`
		AutoEnrollCfg         *autoEnrollPatch      `json:"autoenroll"`
		Retention             *retentionPatch       `json:"request_log_retention"`
		ResponseHistory       *responseHistoryPatch `json:"response_history"`
		MaxRequestBody        *maxRequestBodyPatch  `json:"max_request_body"`
		GrowthConcurrency     *int                  `json:"growth_concurrency"`
	}
	if json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&req) != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid JSON"})
		return
	}
	if req.GrowthConcurrency != nil {
		if err := growthlimit.Validate(*req.GrowthConcurrency); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
	}

	if h.legacyPromptMigrated() && req.Features != nil && (req.Features.CodexCompat != nil || req.Features.DSHCompat != nil) {
		writeJSON(w, 400, map[string]string{"error": "Codex/DSH 兼容配置已迁移，请在系统提示词规则中修改", "code": "prompt_compat_migrated"})
		return
	}
	var historyPolicy responsehistory.Policy
	if req.ResponseHistory != nil {
		historyPolicy = req.ResponseHistory.apply(h.currentResponseHistoryPolicy())
		if err := historyPolicy.Validate(); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
	}
	// 旧前端的 mib 作为键名别名保留，数值统一按 MB 解释。
	if req.MaxRequestBody != nil && req.MaxRequestBody.MB == nil {
		req.MaxRequestBody.MB = req.MaxRequestBody.LegacyMiB
	}
	// 排程时点校验（PATCH 语义）：显式提供的数组才校验/去重；未提供
	// （nil）跳过——前端热切换单一字段（如 sms.haozhuma.mode）时不会带
	// schedule 节，老逻辑 nil 会被 normalizeScheduleHours 判 false 直接
	// 400，把不相关的单字段补丁全挡掉。nil 时保持 nil（下游落盘/排程
	// 均按"未提供 = 保留现值"处理）。
	var checkinHours, keepaliveHours []int
	if req.CheckinHours != nil {
		var ok bool
		checkinHours, ok = normalizeScheduleHours(*req.CheckinHours)
		if !ok {
			writeJSON(w, 400, map[string]string{"error": "checkin_hours 每项需为 0-23 的整数小时"})
			return
		}
	}
	if req.KeepaliveHours != nil {
		var ok bool
		keepaliveHours, ok = normalizeScheduleHours(*req.KeepaliveHours)
		if !ok {
			writeJSON(w, 400, map[string]string{"error": "keepalive_hours 每项需为 0-23 的整数小时"})
			return
		}
	}
	for _, pair := range []struct {
		hours *[]int
		name  string
	}{
		{req.TravelHours, "travel_hours"},
		{req.ActivityHours, "activity_hours"},
		{req.BlackcatHours, "blackcat_hours"},
	} {
		if pair.hours == nil {
			continue
		}
		for _, h := range *pair.hours {
			if h < 0 || h > 23 {
				writeJSON(w, 400, map[string]string{"error": pair.name + " 的小时必须在 0-23 之间"})
				return
			}
		}
	}
	// 费率只接受非负有限值：负数/Inf/NaN 会污染积分估算与请求日志聚合。
	if req.Billing != nil {
		for _, v := range []*float64{req.Billing.InputCreditsPer1KTokens, req.Billing.OutputCreditsPer1KTokens, req.Billing.CachedInputCreditsPer1KTokens} {
			if v != nil && (*v < 0 || math.IsInf(*v, 0) || math.IsNaN(*v)) {
				writeJSON(w, 400, map[string]string{"error": "billing 费率必须是非负数值"})
				return
			}
		}
	}
	// 上游超时校验：三个值都是秒。
	// timeout_seconds：非流式整请求上限，必须为正（0 会让请求永远挂住）。
	// stream_timeout_seconds：流式总时长，0 = 不限（默认）。
	// stream_idle_seconds：流式空闲，0 = 关闭检查（落盘翻译回 -1）。
	if req.Upstream != nil {
		for _, pair := range []struct {
			v   *int
			ok  func(int) bool
			msg string
		}{
			{req.Upstream.TimeoutSeconds, func(v int) bool { return v >= 10 && v <= 3600 }, "timeout_seconds 需在 10-3600 秒之间"},
			{req.Upstream.StreamTimeoutSeconds, func(v int) bool { return v == 0 || (v >= 30 && v <= 86400) }, "stream_timeout_seconds 需为 0（不限）或 30-86400 秒"},
			{req.Upstream.StreamIdleSeconds, func(v int) bool { return v == 0 || (v >= 10 && v <= 3600) }, "stream_idle_seconds 需为 0（关闭）或 10-3600 秒"},
		} {
			if pair.v != nil && !pair.ok(*pair.v) {
				writeJSON(w, 400, map[string]string{"error": pair.msg})
				return
			}
		}
	}
	// 豪猪项目 ID：非空时必须是纯数字（豪猪 sid 是数字串，如 52283）。
	// 允许显式清空？不允许——清空等于关闭自动加号却让 UI 看起来还能用，
	// 那属于部署级变更，改配置文件。
	if req.SMS != nil && req.SMS.Haozhuma.Sid != nil {
		sid := strings.TrimSpace(*req.SMS.Haozhuma.Sid)
		if sid == "" {
			writeJSON(w, 400, map[string]string{"error": "豪猪项目 ID 不能为空（关闭自动加号请改配置文件）"})
			return
		}
		for _, r := range sid {
			if r < '0' || r > '9' {
				writeJSON(w, 400, map[string]string{"error": "豪猪项目 ID 必须是数字（如 52283）"})
				return
			}
		}
	}
	// 对接码：空（= 平台自动分配）或「项目ID-字母数字」格式（豪猪后台
	// 实测格式，如 52283-WW9L2J4WOL）。
	if req.SMS != nil && req.SMS.Haozhuma.UID != nil {
		uid := strings.TrimSpace(*req.SMS.Haozhuma.UID)
		if uid != "" && !haozhumaUIDPattern.MatchString(uid) {
			writeJSON(w, 400, map[string]string{"error": "对接码格式形如 52283-WW9L2J4WOL（留空 = 平台自动分配）"})
			return
		}
	}
	// 轮换池：逐项校验格式（空项静默丢弃）。
	if req.SMS != nil && req.SMS.Haozhuma.UIDs != nil {
		for _, u := range *req.SMS.Haozhuma.UIDs {
			u = strings.TrimSpace(u)
			if u != "" && !haozhumaUIDPattern.MatchString(u) {
				writeJSON(w, 400, map[string]string{"error": "对接码池里的 " + u + " 格式形如 52283-WW9L2J4WOL"})
				return
			}
		}
	}
	// 运营商优先级使用官方现行代码；旧存量值由读取路径兼容。
	if req.SMS != nil && req.SMS.Haozhuma.ISP != nil {
		isp := strings.TrimSpace(*req.SMS.Haozhuma.ISP)
		if isp != "" && !validISPList(isp) {
			writeJSON(w, 400, map[string]string{"error": "运营商只能是 1（移动）/5（联通）/9（电信）/14（广电）/16（虚拟运营商）的逗号组合，不可重复"})
			return
		}
	}
	// 任务控制参数（autoenroll 节）。
	if req.AutoEnrollCfg != nil {
		for _, pair := range []struct {
			v   any
			ok  bool
			msg string
		}{
			{req.AutoEnrollCfg.MinBalance, req.AutoEnrollCfg.MinBalance == nil ||
				(*req.AutoEnrollCfg.MinBalance >= 0 && *req.AutoEnrollCfg.MinBalance <= 1000 &&
					!math.IsInf(*req.AutoEnrollCfg.MinBalance, 0) && !math.IsNaN(*req.AutoEnrollCfg.MinBalance)),
				"余额保护阈值需在 0-1000 元之间（0 = 关闭保护）"},
			{req.AutoEnrollCfg.ConsecutiveFails, req.AutoEnrollCfg.ConsecutiveFails == nil ||
				(*req.AutoEnrollCfg.ConsecutiveFails >= 1 && *req.AutoEnrollCfg.ConsecutiveFails <= 100),
				"连续失败熔断阈值需在 1-100 之间"},
			{req.AutoEnrollCfg.RetryDelaySecs, req.AutoEnrollCfg.RetryDelaySecs == nil ||
				(*req.AutoEnrollCfg.RetryDelaySecs >= 1 && *req.AutoEnrollCfg.RetryDelaySecs <= 60),
				"尝试间隔需在 1-60 秒之间"},
		} {
			if !pair.ok {
				writeJSON(w, 400, map[string]string{"error": pair.msg})
				return
			}
		}
	}
	// 鉴权字段（user/pass/token）的运行态保护：任务运行中换客户端会让
	// 在途号码的收码/释放打到新 token 上。校验+构建新客户端在落盘段做
	//（需要读 config.json 现值），这里先挡运行态。
	if req.SMS != nil && (supplierPatchPresent(req.SMS) || fetchPatchPresent(req.SMS)) && h.cfg.AutoEnroll != nil && h.cfg.AutoEnroll.Status().Running {
		writeJSON(w, http.StatusConflict, map[string]string{"error": ErrBusyAuth.Error()})
		return
	}
	// 请求日志保留策略：天数 1-3650（10 年封顶），条数 100-1,000,000。
	// 0 合法（= 该条件不限）；负数无意义直接拒。双零 = 回到旧默认 1 万条
	//（metricsstore.Retention 的兜底语义），不需要在这里特判。
	if req.Retention != nil {
		for _, pair := range []struct {
			v   *int
			ok  func(int) bool
			msg string
		}{
			{req.Retention.Days, func(v int) bool { return v == 0 || (v >= 1 && v <= 3650) }, "retention days 需为 0（不限）或 1-3650 天"},
			{req.Retention.Rows, func(v int) bool { return v == 0 || (v >= 100 && v <= 1000000) }, "retention rows 需为 0（不限）或 100-1000000 条"},
		} {
			if pair.v != nil && !pair.ok(*pair.v) {
				writeJSON(w, 400, map[string]string{"error": pair.msg})
				return
			}
		}
	}
	// 请求体大小上限（MB）：1-128。请求体会全量读进内存做一次 JSON 解码，
	// 无界上限等于自拒式内存耗尽，所以必须封顶；下限 1 MB 保证带图请求
	// 的正常形态。0/负数/超范围一律拒绝（0 不是"不限"）。
	if req.MaxRequestBody != nil && req.MaxRequestBody.MB != nil {
		mb := *req.MaxRequestBody.MB
		if mb < minWebRequestBodyBytes/1_000_000 || mb > maxWebRequestBodyBytes/1_000_000 {
			writeJSON(w, 400, map[string]string{"error": "请求体大小限制需在 1-128 MB 之间"})
			return
		}
	}
	raw, err := os.ReadFile(h.cfg.ConfigPath)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	var doc map[string]any
	if json.Unmarshal(raw, &doc) != nil {
		writeJSON(w, 500, map[string]string{"error": "invalid config"})
		return
	}
	// schedule 增量合并：只覆盖请求里显式给出的子字段，其余保留 config.json
	// 现值（老版前端只发 checkin/keepalive 两项时，travel_hours 等不被抹掉）。
	schedule, _ := doc["schedule"].(map[string]any)
	if schedule == nil {
		schedule = map[string]any{}
	}
	// 老字段：checkin/keepalive。历史语义是必填整体替换；PATCH 放宽后
	// nil = 未提供 → 保留 config.json 现值（不再清空）。
	if checkinHours != nil {
		schedule["checkin_hours"] = checkinHours
	}
	if keepaliveHours != nil {
		schedule["keepalive_hours"] = keepaliveHours
	}
	// 新字段：显式给出的才写；bool 开关同样指针判空。
	if req.TravelHours != nil {
		schedule["travel_hours"] = *req.TravelHours
	}
	if req.ActivityHours != nil {
		schedule["activity_hours"] = *req.ActivityHours
	}
	if req.BlackcatHours != nil {
		schedule["blackcat_hours"] = *req.BlackcatHours
	}
	if req.CheckinEnabled != nil {
		schedule["checkin_enabled"] = *req.CheckinEnabled
	}
	if req.TravelEnabled != nil {
		schedule["travel_enabled"] = *req.TravelEnabled
	}
	if req.ActivityEnabled != nil {
		schedule["activity_enabled"] = *req.ActivityEnabled
	}
	if req.KeepaliveEnabled != nil {
		schedule["keepalive_enabled"] = *req.KeepaliveEnabled
	}
	if req.BlackcatEnabled != nil {
		schedule["blackcat_enabled"] = *req.BlackcatEnabled
	}
	if req.AutoenrollGrowthTasks != nil {
		schedule["autoenroll_growth_tasks"] = *req.AutoenrollGrowthTasks
	}
	doc["schedule"] = schedule

	// —— 落盘：只覆盖请求里显式给出的子字段，其余保留原值 ——
	if req.Features != nil {
		features, _ := doc["features"].(map[string]any)
		if features == nil {
			features = map[string]any{}
		}
		if req.Features.SanitizeBlacklistFingerprints != nil {
			features["sanitize_blacklist_fingerprints"] = *req.Features.SanitizeBlacklistFingerprints
		}
		if req.Features.Passthrough != nil {
			features["passthrough"] = *req.Features.Passthrough
		}
		if req.Features.CodexCompat != nil {
			features["codex_compat"] = *req.Features.CodexCompat
		}
		if req.Features.DSHCompat != nil {
			features["dsh_compat"] = *req.Features.DSHCompat
		}
		if req.Features.ResponsesAPI != nil {
			features["responses_api"] = *req.Features.ResponsesAPI
		}
		if req.Features.AnthropicAPI != nil {
			features["anthropic_api"] = *req.Features.AnthropicAPI
		}
		if req.Features.AnthropicStrictDowngrade != nil {
			features["anthropic_strict_downgrade"] = *req.Features.AnthropicStrictDowngrade
		}
		doc["features"] = features
	}
	if req.Billing != nil {
		billing, _ := doc["billing"].(map[string]any)
		if billing == nil {
			billing = map[string]any{}
		}
		if req.Billing.InputCreditsPer1KTokens != nil {
			billing["input_credits_per_1k_tokens"] = *req.Billing.InputCreditsPer1KTokens
		}
		if req.Billing.OutputCreditsPer1KTokens != nil {
			billing["output_credits_per_1k_tokens"] = *req.Billing.OutputCreditsPer1KTokens
		}
		if req.Billing.CachedInputCreditsPer1KTokens != nil {
			billing["cached_input_credits_per_1k_tokens"] = *req.Billing.CachedInputCreditsPer1KTokens
		}
		doc["billing"] = billing
	}
	if req.Upstream != nil {
		ups, _ := doc["upstream"].(map[string]any)
		if ups == nil {
			ups = map[string]any{}
		}
		if req.Upstream.TimeoutSeconds != nil {
			ups["timeout_seconds"] = *req.Upstream.TimeoutSeconds
		}
		if req.Upstream.StreamTimeoutSeconds != nil {
			ups["stream_timeout_seconds"] = *req.Upstream.StreamTimeoutSeconds
		}
		if req.Upstream.StreamIdleSeconds != nil {
			// WebUI 用 0 表示"关闭检查"；config 语义是 -1。翻译落盘，
			// GET 时再翻译回来（前端永远只见 0）。
			idle := *req.Upstream.StreamIdleSeconds
			if idle == 0 {
				idle = -1
			}
			ups["stream_idle_seconds"] = idle
		}
		doc["upstream"] = ups
	}
	// 豪猪补丁落盘：sid/author/uid/isp 直接合并；鉴权字段（user/pass/token）
	// 先验证再落盘（见下方 authPatch 分支）。
	if req.SMS != nil {
		normalizeSMSDoc(doc)
		sms, _ := doc["sms"].(map[string]any)
		if sms == nil {
			sms = map[string]any{}
		}
		hz, _ := sms["haozhuma"].(map[string]any)
		if hz == nil {
			hz = map[string]any{}
		}
		if req.SMS.Haozhuma.Sid != nil {
			hz["sid"] = strings.TrimSpace(*req.SMS.Haozhuma.Sid)
		}
		if req.SMS.Haozhuma.Author != nil {
			hz["author"] = strings.TrimSpace(*req.SMS.Haozhuma.Author)
		}
		if req.SMS.Haozhuma.UID != nil {
			hz["uid"] = strings.TrimSpace(*req.SMS.Haozhuma.UID)
		}
		if req.SMS.Haozhuma.UIDs != nil {
			clean := []string{}
			for _, u := range *req.SMS.Haozhuma.UIDs {
				if u = strings.TrimSpace(u); u != "" {
					clean = append(clean, u)
				}
			}
			if len(clean) == 0 {
				clean = []string{} // 显式空数组也要落（= 清空池），保持 JSON [] 而非 null
			}
			hz["uids"] = clean
		}
		if req.SMS.Haozhuma.ISP != nil {
			hz["isp"] = strings.TrimSpace(*req.SMS.Haozhuma.ISP)
		}
		// E码云系（provider=ecode）取号参数：基址/卡类型/归属地。
		if req.SMS.Haozhuma.EcodeKeyword != nil {
			hz["ecode_keyword"] = strings.TrimSpace(*req.SMS.Haozhuma.EcodeKeyword)
		}
		if req.SMS.Haozhuma.EcodeBase != nil {
			hz["ecode_base"] = strings.TrimSpace(*req.SMS.Haozhuma.EcodeBase)
		}
		if req.SMS.Haozhuma.EcodeCardType != nil {
			hz["ecode_card_type"] = strings.TrimSpace(*req.SMS.Haozhuma.EcodeCardType)
		}
		if req.SMS.Haozhuma.EcodeProvince != nil {
			hz["ecode_province"] = strings.TrimSpace(*req.SMS.Haozhuma.EcodeProvince)
		}
		if req.SMS.Haozhuma.Provider != nil {
			hz["provider"] = strings.TrimSpace(*req.SMS.Haozhuma.Provider)
		}
		// 双平台模式/兜底平台参数（热切换与 E码云兜底配置）。
		if req.SMS.Haozhuma.Mode != nil {
			m := strings.TrimSpace(*req.SMS.Haozhuma.Mode)
			switch m {
			case "", "auto", "haozhuma", "ecode", "both":
				hz["mode"] = m
			default:
				writeJSON(w, 400, map[string]string{"error": "mode 只能是 auto/haozhuma/ecode/both"})
				return
			}
		}
		if req.SMS.Haozhuma.Fallback != nil {
			hz["fallback"] = strings.TrimSpace(*req.SMS.Haozhuma.Fallback)
		}
		if req.SMS.Haozhuma.FallbackBase != nil {
			hz["fallback_base"] = strings.TrimSpace(*req.SMS.Haozhuma.FallbackBase)
		}
		if req.SMS.Haozhuma.FallbackCardType != nil {
			hz["fallback_card_type"] = strings.TrimSpace(*req.SMS.Haozhuma.FallbackCardType)
		}
		if req.SMS.Haozhuma.FallbackProvince != nil {
			hz["fallback_province"] = strings.TrimSpace(*req.SMS.Haozhuma.FallbackProvince)
		}
		if len(hz) > 0 {
			sms["haozhuma"] = hz
			doc["sms"] = sms
		}
	}
	// 鉴权补丁：未提供的字段沿用 config.json 现值，拼出完整凭据后构建
	// 新客户端并真调一次（login 或 getSummary）。验证通过才落盘 + 热替换；
	// 失败原样报错、什么都不动——绝不把一个坏 token 存进配置把运行中的
	// 自动加号搞挂。
	var haozhumaNewClient *haozhuma.Client
	mergeSMSCredentials(doc, req.SMS)
	if supplierPatchPresent(req.SMS) {
		settings := smsSettingsFromDoc(doc)
		if req.SMS.Haozhuma.Profile != nil {
			name := *req.SMS.Haozhuma.Profile
			if name != "haozhuma" && name != "ecode" {
				writeJSON(w, 400, map[string]string{"error": "未知接码平台"})
				return
			}
			settings = profileSettings(settings, name)
		}
		if req.SMS.Haozhuma.FallbackEnabled != nil && !*req.SMS.Haozhuma.FallbackEnabled && req.SMS.Haozhuma.Fallback != nil && strings.TrimSpace(*req.SMS.Haozhuma.Fallback) != "" {
			writeJSON(w, 400, map[string]string{"error": "请分开保存 E码云新凭据和停用兜底操作"})
			return
		}
		if req.SMS.Haozhuma.FallbackEnabled != nil && *req.SMS.Haozhuma.FallbackEnabled && settings.Fallback == "" {
			writeJSON(w, 400, map[string]string{"error": "请先保存 E码云凭据，再启用兜底"})
			return
		}
		var previous *haozhuma.Client
		if h.cfg.AutoEnroll != nil {
			previous = h.cfg.AutoEnroll.CurrentSMSClient()
		}
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		client, err := haozhuma.Build(ctx, settings, haozhumaBase, previous, true)
		cancel()
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": "接码配置验证失败，未保存：" + err.Error()})
			return
		}
		haozhumaNewClient = client
	}
	// 任务控制参数（autoenroll 节）：增量合并，只写显式提供的字段。
	if req.AutoEnrollCfg != nil {
		ae, _ := doc["autoenroll"].(map[string]any)
		if ae == nil {
			ae = map[string]any{}
		}
		if req.AutoEnrollCfg.MinBalance != nil {
			ae["min_balance"] = *req.AutoEnrollCfg.MinBalance
		}
		if req.AutoEnrollCfg.ConsecutiveFails != nil {
			ae["consecutive_fails"] = *req.AutoEnrollCfg.ConsecutiveFails
		}
		if req.AutoEnrollCfg.RetryDelaySecs != nil {
			ae["retry_delay_seconds"] = *req.AutoEnrollCfg.RetryDelaySecs
		}
		if len(ae) > 0 {
			doc["autoenroll"] = ae
		}
	}
	if req.Retention != nil && (req.Retention.Days != nil || req.Retention.Rows != nil) {
		// 未显式给出的字段沿用文件当前值（增量补丁语义，与 features 一致）。
		cur := struct {
			Days int `json:"request_log_retention_days"`
			Rows int `json:"request_log_retention_rows"`
		}{}
		_ = json.Unmarshal(raw, &cur)
		days, rows := cur.Days, cur.Rows
		if req.Retention.Days != nil {
			days = *req.Retention.Days
		}
		if req.Retention.Rows != nil {
			rows = *req.Retention.Rows
		}
		doc["request_log_retention_days"] = days
		doc["request_log_retention_rows"] = rows
	}
	// 请求体大小上限：config.json 里是平级的 max_request_body_mb。
	if req.MaxRequestBody != nil && req.MaxRequestBody.MB != nil {
		doc["max_request_body_mb"] = *req.MaxRequestBody.MB
		delete(doc, "max_request_body_mib")
	}

	if req.ResponseHistory != nil {
		doc["response_history"] = historyPolicy
	}
	if req.GrowthConcurrency != nil {
		doc["growth_concurrency"] = *req.GrowthConcurrency
	}
	out, _ := json.MarshalIndent(doc, "", "  ")
	persistAttempted := false
	persistSMS := func() error {
		persistAttempted = true
		return writeFileAtomic(h.cfg.ConfigPath, append(out, '\n'), 0600)
	}
	var saveErr error
	fetchApplied := false
	if h.cfg.AutoEnroll != nil && req.SMS != nil && (haozhumaNewClient != nil || req.SMS.Haozhuma.Mode != nil) {
		saveErr = h.cfg.AutoEnroll.ApplySMSUpdate(haozhumaNewClient, req.SMS.Haozhuma.Mode, persistSMS)
	} else if h.cfg.AutoEnroll != nil && fetchPatchPresent(req.SMS) {
		saveErr = h.cfg.AutoEnroll.applyFetchConfig(smsSettingsFromDoc(doc), persistSMS)
		fetchApplied = saveErr == nil
	} else {
		if req.SMS != nil && req.SMS.Haozhuma.Mode != nil {
			settings := smsSettingsFromDoc(doc)
			if err := settings.Validate(); err != nil {
				writeJSON(w, 400, map[string]string{"error": err.Error()})
				return
			}
			mode := *req.SMS.Haozhuma.Mode
			if mode == "ecode" && settings.Provider != "ecode" && settings.Fallback == "" ||
				mode == "both" && (settings.Provider == "ecode" || settings.Fallback == "") ||
				mode == "haozhuma" && settings.Provider == "ecode" {
				writeJSON(w, 400, map[string]string{"error": "所选模式的接码平台尚未配置"})
				return
			}
		}
		saveErr = persistSMS()
	}
	if saveErr != nil {
		status := http.StatusBadRequest
		if persistAttempted {
			status = http.StatusInternalServerError
		}
		if errors.Is(saveErr, ErrBusyAuth) {
			status = http.StatusConflict
		}
		writeJSON(w, status, map[string]string{"error": saveErr.Error()})
		return
	}
	var uidSyncErrors []string
	if req.SMS != nil && req.SMS.Haozhuma.UIDs != nil && h.H5Client() != nil {
		var oldDoc map[string]any
		_ = json.Unmarshal(raw, &oldDoc)
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		uidSyncErrors = h.syncUIDSelection(ctx, smsSettingsFromDoc(oldDoc).UIDs, smsSettingsFromDoc(doc).UIDs)
		cancel()
	}
	restartRequired := h.cfg.UpdateSchedule == nil
	// 完整排程热更新：新字段（travel/activity/blackcat/开关）齐备时走
	// ReconfigureSchedule 即时生效；老调用只给 checkin/keepalive 时退回
	// UpdateSchedule 语义（其余排程维持启动配置）。
	if h.cfg.ReconfigureSchedule != nil {
		// 基准 = 落盘后的 schedule（已合并），从中读出最终值。
		var merged struct {
			TravelHours      []int `json:"travel_hours"`
			ActivityHours    []int `json:"activity_hours"`
			BlackcatHours    []int `json:"blackcat_hours"`
			CheckinEnabled   *bool `json:"checkin_enabled"`
			TravelEnabled    *bool `json:"travel_enabled"`
			ActivityEnabled  *bool `json:"activity_enabled"`
			KeepaliveEnabled *bool `json:"keepalive_enabled"`
			BlackcatEnabled  *bool `json:"blackcat_enabled"`
		}
		_ = json.Unmarshal(out, &merged)
		checkinOn, travelOn, activityOn, keepaliveOn, blackcatOn := true, true, true, true, true
		if merged.CheckinEnabled != nil {
			checkinOn = *merged.CheckinEnabled
		}
		if merged.TravelEnabled != nil {
			travelOn = *merged.TravelEnabled
		}
		if merged.ActivityEnabled != nil {
			activityOn = *merged.ActivityEnabled
		}
		if merged.KeepaliveEnabled != nil {
			keepaliveOn = *merged.KeepaliveEnabled
		}
		if merged.BlackcatEnabled != nil {
			blackcatOn = *merged.BlackcatEnabled
		}
		h.cfg.ReconfigureSchedule(checkinHours, merged.TravelHours, merged.ActivityHours,
			keepaliveHours, merged.BlackcatHours,
			!checkinOn, !travelOn, !activityOn, !keepaliveOn, !blackcatOn)
		restartRequired = false
	} else if h.cfg.UpdateSchedule != nil {
		h.cfg.UpdateSchedule(checkinHours, keepaliveHours)
	}
	// —— 运行时生效：开关与费率即时更新，不需要重启 ——
	updated := h.applyRuntimeFeatures(req.Features, req.Billing)
	if len(uidSyncErrors) > 0 {
		updated["uid_sync_errors"] = uidSyncErrors
	}
	if h.cfg.ReconfigureSchedule != nil {
		updated["schedule"] = schedule
	}
	h.applyRuntimeUpstreamTimeouts(req.Upstream, updated)
	if req.SMS != nil && req.SMS.Haozhuma.Sid != nil {
		sid := strings.TrimSpace(*req.SMS.Haozhuma.Sid)
		if fetchApplied || haozhumaNewClient != nil {
			updated["haozhuma_sid"] = sid
		} else if h.cfg.SetHaozhumaSid != nil {
			h.cfg.SetHaozhumaSid(sid)
			updated["haozhuma_sid"] = sid
		} else {
			// 已落盘但没注入回调（老部署/测试）：重启后生效，如实告知。
			updated["haozhuma_sid"] = sid
			updated["haozhuma_sid_restart_required"] = true
		}
	}
	// 取号策略热改：author/uid/uids/isp。任一显式提供就整体推一次
	//（UpdateFetchOptions 是幂等赋值，未变的字段推现值无害）。
	if req.SMS != nil && (req.SMS.Haozhuma.Author != nil || req.SMS.Haozhuma.UID != nil ||
		req.SMS.Haozhuma.UIDs != nil || req.SMS.Haozhuma.ISP != nil) {
		if fetchApplied || haozhumaNewClient != nil {
			updated["haozhuma_fetch"] = true
		} else if h.cfg.SetHaozhumaFetch != nil {
			// 基准 = 落盘后的合并值（out），未显式提供的字段自动带现值。
			var merged struct {
				SMS struct {
					Haozhuma struct {
						Author string   `json:"author"`
						UID    string   `json:"uid"`
						UIDs   []string `json:"uids"`
						ISP    string   `json:"isp"`
					} `json:"haozhuma"`
				} `json:"sms"`
			}
			_ = json.Unmarshal(out, &merged)
			// uids 只在本次（或落盘文件）显式提供时下发 nil-语义区分：
			// merged 拿不到"是否提供"——用 req 是否提供判定，未提供推 nil
			// 保持池现值。
			var uids []string
			if req.SMS.Haozhuma.UIDs != nil || len(merged.SMS.Haozhuma.UIDs) > 0 {
				uids = merged.SMS.Haozhuma.UIDs
			}
			if req.SMS.Haozhuma.UIDs != nil {
				uids = merged.SMS.Haozhuma.UIDs
			}
			h.cfg.SetHaozhumaFetch(merged.SMS.Haozhuma.Author, merged.SMS.Haozhuma.UID, uids, merged.SMS.Haozhuma.ISP)
			updated["haozhuma_fetch"] = true
		} else {
			updated["haozhuma_fetch_restart_required"] = true
		}
	}
	// 鉴权热替换：验证通过的客户端直接换上。AutoEnroll 未组装（启动时
	// 没配豪猪）时只落盘，重启后生效。
	if haozhumaNewClient != nil {
		if h.cfg.AutoEnroll != nil {
			updated["haozhuma_auth"] = "reconnected"
		} else {
			updated["haozhuma_auth"] = "saved"
			updated["haozhuma_auth_restart_required"] = true
		}
	}
	if req.SMS != nil && req.SMS.Haozhuma.Mode != nil {
		updated["provider_mode"] = *req.SMS.Haozhuma.Mode
	}
	if req.SMS != nil && req.SMS.Haozhuma.Fallback != nil {
		if *req.SMS.Haozhuma.Fallback == "" {
			updated["fallback"] = "cleared"
		} else {
			updated["fallback"] = "mounted"
		}
	}
	// 任务控制参数热改：autoenroll 节显式提供的字段即时生效。
	if req.AutoEnrollCfg != nil {
		if h.cfg.SetAutoEnrollLimits != nil {
			// 基准 = 落盘后的合并值，保持"未提供的字段维持现值"。
			var merged struct {
				AutoEnroll struct {
					MinBalance       *float64 `json:"min_balance"`
					ConsecutiveFails *int     `json:"consecutive_fails"`
					RetryDelaySecs   *int     `json:"retry_delay_seconds"`
				} `json:"autoenroll"`
			}
			_ = json.Unmarshal(out, &merged)
			mb, cf := h.cfg.AutoEnroll.Limits()
			if merged.AutoEnroll.MinBalance != nil {
				mb = *merged.AutoEnroll.MinBalance
			}
			if merged.AutoEnroll.ConsecutiveFails != nil {
				cf = *merged.AutoEnroll.ConsecutiveFails
			}
			h.cfg.SetAutoEnrollLimits(mb, cf)
			updated["autoenroll_limits"] = map[string]any{"min_balance": mb, "consecutive_fails": cf}
			if merged.AutoEnroll.RetryDelaySecs != nil {
				if h.cfg.SetAutoEnrollRetry != nil {
					h.cfg.SetAutoEnrollRetry(*merged.AutoEnroll.RetryDelaySecs)
				}
				updated["autoenroll_retry_seconds"] = *merged.AutoEnroll.RetryDelaySecs
			}
		} else {
			updated["autoenroll_restart_required"] = true
		}
	}
	if req.Retention != nil && (req.Retention.Days != nil || req.Retention.Rows != nil) {
		cur := struct {
			Days int `json:"request_log_retention_days"`
			Rows int `json:"request_log_retention_rows"`
		}{}
		_ = json.Unmarshal(raw, &cur)
		days, rows := cur.Days, cur.Rows
		if req.Retention.Days != nil {
			days = *req.Retention.Days
		}
		if req.Retention.Rows != nil {
			rows = *req.Retention.Rows
		}
		if h.cfg.SetRequestLogRetention != nil {
			h.cfg.SetRequestLogRetention(days, rows)
			updated["request_log_retention"] = map[string]int{"days": days, "rows": rows}
		} else {
			updated["request_log_retention"] = map[string]int{"days": days, "rows": rows}
			updated["request_log_retention_restart_required"] = true
		}
	}
	if req.ResponseHistory != nil {
		remoteApplied := h.setResponseHistoryPolicy(historyPolicy)
		updated["response_history"] = historyPolicy
		if !remoteApplied {
			updated["response_history_remote_pending"] = true
		}
	}
	// 请求体上限即时生效：改的是 handler 自己的运行时副本（featuresMu 保护），
	// 下一条 chat/responses 请求即按新上限判定；已在途请求不受影响。
	// 与 features/billing/retention 不同，这里不需要外部回调——执行点
	// （readRequestBody）就在本 handler 内。
	if req.MaxRequestBody != nil && req.MaxRequestBody.MB != nil {
		mb := *req.MaxRequestBody.MB
		h.featuresMu.Lock()
		h.maxRequestBody = mb * 1_000_000
		h.featuresMu.Unlock()
		updated["max_request_body_mb"] = mb
	}
	if req.GrowthConcurrency != nil {
		h.setGrowthConcurrency(*req.GrowthConcurrency)
		updated["growth_concurrency"] = *req.GrowthConcurrency
	}
	writeJSON(w, 200, map[string]any{"ok": true, "restart_required": restartRequired, "schedule": schedule, "updated": updated})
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
	if err := h.persistWatchConfig(clean); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "保存失败：" + err.Error()})
		return
	}
	h.cfg.UIDWatcher.Reconfigure(clean)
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

// persistWatchConfig 把监控配置写进 config.json 的 autoenroll.watch 节。
func (h *Handler) persistWatchConfig(cfg WatchConfig) error {
	h.configMu.Lock()
	defer h.configMu.Unlock()
	if h.cfg.ConfigPath == "" {
		return errors.New("config 路径未配置（内存模式不支持持久化）")
	}
	raw, err := os.ReadFile(h.cfg.ConfigPath)
	if err != nil {
		return err
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("invalid config: %w", err)
	}
	ae, _ := doc["autoenroll"].(map[string]any)
	if ae == nil {
		ae = map[string]any{}
	}
	// 翻译成 JSON 形态（projects 的 null → []，避免 config 里出现 null）。
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	if err := enc.Encode(cfg); err != nil {
		return err
	}
	var watchDoc map[string]any
	if err := json.Unmarshal(buf.Bytes(), &watchDoc); err != nil {
		return err
	}
	if watchDoc["projects"] == nil {
		watchDoc["projects"] = []any{}
	}
	if watchDoc["groups"] == nil {
		watchDoc["groups"] = []any{}
	}
	ae["watch"] = watchDoc
	doc["autoenroll"] = ae
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(h.cfg.ConfigPath, append(out, '\n'), 0600)
}

// applyRuntimeUpstreamTimeouts 把超时变更推到 upstream Client。
// 三个值只有请求里显式给出的才动；未给的保持 Client 当前值。
// Client 侧 SetStreamPolicy/HTTP.Timeout 自带并发安全（或经锁），
// 已在途请求不受影响——它们的看门狗建立时已取好策略副本。
func (h *Handler) applyRuntimeUpstreamTimeouts(p *upstreamPatch, updated map[string]any) {
	if p == nil {
		return
	}
	if h.cfg.SetUpstreamTimeouts == nil || h.cfg.Upstream == nil {
		return
	}
	// 读取 Client 当前值做基准：未显式给出的字段沿用现状而不是重置默认。
	cur := h.cfg.Upstream.RequestPolicy(true)     // 流式策略
	curReq := h.cfg.Upstream.RequestPolicy(false) // 非流式 = HTTP.Timeout
	total := int(cur.Total / time.Second)
	idle := int(cur.Idle / time.Second)
	reqSecs := int(curReq.Total / time.Second)
	if p.TimeoutSeconds != nil {
		reqSecs = *p.TimeoutSeconds
		updated["timeout_seconds"] = reqSecs
	}
	if p.StreamTimeoutSeconds != nil {
		total = *p.StreamTimeoutSeconds
		updated["stream_timeout_seconds"] = total
	}
	if p.StreamIdleSeconds != nil {
		idle = *p.StreamIdleSeconds
		updated["stream_idle_seconds"] = idle
	}
	h.cfg.SetUpstreamTimeouts(reqSecs, total, idle)
}

// applyRuntimeFeatures 把 WebUI 保存的特性开关/费率推到运行时状态：
// handler 本地副本（passthrough/responsesOff/creditPolicy）+ upstream Client
// （脱敏、Codex/DSH 改写）。返回实际生效的值供前端回显确认。
func (h *Handler) applyRuntimeFeatures(features *featuresPatch, billing *billingPatch) map[string]any {
	h.featuresMu.Lock()
	defer h.featuresMu.Unlock()
	updated := map[string]any{}
	if features != nil {
		if features.Passthrough != nil {
			h.passthrough = *features.Passthrough
			updated["passthrough"] = *features.Passthrough
		}
		if features.ResponsesAPI != nil {
			h.responsesOff = !*features.ResponsesAPI
			updated["responses_api"] = *features.ResponsesAPI
		}
		if features.AnthropicAPI != nil {
			h.anthropicAPI = *features.AnthropicAPI
			updated["anthropic_api"] = *features.AnthropicAPI
		}
		if features.AnthropicStrictDowngrade != nil {
			h.anthropicStrictDowngrade = *features.AnthropicStrictDowngrade
			updated["anthropic_strict_downgrade"] = *features.AnthropicStrictDowngrade
		}
		if features.SanitizeBlacklistFingerprints != nil {
			if h.sanitizeHooks.setSanitize != nil {
				h.sanitizeHooks.setSanitize(*features.SanitizeBlacklistFingerprints)
			}
			updated["sanitize_blacklist_fingerprints"] = *features.SanitizeBlacklistFingerprints
		}
		if features.CodexCompat != nil {
			if h.sanitizeHooks.setCodex != nil {
				h.sanitizeHooks.setCodex(*features.CodexCompat)
			}
			updated["codex_compat"] = *features.CodexCompat
		}
		if features.DSHCompat != nil {
			if h.sanitizeHooks.setDSH != nil {
				h.sanitizeHooks.setDSH(*features.DSHCompat)
			}
			updated["dsh_compat"] = *features.DSHCompat
		}
		if h.cfg.PromptGuard != nil && (features.DSHCompat != nil || features.CodexCompat != nil || features.SanitizeBlacklistFingerprints != nil) {
			h.cfg.PromptGuard.Invalidate()
		}
	}
	if billing != nil {
		if billing.InputCreditsPer1KTokens != nil {
			h.creditPolicy.InputPer1K = *billing.InputCreditsPer1KTokens
			updated["input_credits_per_1k_tokens"] = *billing.InputCreditsPer1KTokens
		}
		if billing.OutputCreditsPer1KTokens != nil {
			h.creditPolicy.OutputPer1K = *billing.OutputCreditsPer1KTokens
			updated["output_credits_per_1k_tokens"] = *billing.OutputCreditsPer1KTokens
		}
		if billing.CachedInputCreditsPer1KTokens != nil {
			h.creditPolicy.CachedInputPer1K = *billing.CachedInputCreditsPer1KTokens
			updated["cached_input_credits_per_1k_tokens"] = *billing.CachedInputCreditsPer1KTokens
		}
	}
	return updated
}

func normalizeScheduleHours(hours []int) ([]int, bool) {
	if len(hours) == 0 {
		return nil, false
	}
	seen := make(map[int]struct{}, len(hours))
	out := make([]int, 0, len(hours))
	for _, hour := range hours {
		if hour < 0 || hour > 23 {
			return nil, false
		}
		if _, exists := seen[hour]; exists {
			continue
		}
		seen[hour] = struct{}{}
		out = append(out, hour)
	}
	sort.Ints(out)
	return out, true
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	return writeFileAtomicWith(path, data, mode, os.Rename)
}

// writeFileAtomicWith replaces a regular file atomically. A single-file
// Docker bind mount cannot be replaced with rename from inside the container,
// so fall back to a durable in-place write when the replacement is rejected.
// The fallback keeps mounted config files writable on the host; directory
// mounted auth files continue to use the atomic path.
func writeFileAtomicWith(path string, data []byte, mode os.FileMode, rename func(string, string) error) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".wb2api-config-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := rename(tmpPath, path); err == nil {
		return nil
	} else {
		renameErr := err
		if err := writeFileInPlace(path, data, mode); err != nil {
			return fmt.Errorf("replace %s: %w; in-place fallback: %v", path, renameErr, err)
		}
		return nil
	}
}

func writeFileInPlace(path string, data []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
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
	// 已登记的账号不动（管理员可能已手动调过分组）。
	if h.cfg.Groups != nil {
		if len(h.cfg.Groups.AccountGroups(cred.UID)) == 0 {
			if err := h.setAccountGroupsChecked(cred.UID, []string{groups.DefaultGroup}); err != nil {
				// default 是 all 区域组，任何账号都能进；失败仅记录。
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

// promoteMixedRegionIfNeeded keeps both CN and global credentials available
// after a user adds an account from the other region. It persists region=all
// for the next restart and updates the running handler after a successful write.
func (h *Handler) promoteMixedRegionIfNeeded(loginRegion string) error {
	h.configMu.Lock()
	configured := strings.ToLower(strings.TrimSpace(h.cfg.Region))
	h.configMu.Unlock()
	if configured == "all" || configured == loginRegion {
		return nil
	}
	return h.promoteMixedRegion()
}

func (h *Handler) promoteMixedRegion() error {
	h.configMu.Lock()
	defer h.configMu.Unlock()
	if strings.EqualFold(strings.TrimSpace(h.cfg.Region), "all") {
		return nil
	}
	if h.cfg.ConfigPath == "" {
		h.cfg.Region = "all"
		return nil
	}
	raw, err := os.ReadFile(h.cfg.ConfigPath)
	if err != nil {
		return err
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("invalid config: %w", err)
	}
	doc["region"] = "all"
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	if err := writeFileAtomic(h.cfg.ConfigPath, append(out, '\n'), 0600); err != nil {
		// Keep the in-memory region unchanged when persistence fails. The caller
		// already added the account to the live pool, and a later account add can
		// retry this write instead of incorrectly considering it complete.
		return err
	}
	h.cfg.Region = "all"
	return nil
}

func (h *Handler) enableAccount(w http.ResponseWriter, r *http.Request) {
	uid := strings.TrimSpace(r.PathValue("uid"))
	if uid == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "账号 UID 不能为空"})
		return
	}
	if h.cfg.Pool == nil || !h.cfg.Pool.Enable(uid) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
		return
	}
	h.cfg.Pool.Flush()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": uid, "message": "账号已启用"})
}

func (h *Handler) disableAccount(w http.ResponseWriter, r *http.Request) {
	uid := strings.TrimSpace(r.PathValue("uid"))
	if uid == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "账号 UID 不能为空"})
		return
	}
	if h.cfg.Pool == nil || h.cfg.Pool.AuthByUID(uid) == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
		return
	}
	h.cfg.Pool.Disable(uid, "manual disabled")
	h.cfg.Pool.Flush()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": uid, "message": "账号已禁用"})
}

func (h *Handler) deleteAccount(w http.ResponseWriter, r *http.Request) {
	h.accountAdminMu.Lock()
	defer h.accountAdminMu.Unlock()
	uid := strings.TrimSpace(r.PathValue("uid"))
	if uid == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "账号 UID 不能为空"})
		return
	}
	if h.cfg.Pool == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
		return
	}
	account := h.cfg.Pool.AuthByUID(uid)
	if account == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
		return
	}
	if removed, busy := h.cfg.Pool.Remove(uid); !removed {
		if busy {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "账号仍有请求处理中，请稍后再删除"})
			return
		}
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
		return
	}
	if err := h.removeAccountFile(uid, account); err != nil {
		// 文件删除失败时恢复内存中的账号，避免控制台显示删除成功但账号仍会在下次同步出现。
		h.cfg.Pool.Add(account)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": fmt.Sprintf("删除账号文件失败: %v", err)})
		return
	}
	h.cfg.Pool.Flush()
	// 分组归属一并清理（分组存储启用时）；失败不阻塞删除——残留的
	if h.cfg.Collection != nil {
		h.cfg.Collection.Forget(uid)
	}
	// 归属记录只影响分组计数展示，下次该 uid 重加时会被覆盖。
	if h.cfg.Groups != nil {
		h.cfg.Groups.RemoveAccount(uid)
	}
	// 请求代理解绑（reqproxy）：账号没了，其槽位绑定一并释放；槽位空了
	// 会自动关闭（释放本地端口）。失败不阻塞——残留绑定只占一个端口。
	if h.cfg.ReqProxy != nil {
		h.cfg.ReqProxy.UnbindAccount(uid)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": uid, "message": "账号已删除"})
}

func (h *Handler) clearCooldownAccount(w http.ResponseWriter, r *http.Request) {
	uid := strings.TrimSpace(r.PathValue("uid"))
	if uid == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "账号 UID 不能为空"})
		return
	}
	if h.cfg.Pool == nil || !h.cfg.Pool.ClearCooldown(uid) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
		return
	}
	h.cfg.Pool.Flush()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": uid, "message": "冷却与熔断已清除"})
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
		if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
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
	writeJSON(w, status, map[string]any{"healthy": healthy, "total": total})
}

func (h *Handler) status(w http.ResponseWriter, r *http.Request) {
	total, healthy, cooling, disabled, inFlightFull := h.cfg.Pool.CountsDetailed()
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
	accounts := h.cfg.Pool.List()
	balances := map[string]collection.Snapshot{}
	if h.cfg.Collection != nil {
		for _, a := range accounts {
			snap := h.cfg.Collection.Snapshot(a.UID, "balance")
			snap.Data = nil
			balances[a.UID] = snap
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"accounts":           accounts,
		"collection_balance": balances,
		"account_groups":     accountGroups,
		"total":              total,
		"healthy":            healthy,
		"cooling":            cooling,
		"disabled":           disabled,
		"in_flight_full":     inFlightFull,
		"concurrency":        h.cfg.Pool.CapacityForModel(upstream.NormalizeModelID(r.URL.Query().Get("model"))),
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
	if h.cfg.MetricsStore != nil {
		return h.cfg.MetricsStore.SnapshotMetrics()
	}
	return metricsSnapshot()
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

func (h *Handler) modelsForRequest(r *http.Request) []map[string]any {
	if h.cfg.Collection != nil {
		infos := h.collectedModels(h.allowSet(scopeFromRequest(r)))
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
		return out
	}
	return h.modelList()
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

// responses adapts the OpenAI Responses API to the existing Chat Completions
// execution path, preserving account rotation, retries, sticky sessions and
// upstream error handling in one place.
func (h *Handler) responses(w http.ResponseWriter, r *http.Request) {
	// responsesAPIEnabled：关闭时 Responses 端点整体 404（含会话历史
	// 存取路径）。WebUI 特性开关可运行时切换。
	if !h.responsesAPIEnabled() {
		writeOpenAIError(w, http.StatusNotFound, "endpoint_disabled", "Responses API is disabled on this deployment (features.responses_api=false)")
		return
	}
	body, tooLarge, err := h.readRequestBody(r)
	if tooLarge {
		writeOpenAIError(w, http.StatusRequestEntityTooLarge, "request_too_large",
			fmt.Sprintf("request body exceeds %d MB limit", h.currentMaxRequestBody()/1_000_000))
		return
	}
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	chatBody, stream, err, requestDoc := responsesToChat(body)
	if err != nil {
		if errors.Is(err, upstream.ErrInvalidToolHistory) {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_tool_history", "tool call history is incomplete or out of sequence")
			return
		}
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	var chatDoc map[string]any
	// nil 检查与 chat 路径同理：`null` 会解码成功但留下 nil map，
	// 后续 map 写入会 panic（"assignment to entry in nil map"）。
	// requestDoc 复用 responsesToChat 内部的解码结果，不再重复解码 body。
	if requestDoc == nil || json.Unmarshal(chatBody, &chatDoc) != nil || chatDoc == nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid request body")
		return
	}
	currentMessages, _ := chatDoc["messages"].([]any)
	turnMessages := responseMessages(currentMessages)
	messages := turnMessages
	routeKey, _ := session.ExplicitIdentity(requestDoc, r.Header)
	previousID, _ := requestDoc["previous_response_id"].(string)
	if previousID != "" {
		previousMessages, previousRouteKey, release, historyErr := h.acquireResponseHistory(previousID)
		if historyErr != nil {
			if errors.Is(historyErr, responsehistory.ErrNotFound) {
				writeOpenAIError(w, http.StatusBadRequest, "previous_response_not_found", "previous_response_id is unknown or idle-expired")
			} else {
				log.Printf("[responses] history acquisition failed: %v", historyErr)
				writeOpenAIError(w, http.StatusServiceUnavailable, "response_history_unavailable", "response history is temporarily unavailable")
			}
			return
		}
		defer release()
		var permitted bool
		previousRouteKey, permitted = h.playgroundHistoryRoute(r, previousRouteKey)
		if !permitted {
			writeOpenAIError(w, http.StatusBadRequest, "previous_response_scope_mismatch", "previous_response_id belongs to another request scope; start a new conversation")
			return
		}
		// Top-level Responses instructions apply to the current request. Keep
		// them before the restored transcript and never insert them between a
		// prior assistant tool call and its function_call_output.
		messages = append(responseInstructionMessages(messages), stripInstructionMessages(previousMessages)...)
		messages = append(messages, responseInputMessages(turnMessages)...)
		routeKey = previousRouteKey
	}
	fallbackResponseID := newResponseID()
	if routeKey == "" {
		routeKey = "responses:" + fallbackResponseID
	}
	chatDoc["messages"] = messages
	meta, _ := chatDoc["metadata"].(map[string]any)
	if meta == nil {
		meta = make(map[string]any)
		chatDoc["metadata"] = meta
	}
	meta["conversation_id"] = routeKey
	chatBody, err = json.Marshal(chatDoc)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	chatReq := r.Clone(r.Context())
	chatReq.Body = io.NopCloser(bytes.NewReader(chatBody))
	if !stream {
		rec := httptest.NewRecorder()
		h.chatCompletions(rec, chatReq)
		if rec.Code < 200 || rec.Code >= 300 {
			copyResponse(w, rec)
			return
		}
		var chat map[string]any
		if json.Unmarshal(rec.Body.Bytes(), &chat) != nil {
			copyResponse(w, rec)
			return
		}
		responseID := upstream.ResponseID(chat)
		if responseID == "" {
			responseID = fallbackResponseID
		}
		upstream.CopyResponseIDHeaders(w.Header(), rec.Header())
		if w.Header().Get("X-Request-Id") == "" {
			w.Header().Set("X-Request-Id", responseID)
		}
		response := chatToResponse(chat, responseID)
		if assistant := chatAssistantMessage(chat, responseID); assistant != nil {
			responseHistoryResult(response, h.storeResponse(responseID, append(responseInputMessages(turnMessages), assistant), h.playgroundStoreRoute(r, routeKey), previousID))
		}
		writeJSON(w, http.StatusOK, response)
		return
	}
	sw := &responsesStreamWriter{header: make(http.Header), dst: w, fallbackID: fallbackResponseID}
	sw.onComplete = func(responseID string, assistant map[string]any) error {
		return h.storeResponse(responseID, append(responseInputMessages(turnMessages), assistant), h.playgroundStoreRoute(r, routeKey), previousID)
	}
	h.chatCompletions(sw, chatReq)
}

func responseInstructionMessages(messages []map[string]any) []map[string]any {
	out := make([]map[string]any, 0, 1)
	for _, message := range messages {
		if role, _ := message["role"].(string); role == "system" || role == "developer" {
			out = append(out, message)
		}
	}
	return out
}

func responseInputMessages(messages []map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(messages))
	for _, message := range messages {
		if role, _ := message["role"].(string); role != "system" && role != "developer" {
			out = append(out, message)
		}
	}
	return out
}

func stripInstructionMessages(messages []map[string]any) []map[string]any {
	return responseInputMessages(messages)
}

func responseMessages(raw []any) []map[string]any {
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		if message, ok := item.(map[string]any); ok {
			out = append(out, message)
		}
	}
	return out
}

func newResponseID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err == nil {
		return "resp_" + hex.EncodeToString(b)
	}
	return fmt.Sprintf("resp_%d", time.Now().UnixNano())
}

func (h *Handler) loadResponseHistory(id string) ([]map[string]any, string, bool) {
	messages, key, release, err := h.acquireResponseHistory(id)
	if err != nil {
		return nil, "", false
	}
	defer release()
	return messages, key, true
}

func (h *Handler) acquireResponseHistory(id string) ([]map[string]any, string, func(), error) {
	release := func() {}
	if store, ok := h.cfg.ResponseStore.(interface{ AcquireResponse(string) (func(), error) }); ok {
		var err error
		release, err = store.AcquireResponse(id)
		if err != nil {
			return nil, "", nil, err
		}
	}
	messages, key, err := h.readResponseHistory(id)
	if err != nil {
		release()
		return nil, "", nil, err
	}
	return messages, key, release, nil
}

func (h *Handler) readResponseHistory(id string) ([]map[string]any, string, error) {
	seen := make(map[string]struct{})
	var routeKey string
	var turns [][]map[string]any
	for id != "" {
		if _, duplicate := seen[id]; duplicate {
			return nil, "", responsehistory.ErrNotFound
		}
		seen[id] = struct{}{}
		record, ok, err := h.loadResponseRecordResult(id)
		if err != nil {
			return nil, "", err
		}
		if !ok {
			return nil, "", responsehistory.ErrNotFound
		}
		if routeKey == "" {
			routeKey = record.RouteKey
		}
		turns = append(turns, record.Messages)
		id = record.ParentID
	}
	history := make([]map[string]any, 0)
	for i := len(turns) - 1; i >= 0; i-- {
		history = append(history, turns[i]...)
	}
	return history, routeKey, nil
}

// responsesToChat 把 Responses API 请求转成 chat 请求体。返回值额外带出
// 已解码的 in（调用方本来就要再解码一次读 previous_response_id 等字段，
// 共享这份 map 省掉一次全量解码）。
func responsesToChat(raw []byte) ([]byte, bool, error, map[string]any) {
	var in map[string]any
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, false, err, nil
	}
	chat := make(map[string]any, len(in))
	for k, v := range in {
		switch k {
		case "input", "instructions", "stream", "max_output_tokens", "conversation", "previous_response_id":
			continue
		case "include", "store":
			// Responses 专属协议字段：include（reasoning.encrypted_content 等）
			// 与 store 只对原生 Responses 后端有意义，透传进 chat body 属于
			// 非预期负载。prompt_cache_key/conversation_id 保留——它们驱动本地
			// 粘性路由（session.ExtractKey 在进入上游前已完成提取，上游 payload
			// 层负责剥离）。
			continue
		}
		chat[k] = v
	}
	delete(chat, "reasoning")
	delete(chat, "text")
	if reasoning, ok := in["reasoning"].(map[string]any); ok {
		if effort, ok := reasoning["effort"].(string); ok && strings.TrimSpace(effort) != "" {
			chat["reasoning_effort"] = effort
		}
	}
	if text, ok := in["text"].(map[string]any); ok {
		if format, ok := text["format"].(map[string]any); ok {
			if responseFormat := responsesFormatToChat(format); responseFormat != nil {
				chat["response_format"] = responseFormat
			}
		}
	}
	// Responses tools are flat ({type,name,parameters}); Chat Completions
	// expects function metadata nested under `function`.
	if rawTools, ok := in["tools"].([]any); ok {
		tools := make([]any, 0, len(rawTools))
		for _, raw := range rawTools {
			tool, ok := raw.(map[string]any)
			if !ok || tool["type"] != "function" {
				tools = append(tools, raw)
				continue
			}
			if _, nested := tool["function"].(map[string]any); nested {
				tools = append(tools, tool)
				continue
			}
			fn := make(map[string]any, len(tool))
			for k, v := range tool {
				if k != "type" {
					fn[k] = v
				}
			}
			tools = append(tools, map[string]any{"type": "function", "function": fn})
		}
		chat["tools"] = tools
	}
	if model, ok := in["model"].(string); !ok || strings.TrimSpace(model) == "" {
		return nil, false, fmt.Errorf("model is required"), in
	}
	msgs := make([]map[string]any, 0, 4)
	if s, ok := in["instructions"].(string); ok && strings.TrimSpace(s) != "" {
		msgs = append(msgs, map[string]any{"role": "system", "content": s})
	}
	if input, ok := in["input"]; ok {
		if err := appendResponseInput(&msgs, input); err != nil {
			return nil, false, err, in
		}
	}
	if len(msgs) == 0 {
		return nil, false, fmt.Errorf("input is required"), in
	}
	chat["messages"] = msgs
	// Carry a stable Responses conversation/cache key into the existing chat
	// routing path without sending Responses-only conversation fields upstream.
	if key := session.ExtractKeyFromValue(in); key != "" {
		meta, _ := chat["metadata"].(map[string]any)
		if meta == nil {
			meta = make(map[string]any)
			chat["metadata"] = meta
		}
		if _, exists := meta["conversation_id"]; !exists {
			meta["conversation_id"] = key
		}
	}
	stream, _ := in["stream"].(bool)
	chat["stream"] = stream
	if n, ok := in["max_output_tokens"]; ok {
		chat["max_tokens"] = n
	}
	out, err := json.Marshal(chat)
	return out, stream, err, in
}

func appendResponseInput(msgs *[]map[string]any, input any) error {
	// Commit only after all items have been checked. A rejected reasoning item
	// must not leave a partially converted history in a caller's slice.
	destination := msgs
	pending := append([]map[string]any(nil), (*msgs)...)
	msgs = &pending
	appendOne := func(role string, content any) {
		if content != nil && content != "" {
			*msgs = append(*msgs, map[string]any{"role": role, "content": content})
		}
	}
	appendMessage := func(role string, content any, source map[string]any) {
		message := map[string]any{"role": role}
		if content != nil {
			message["content"] = content
		}
		for _, key := range []string{"name", "refusal"} {
			if value, exists := source[key]; exists {
				message[key] = value
			}
		}
		if role == "assistant" {
			// phase participates in tool-turn compatibility checks and is removed
			// by upstream normalization before sending the Chat request.
			for _, key := range []string{"phase", "reasoning_content", "reasoning"} {
				if value, exists := source[key]; exists {
					message[key] = value
				}
			}
		}
		if content != nil && content != "" || message["reasoning_content"] != nil || message["reasoning"] != nil || message["refusal"] != nil {
			*msgs = append(*msgs, message)
		}
	}
	switch v := input.(type) {
	case string:
		appendOne("user", v)
	case []any:
		for _, item := range v {
			m, ok := item.(map[string]any)
			if !ok {
				if s, ok := item.(string); ok {
					appendOne("user", s)
				}
				continue
			}
			typ, _ := m["type"].(string)
			switch typ {
			case "function_call":
				callID, _ := m["call_id"].(string)
				name, _ := m["name"].(string)
				args, _ := m["arguments"].(string)
				if callID != "" && name != "" {
					call := map[string]any{"id": callID, "type": "function", "function": map[string]any{"name": name, "arguments": args}}
					if n := len(*msgs); n > 0 && (*msgs)[n-1]["role"] == "assistant" && (*msgs)[n-1]["phase"] != "final_answer" {
						last := (*msgs)[n-1]
						calls, _ := last["tool_calls"].([]any)
						updated := make(map[string]any, len(last)+1)
						for key, value := range last {
							updated[key] = value
						}
						updated["tool_calls"] = append(append(make([]any, 0, len(calls)+1), calls...), call)
						(*msgs)[n-1] = updated
					} else {
						*msgs = append(*msgs, map[string]any{"role": "assistant", "content": "", "tool_calls": []any{call}})
					}
				}
				continue
			case "function_call_output":
				callID, _ := m["call_id"].(string)
				var output any = m["output"]
				if parts, ok := output.([]any); ok {
					output = responseContentToChat(parts)
				}
				if output == nil {
					output = ""
				}
				if callID != "" {
					*msgs = append(*msgs, map[string]any{"role": "tool", "tool_call_id": callID, "content": output})
				} else if output != "" {
					// 无 call_id 的输出无法配对到任何 tool_call；静默丢弃会让前一条
					// assistant 的 tool_calls 变成孤立序列，触发上游 11148。降级为
					// user 消息（对齐参考实现），信息不丢、序列完整。
					*msgs = append(*msgs, map[string]any{"role": "user", "content": output})
				}
				continue
			case "reasoning":
				// 客户端回放上一轮的思考 item（DSH/pi-ai 把 thinking 块存成
				// type=reasoning 的 input item 全量重发）。映射为 assistant 的
				// reasoning_content，与 chat 多轮回放的形状对齐；无文本时跳过，
				// 不产生空消息。注意不能走默认分支——那会把它当 user 文本
				// 混进上下文，污染角色序列。
				source := make(map[string]any, len(m)+1)
				for key, value := range m {
					source[key] = value
				}
				if text := responseReasoningText(m); text != "" {
					explicit, ok := source["reasoning_content"].(string)
					if raw := source["reasoning_content"]; raw != nil && !ok {
						return fmt.Errorf("%w: unsupported_reasoning_shape", upstream.ErrInvalidToolHistory)
					}
					if explicit != "" && explicit != text {
						return fmt.Errorf("%w: conflicting_reasoning_sources", upstream.ErrInvalidToolHistory)
					}
					if explicit == "" {
						source["reasoning_content"] = text
					}
				}
				appendMessage("assistant", nil, source)
				continue
			}
			role, _ := m["role"].(string)
			if role == "" {
				role = "user"
			}
			if content, ok := m["content"].(string); ok {
				appendMessage(role, content, m)
				continue
			}
			if content, ok := m["content"].([]any); ok {
				appendMessage(role, responseContentToChat(content), m)
				continue
			}
			if text, ok := m["text"].(string); ok {
				appendMessage(role, text, m)
			} else if role == "assistant" {
				appendMessage(role, nil, m)
			}
		}
	case map[string]any:
		if err := appendResponseInput(msgs, []any{v}); err != nil {
			return err
		}
	}
	*destination = *msgs
	return nil
}

// responseReasoningText 提取思考 item 的文本：兼容 content[].text
// （reasoning_text part，本网关产出形状）与 summary[].text（OpenAI 原生
// 摘要形状）两种来源，content 优先。
func responseReasoningText(item map[string]any) string {
	if parts, ok := item["content"].([]any); ok {
		var sb strings.Builder
		for _, raw := range parts {
			part, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if text, _ := part["text"].(string); text != "" {
				if sb.Len() > 0 {
					sb.WriteString("\n\n")
				}
				sb.WriteString(text)
			}
		}
		if sb.Len() > 0 {
			return sb.String()
		}
	}
	if parts, ok := item["summary"].([]any); ok {
		var sb strings.Builder
		for _, raw := range parts {
			part, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if text, _ := part["text"].(string); text != "" {
				if sb.Len() > 0 {
					sb.WriteString("\n\n")
				}
				sb.WriteString(text)
			}
		}
		return sb.String()
	}
	return ""
}

func responseContentToChat(content []any) []any {
	out := make([]any, 0, len(content))
	copyPart := func(part map[string]any, typ string) map[string]any {
		converted := make(map[string]any, len(part))
		for key, value := range part {
			converted[key] = value
		}
		converted["type"] = typ
		return converted
	}
	for _, raw := range content {
		part, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		typ, _ := part["type"].(string)
		switch typ {
		case "input_text", "output_text", "text":
			if _, ok := part["text"].(string); ok {
				out = append(out, copyPart(part, "text"))
			}
		case "input_image", "image_url":
			converted := copyPart(part, "image_url")
			if imageURL, ok := part["image_url"].(string); ok && imageURL != "" {
				image := map[string]any{"url": imageURL}
				if detail, _ := part["detail"].(string); detail != "" {
					image["detail"] = detail
				}
				converted["image_url"] = image
				delete(converted, "detail")
			} else if imageURL, ok := part["image_url"].(map[string]any); ok {
				converted["image_url"] = imageURL
			} else if fileID, _ := part["file_id"].(string); fileID != "" {
				// Some compatible providers accept uploaded image IDs in the
				// image_url object even though the field name is historical.
				converted["image_url"] = map[string]any{"file_id": fileID}
				delete(converted, "file_id")
			} else {
				// Preserve malformed image parts so the chat-path validator can
				// return a deterministic invalid_image error instead of silently
				// dropping the content.
				converted["image_url"] = map[string]any{}
			}
			out = append(out, converted)
		case "input_audio", "audio":
			audio, _ := part["input_audio"].(map[string]any)
			if typ == "input_audio" && len(audio) > 0 {
				out = append(out, copyPart(part, "input_audio"))
				continue
			}
			if audio == nil {
				audio, _ = part["audio"].(map[string]any)
			}
			if audio == nil {
				audio = selectFields(part, "data", "format")
			}
			if len(audio) > 0 {
				converted := copyPart(part, "input_audio")
				converted["input_audio"] = audio
				delete(converted, "audio")
				delete(converted, "data")
				delete(converted, "format")
				out = append(out, converted)
			}
		case "input_file", "file":
			file, _ := part["file"].(map[string]any)
			if typ == "file" && len(file) > 0 {
				out = append(out, copyPart(part, "file"))
				continue
			}
			if file == nil {
				file = selectFields(part, "file_id", "file_data", "filename")
			}
			if len(file) > 0 {
				converted := copyPart(part, "file")
				converted["file"] = file
				delete(converted, "file_id")
				delete(converted, "file_data")
				delete(converted, "filename")
				out = append(out, converted)
			}
		}
	}
	return out
}

func selectFields(source map[string]any, keys ...string) map[string]any {
	out := make(map[string]any, len(keys))
	for _, key := range keys {
		if value, ok := source[key]; ok && value != nil && value != "" {
			out[key] = value
		}
	}
	return out
}

func responsesFormatToChat(format map[string]any) map[string]any {
	typ, _ := format["type"].(string)
	switch typ {
	case "text":
		return map[string]any{"type": "text"}
	case "json_object":
		return map[string]any{"type": "json_object"}
	case "json_schema":
		name, _ := format["name"].(string)
		schema := format["schema"]
		if name == "" || schema == nil {
			return nil
		}
		jsonSchema := map[string]any{"name": name, "schema": schema}
		if strict, ok := format["strict"].(bool); ok {
			jsonSchema["strict"] = strict
		}
		return map[string]any{"type": "json_schema", "json_schema": jsonSchema}
	default:
		return nil
	}
}

// reasoningOutputItem 构造 Responses API 的思考 output item（type=reasoning）。
// 内容放 content[].text（OpenAI 原生形状），summary 保持空数组占位——
// WorkBuddy 上游没有摘要概念，多数客户端（含 pi-ai）对 content 优先兜底 summary。
func reasoningOutputItem(id, text string) map[string]any {
	return map[string]any{
		"id": id, "type": "reasoning", "status": "completed",
		"summary": []any{},
		"content": []any{map[string]any{"type": "reasoning_text", "text": text, "annotations": []any{}}},
	}
}

func chatToResponse(chat map[string]any, id string) map[string]any {
	if id == "" {
		id = newResponseID()
	}
	model, _ := chat["model"].(string)
	text := ""
	finishReason := ""
	var message map[string]any
	if choices, ok := chat["choices"].([]any); ok && len(choices) > 0 {
		if choice, ok := choices[0].(map[string]any); ok {
			message, _ = choice["message"].(map[string]any)
			text, _ = message["content"].(string)
			finishReason, _ = choice["finish_reason"].(string)
		}
	}

	calls := normalizedAssistantToolCalls(message, id)
	output := make([]any, 0, len(calls)+2)
	if reasoning, _ := message["reasoning_content"].(string); reasoning != "" {
		// 思考 item 排在所有输出之前，与流式路径的顺序（思考先于正文）一致。
		output = append(output, reasoningOutputItem(id+"-reasoning", reasoning))
	}
	if text != "" || len(calls) == 0 {
		output = append(output, map[string]any{
			"id": id + "-item", "type": "message", "status": "completed", "role": "assistant",
			"content": []any{map[string]any{"type": "output_text", "text": text, "annotations": []any{}}},
		})
	}
	for i, raw := range calls {
		call, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		fn, _ := call["function"].(map[string]any)
		name, _ := fn["name"].(string)
		args, _ := fn["arguments"].(string)
		callID, _ := call["id"].(string)
		if callID == "" {
			callID = fmt.Sprintf("call-%s-%d", id, i)
		}
		output = append(output, map[string]any{
			"id": callID, "type": "function_call", "status": "completed", "call_id": callID,
			"name": name, "arguments": args,
		})
	}

	status := "completed"
	out := map[string]any{
		"id": id, "object": "response", "created_at": time.Now().Unix(), "status": status,
		"model": model, "output": output, "output_text": text,
	}
	if finishReason == "length" {
		out["status"] = "incomplete"
		out["incomplete_details"] = map[string]any{"reason": "max_output_tokens"}
	}
	if usage, ok := chat["usage"]; ok {
		out["usage"] = responseUsage(usage)
	}
	return out
}

func chatAssistantMessage(chat map[string]any, responseID string) map[string]any {
	choices, ok := chat["choices"].([]any)
	if !ok || len(choices) == 0 {
		return nil
	}
	choice, ok := choices[0].(map[string]any)
	if !ok {
		return nil
	}
	message, ok := choice["message"].(map[string]any)
	if !ok {
		return nil
	}
	assistant := map[string]any{"role": "assistant"}
	if content, exists := message["content"]; exists {
		assistant["content"] = content
	}
	// 思考内容随历史一起存：previous_response_id 恢复上下文时它能回到
	// 上游（chat 层接受 assistant.reasoning_content），与直发 chat 的
	// 多轮会话行为对齐。上游若无此字段则原样没有，零影响。
	if reasoning, ok := message["reasoning_content"].(string); ok && reasoning != "" {
		assistant["reasoning_content"] = reasoning
	}
	if calls := normalizedAssistantToolCalls(message, responseID); len(calls) > 0 {
		assistant["tool_calls"] = calls
	}
	if _, hasContent := assistant["content"]; !hasContent {
		if _, hasCalls := assistant["tool_calls"]; !hasCalls {
			return nil
		}
	}
	return assistant
}

func normalizedAssistantToolCalls(message map[string]any, responseID string) []any {
	raw, _ := message["tool_calls"].([]any)
	out := make([]any, 0, len(raw))
	for i, value := range raw {
		call, ok := value.(map[string]any)
		if !ok {
			continue
		}
		copy := make(map[string]any, len(call)+1)
		for k, v := range call {
			copy[k] = v
		}
		if id, _ := copy["id"].(string); id == "" {
			copy["id"] = fmt.Sprintf("call-%s-%d", responseID, i)
		}
		out = append(out, copy)
	}
	return out
}

// responseUsage normalizes the upstream Chat Completions usage shape into the
// field names used by the Responses API while retaining provider-specific data.
func responseUsage(raw any) any {
	u, ok := raw.(map[string]any)
	if !ok {
		return raw
	}
	out := make(map[string]any, len(u)+2)
	for k, v := range u {
		out[k] = v
	}
	copyNumber := func(dst string, keys ...string) {
		if _, exists := out[dst]; exists {
			return
		}
		for _, key := range keys {
			if v, exists := u[key]; exists {
				out[dst] = v
				return
			}
		}
	}
	copyNumber("input_tokens", "prompt_tokens")
	copyNumber("output_tokens", "completion_tokens")
	details, _ := out["input_tokens_details"].(map[string]any)
	if _, exists := details["cached_tokens"]; !exists {
		cached, known := 0, false
		for _, key := range []string{"prompt_cache_hit_tokens", "cache_read_input_tokens"} {
			if n, ok := numberInt(u[key]); ok {
				cached = maxInts(cached, n)
				known = true
			}
		}
		if promptDetails, ok := u["prompt_tokens_details"].(map[string]any); ok {
			if n, ok := numberInt(promptDetails["cached_tokens"]); ok {
				cached = maxInts(cached, n)
				known = true
			}
		}
		if known {
			copyDetails := make(map[string]any, len(details)+1)
			for k, v := range details {
				copyDetails[k] = v
			}
			copyDetails["cached_tokens"] = cached
			out["input_tokens_details"] = copyDetails
		}
	}
	if _, exists := out["total_tokens"]; !exists {
		input, hasInput := numberInt(out["input_tokens"])
		output, hasOutput := numberInt(out["output_tokens"])
		if hasInput || hasOutput {
			out["total_tokens"] = input + output
		}
	}

	return out
}

func numberInt(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), true
	case float32:
		return int(n), true
	case int:
		return n, true
	case int64:
		return int(n), true
	case json.Number:
		i, err := n.Int64()
		return int(i), err == nil
	default:
		return 0, false
	}
}

type responseCapture interface {
	Header() http.Header
	WriteHeader(int)
	Write([]byte) (int, error)
}

func copyResponse(dst http.ResponseWriter, src *httptest.ResponseRecorder) {
	for k, vv := range src.Header() {
		for _, v := range vv {
			dst.Header().Add(k, v)
		}
	}
	dst.WriteHeader(src.Code)
	_, _ = dst.Write(src.Body.Bytes())
}

type responsesStreamWriter struct {
	header      http.Header
	dst         http.ResponseWriter
	buf         bytes.Buffer
	started     bool
	passthrough bool
	completed   bool
	id          string
	fallbackID  string
	model       string
	finish      string
	outputText  strings.Builder
	textStarted bool
	textIndex   int
	// reasoning：上游 reasoning_content 的思考流状态。started/index 与
	// 正文 text 分开管理——思考通常先于正文出现，两条 item 独立计数
	// output_index，谁先出现谁占小序号（与 Responses API 语义一致）。
	reasoningText    strings.Builder
	reasoningStarted bool
	reasoningIndex   int
	nextIndex        int
	usage            map[string]any
	calls            map[int]*responseStreamCall
	onComplete       func(string, map[string]any) error
	// seq 是 SSE 事件的单调递增序号（sequence_number）。OpenAI Responses
	// 规范要求每个事件携带；移植自 responses-proxy 的 next_sequence_number。
	seq int64
}

type responseStreamCall struct {
	index       int
	id          string
	name        string
	args        strings.Builder
	added       bool
	emittedArgs int
}

func (w *responsesStreamWriter) Header() http.Header { return w.header }
func (w *responsesStreamWriter) WriteHeader(code int) {
	if code >= 400 {
		for k, values := range w.header {
			for _, value := range values {
				w.dst.Header().Add(k, value)
			}
		}
		w.passthrough = true
		w.dst.WriteHeader(code)
	}
}
func (w *responsesStreamWriter) Write(p []byte) (int, error) {
	if w.passthrough {
		return w.dst.Write(p)
	}
	if w.completed {
		return len(p), nil
	}
	w.buf.Write(p)
	for {
		data := w.buf.Bytes()
		i := bytes.Index(data, []byte("\n\n"))
		if i < 0 {
			break
		}
		frame := string(data[:i])
		w.buf.Next(i + 2)
		for _, line := range strings.Split(frame, "\n") {
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			payload := strings.TrimSpace(strings.TrimPrefix(line, "data: "))
			if payload == "[DONE]" {
				if err := w.complete(); err != nil {
					return 0, err
				}
				continue
			}
			var chunk map[string]any
			if json.Unmarshal([]byte(payload), &chunk) != nil {
				continue
			}
			if rawErr, ok := chunk["error"]; ok {
				w.ensureID(chunk)
				w.completed = true
				if err := w.emit("response.failed", map[string]any{"type": "response.failed", "response": map[string]any{"id": w.id, "object": "response", "status": "failed", "error": rawErr}}); err != nil {
					return 0, err
				}
				if _, err := io.WriteString(w.dst, "data: [DONE]\n\n"); err != nil {
					return 0, err
				}
				if f, ok := w.dst.(http.Flusher); ok {
					f.Flush()
				}
				return len(p), nil
			}
			if err := w.ensureCreated(chunk); err != nil {
				return 0, err
			}
			if usage, ok := chunk["usage"].(map[string]any); ok {
				w.usage = upstream.MergeUsage(w.usage, usage)
			}
			if choices, ok := chunk["choices"].([]any); ok && len(choices) > 0 {
				if c, ok := choices[0].(map[string]any); ok {
					if finish, ok := c["finish_reason"].(string); ok && finish != "" {
						w.finish = finish
					}
					if d, ok := c["delta"].(map[string]any); ok {
						if text, ok := d["content"].(string); ok && text != "" {
							if err := w.startTextOutput(); err != nil {
								return 0, err
							}
							w.outputText.WriteString(text)
							if err := w.emit("response.output_text.delta", map[string]any{"type": "response.output_text.delta", "response_id": w.id, "item_id": w.id + "-item", "output_index": w.textIndex, "content_index": 0, "delta": text}); err != nil {
								return 0, err
							}
						}
						if text, ok := d["reasoning_content"].(string); ok && text != "" {
							if err := w.startReasoningOutput(); err != nil {
								return 0, err
							}
							w.reasoningText.WriteString(text)
							if err := w.emit("response.reasoning_text.delta", map[string]any{"type": "response.reasoning_text.delta", "response_id": w.id, "item_id": w.reasoningItemID(), "output_index": w.reasoningIndex, "content_index": 0, "delta": text}); err != nil {
								return 0, err
							}
						}
						if calls, ok := d["tool_calls"].([]any); ok {
							for _, raw := range calls {
								if call, ok := raw.(map[string]any); ok {
									idx := 0
									if n, ok := numberInt(call["index"]); ok {
										idx = n
									}
									if w.calls == nil {
										w.calls = make(map[int]*responseStreamCall)
									}
									state := w.calls[idx]
									if state == nil {
										state = &responseStreamCall{index: w.nextIndex}
										w.nextIndex++
										w.calls[idx] = state
									}
									fn, _ := call["function"].(map[string]any)
									if callID, _ := call["id"].(string); callID != "" {
										state.id = callID
									}
									name, _ := fn["name"].(string)
									if name != "" {
										state.name = name
									}
									args, _ := fn["arguments"].(string)
									if state.id == "" {
										state.id = fmt.Sprintf("call-%s-%d", w.id, idx)
									}
									if state.name != "" && !state.added {
										state.added = true
										if err := w.emit("response.output_item.added", map[string]any{"type": "response.output_item.added", "response_id": w.id, "output_index": state.index, "item": map[string]any{"id": state.id, "type": "function_call", "status": "in_progress", "call_id": state.id, "name": state.name, "arguments": ""}}); err != nil {
											return 0, err
										}
									}
									if args != "" {
										state.args.WriteString(args)
									}
									if state.added && state.emittedArgs < state.args.Len() {
										allArgs := state.args.String()
										pending := allArgs[state.emittedArgs:]
										state.emittedArgs = len(allArgs)
										if err := w.emit("response.function_call_arguments.delta", map[string]any{"type": "response.function_call_arguments.delta", "response_id": w.id, "output_index": state.index, "item_id": state.id, "call_id": state.id, "delta": pending}); err != nil {
											return 0, err
										}
									}
								}
							}
						}
					}
				}
			}
		}
	}
	return len(p), nil
}

func (w *responsesStreamWriter) ensureID(chunk map[string]any) {
	if w.id == "" {
		w.id = upstream.ResponseID(chunk)
	}
	if w.id == "" {
		w.id = upstream.ResponseIDFromHeader(w.header)
	}
	if w.id == "" {
		w.id = w.fallbackID
	}
	if w.id == "" {
		w.id = newResponseID()
	}
	if w.dst.Header().Get("X-Request-Id") == "" {
		w.dst.Header().Set("X-Request-Id", w.id)
	}
	if w.model == "" && chunk != nil {
		w.model, _ = chunk["model"].(string)
	}
}

func (w *responsesStreamWriter) ensureCreated(chunk map[string]any) error {
	w.ensureID(chunk)
	if w.started {
		return nil
	}
	return w.emit("response.created", map[string]any{"type": "response.created", "response": map[string]any{"id": w.id, "object": "response", "status": "in_progress", "model": w.model}})
}

func (w *responsesStreamWriter) complete() error {
	if w.completed {
		return nil
	}
	w.completed = true
	w.ensureID(nil)
	text := w.outputText.String()
	reasoning := w.reasoningText.String()
	output := make([]any, w.nextIndex)
	if w.reasoningStarted {
		output[w.reasoningIndex] = reasoningOutputItem(w.reasoningItemID(), reasoning)
	}
	if w.textStarted {
		output[w.textIndex] = map[string]any{"id": w.id + "-item", "type": "message", "status": "completed", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": text, "annotations": []any{}}}}
	}
	indexes := make([]int, 0, len(w.calls))
	for index := range w.calls {
		indexes = append(indexes, index)
	}
	sort.Ints(indexes)
	for _, index := range indexes {
		call := w.calls[index]
		item := map[string]any{"id": call.id, "type": "function_call", "status": "completed", "call_id": call.id, "name": call.name, "arguments": call.args.String()}
		output[call.index] = item
	}
	status := "completed"
	response := map[string]any{"id": w.id, "object": "response", "status": status, "model": w.model, "output": output, "output_text": text}
	if w.finish == "length" {
		status = "incomplete"
		response["status"] = status
		response["incomplete_details"] = map[string]any{"reason": "max_output_tokens"}
	}
	if w.usage != nil {
		response["usage"] = responseUsage(w.usage)
	}
	if w.onComplete != nil {
		assistant := map[string]any{"role": "assistant", "content": text}
		if reasoning != "" {
			assistant["reasoning_content"] = reasoning
		}
		if len(indexes) > 0 {
			toolCalls := make([]any, 0, len(indexes))
			for _, index := range indexes {
				call := w.calls[index]
				toolCalls = append(toolCalls, map[string]any{"id": call.id, "type": "function", "function": map[string]any{"name": call.name, "arguments": call.args.String()}})
			}
			assistant["tool_calls"] = toolCalls
		}
		responseHistoryResult(response, w.onComplete(w.id, assistant))
	}
	// Finish each item in its allocated output slot. Clients that append items
	// on output_item.done must see the same order as response.completed.output.
	for index, raw := range output {
		item := raw.(map[string]any)
		itemID := item["id"]
		switch item["type"] {
		case "function_call":
			if err := w.emit("response.function_call_arguments.done", map[string]any{"type": "response.function_call_arguments.done", "response_id": w.id, "item_id": itemID, "output_index": index, "arguments": item["arguments"]}); err != nil {
				return err
			}
		case "reasoning":
			if err := w.emit("response.reasoning_text.done", map[string]any{"type": "response.reasoning_text.done", "response_id": w.id, "item_id": itemID, "output_index": index, "content_index": 0, "text": reasoning}); err != nil {
				return err
			}
		case "message":
			if err := w.emit("response.output_text.done", map[string]any{"type": "response.output_text.done", "response_id": w.id, "item_id": itemID, "output_index": index, "content_index": 0, "text": text}); err != nil {
				return err
			}
			if err := w.emit("response.content_part.done", map[string]any{"type": "response.content_part.done", "response_id": w.id, "item_id": itemID, "output_index": index, "content_index": 0, "part": map[string]any{"type": "output_text", "text": text, "annotations": []any{}}}); err != nil {
				return err
			}
		}
		if err := w.emit("response.output_item.done", map[string]any{"type": "response.output_item.done", "response_id": w.id, "output_index": index, "item": item}); err != nil {
			return err
		}
	}
	event := "response.completed"
	if status == "incomplete" {
		event = "response.incomplete"
	}
	if err := w.emit(event, map[string]any{"type": event, "response": response}); err != nil {
		return err
	}
	// A number of OpenAI-compatible clients, including DSH, require the
	// terminal Chat Completions sentinel even when the payload uses Responses
	// lifecycle events. Keep both protocols well formed.
	if _, err := io.WriteString(w.dst, "data: [DONE]\n\n"); err != nil {
		return err
	}
	if f, ok := w.dst.(http.Flusher); ok {
		f.Flush()
	}
	return nil
}

func (w *responsesStreamWriter) startTextOutput() error {
	if w.textStarted {
		return nil
	}
	w.textStarted = true
	w.textIndex = w.nextIndex
	w.nextIndex++
	itemID := w.id + "-item"
	if err := w.emit("response.output_item.added", map[string]any{
		"type": "response.output_item.added", "response_id": w.id, "output_index": w.textIndex,
		"item": map[string]any{"id": itemID, "type": "message", "status": "in_progress", "role": "assistant", "content": []any{}},
	}); err != nil {
		return err
	}
	return w.emit("response.content_part.added", map[string]any{
		"type": "response.content_part.added", "response_id": w.id, "item_id": itemID,
		"output_index": w.textIndex, "content_index": 0,
		"part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}},
	})
}

// reasoningItemID 思考 item 的 id。按 Responses API 的惯例（rs_ 前缀）与
// 正文 item（<resp>-item）区分开，客户端可独立追踪两类 item。
func (w *responsesStreamWriter) reasoningItemID() string {
	return w.id + "-reasoning"
}

// startReasoningOutput 首个 reasoning_content 片段到达时发出思考 item 的
// added 事件（正文 item 的镜像逻辑）。思考通常先于正文，谁先到达谁占
// 较小的 output_index。
func (w *responsesStreamWriter) startReasoningOutput() error {
	if w.reasoningStarted {
		return nil
	}
	w.reasoningStarted = true
	w.reasoningIndex = w.nextIndex
	w.nextIndex++
	return w.emit("response.output_item.added", map[string]any{
		"type": "response.output_item.added", "response_id": w.id, "output_index": w.reasoningIndex,
		"item": map[string]any{"id": w.reasoningItemID(), "type": "reasoning", "status": "in_progress", "summary": []any{}, "content": []any{}},
	})
}

func (w *responsesStreamWriter) emit(event string, v map[string]any) error {
	raw, _ := json.Marshal(v)
	if !w.started {
		upstream.CopyResponseIDHeaders(w.dst.Header(), w.header)
		w.dst.Header().Set("Content-Type", "text/event-stream")
		w.dst.Header().Set("Cache-Control", "no-cache")
		w.dst.Header().Set("X-Accel-Buffering", "no")
		w.dst.WriteHeader(http.StatusOK)
		w.started = true
	}
	if _, err := fmt.Fprintf(w.dst, "event: %s\ndata: %s\n\n", event, raw); err != nil {
		return err
	}
	if f, ok := w.dst.(http.Flusher); ok {
		f.Flush()
	}
	return nil
}

func (h *Handler) chatCompletions(w http.ResponseWriter, r *http.Request) {
	body, tooLarge, err := h.readRequestBody(r)
	if tooLarge {
		writeOpenAIError(w, http.StatusRequestEntityTooLarge, "request_too_large",
			fmt.Sprintf("request body exceeds %d MB limit", h.currentMaxRequestBody()/1_000_000))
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
	stream, _ := bodyDoc["stream"].(bool)

	// 请求级统计：出口即打一行表格日志（任何路径都会走到）。
	passthrough := h.requestPassthrough(r)
	st := newChatStatWithOptions(time.Now(), bodyDoc, stream, h.cfg.MetricsStore, h.cfg.RequestLogStore, h.currentCreditPolicy(), passthrough, r.URL.Path)
	st.completionStore = h.cfg.CompletionStore
	st.trafficResult, _ = r.Context().Value(trafficResultKey{}).(*trafficResult)
	// 影子扣减：成功请求的真实费用（upstream usage.credit 或费率估算）
	// 实时回写账号池，weightOf 的有效余额因子据此均衡组内消耗。
	if h.cfg.Pool != nil {
		st.spendHook = h.cfg.Pool.SpendCredits
	}
	defer st.done()
	defer captureChatStat(r.Context(), st)
	defer finishPlaygroundStat(r, st)
	captureNormalized(r.Context(), body)
	// The upstream client canonicalizes public aliases before sending the body.
	// Use the same canonical ID for model-level routing/cooldowns so a limit
	// learned from kimi-k3-1 also applies to the upstream kimi-k3 request.
	routeModel := upstream.NormalizeModelID(st.model)

	tried := map[string]bool{}
	var lastErr error
	var lastKind upstream.ErrKind

	if h.cfg.Upstream == nil {
		writeOpenAIError(w, http.StatusServiceUnavailable, "no_healthy_account", "upstream client is not configured")
		st.status = http.StatusServiceUnavailable
		return
	}
	resolved, identityErr := h.resolveSession(bodyDoc, r)
	if identityErr != nil {
		if errors.Is(identityErr, upstream.ErrInvalidToolHistory) {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_tool_history", "tool call history is incomplete or out of sequence")
			st.status = http.StatusBadRequest
			setRequestError(st, "invalid_tool_history", "tool call history is incomplete or out of sequence")
			return
		}
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", identityErr.Error())
		st.status = http.StatusBadRequest
		return
	}
	r = withRequestSession(r, resolved)
	if h.cfg.Upstream.SharedConversationTrace {
		r = r.WithContext(upstream.WithChatTrace(r.Context(), resolved.Identity.Key))
	}
	preparedBody, err := h.preparePromptBody(bodyDoc, r)
	if err != nil {
		if errors.Is(err, upstream.ErrInvalidToolHistory) {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_tool_history", "tool call history is incomplete or out of sequence")
			st.status = http.StatusBadRequest
			setRequestError(st, "invalid_tool_history", "tool call history is incomplete or out of sequence")
			return
		}
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		st.status = http.StatusBadRequest
		setRequestError(st, "invalid_request", err.Error())
		return
	}
	scopeAllow := h.allowSet(scopeFromRequest(r))
	route := h.beginResolvedChatRoute(r, resolved.Identity, routeModel, bodyDoc, scopeAllow)
	defer route.log(st)

	// 在途租约：成功选中即占名额；函数出口（含成功 return 与 panic）统一释放。
	var heldUID string
	defer func() {
		if heldUID != "" {
			route.release(heldUID)
		}
	}()
	releaseHeld := func() {
		if heldUID != "" {
			route.release(heldUID)
			heldUID = ""
		}
	}
	// Failed attempts release capacity; only a genuine health transition
	// permits migration. Busy/transport retries preserve the primary.
	fail := func(uid string) {
		st.finishTrafficAttempt(traffic.Counters{Completed: 1, Failures: 1, CreditUnknownRequests: 1})
		releaseHeld()
	}

	for i := 0; i < h.cfg.MaxRotate; i++ {
		if scopeFromRequest(r).kind == "playground" {
			scopeAllow = h.allowSet(scopeFromRequest(r))
		}
		acct, routeErr := route.acquire(r.Context(), tried, scopeAllow)
		if routeErr != nil {
			writeOpenAIError(w, http.StatusRequestTimeout, "request_cancelled", routeErr.Error())
			st.status = http.StatusRequestTimeout
			setRequestError(st, "request_cancelled", routeErr.Error())
			return
		}
		if acct == nil {
			st.status = http.StatusServiceUnavailable
			break
		}
		if scopeFromRequest(r).kind == "playground" && !h.allowSet(scopeFromRequest(r))[acct.UID] {
			route.release(acct.UID)
			writeOpenAIError(w, http.StatusConflict, "account_scope_changed", "selected account scope changed; reload options and retry")
			st.status = http.StatusConflict
			return
		}
		st.uid = acct.UID
		st.region = acct.Region()
		tried[acct.UID] = true

		// Selection and reservation are atomic; retries are reserved for actual
		// upstream failures rather than races over the last account slot.
		heldUID = acct.UID

		// token 临近过期 → 先 refresh（失败冷却换号）
		if acct.NeedsRefresh(h.cfg.RefreshSkew) {
			if err := h.cfg.Upstream.RefreshToken(acct); err != nil {
				lastErr = err
				var ue *upstream.Error
				switch {
				case errors.As(err, &ue) && (ue.Kind == upstream.ErrSessionDead || ue.Kind == upstream.ErrAccountDisabled):
					h.cfg.Pool.Disable(acct.UID, "refresh rejected: "+ue.Kind.String())
				case errors.As(err, &ue) && ue.Kind == upstream.ErrUnauthorized:
					// The refresh itself was rejected; isolate without immediately
					// sending the same refresh a second time in the background.
					if id, ok := h.cfg.Pool.BeginAuthRecovery(acct, authRecoveryCooldown); ok {
						h.cfg.Pool.FinishAuthRecovery(acct, id, "")
					}
				case errors.Is(err, upstream.ErrNoProxyNode):
					// 代理池没有可用节点：换号重试（别的 region 可能还有节点），
					// 但不喂熔断——账号本身没问题，代理恢复后应立即可用。
				default:
					h.cfg.Pool.NoteError(acct.UID)
				}
				fail(acct.UID)
				continue
			}
			if err := acct.SaveAtomic(); err != nil {
				// 刷新成功但落盘失败：下次启动会用旧 token，必须暴露
				log.Printf("chat refresh uid=%s: save auth failed: %v", acct.UID, err)
			}
		}

		// 时长策略按请求类型分流：流式走 Stream（默认不限总时长 + 守空闲），
		// 非流式仍用整个请求的上限。二者语义不同，不能共用一个超时。
		policy := h.cfg.Upstream.RequestPolicy(stream)
		sent := time.Now()
		attemptCtx := h.beginTrafficAttempt(r.Context(), st, acct.UID, acct.Nickname, sent)
		attemptCtx = captureAttemptContext(attemptCtx, acct.UID)
		rc, status, respBody, upstreamHeaders, terr := h.cfg.Upstream.ChatStreamPreparedWithPolicy(attemptCtx, acct, preparedBody, policy)
		upstream.CopyResponseIDHeaders(w.Header(), upstreamHeaders)
		upstreamHeaderID := upstream.ResponseIDFromHeader(upstreamHeaders)
		if upstreamHeaderID != "" {
			st.id = upstreamHeaderID
		}
		if terr != nil {
			// 网络层抖动：只换号，不喂熔断计数（传输层错误对连续失败连坐熔断过于严苛）。
			// 上游 client 已打 transport error 日志。
			st.status = http.StatusServiceUnavailable
			setRequestError(st, "transport_error", terr.Error())
			lastErr = terr
			fail(acct.UID)
			continue
		}
		if status >= 400 {
			if h.cfg.PromptGuard != nil && promptguard.IsBlocked(status, respBody) {
				h.capturePrompt(routeModel, acct.UID, body, bodyDoc, scopeFromRequest(r), scopeAllow)
			}
			st.status = status
			bodyText := string(respBody)
			kind := upstream.Classify(status, bodyText)
			lastKind = kind
			setRequestError(st, kind.String(), bodyText)
			lastErr = &upstream.Error{Kind: kind, Status: status, Msg: bodyText}
			h.applyErrorPolicy(acct.UID, routeModel, kind, bodyText)
			if kind == upstream.ErrAccountDisabled {
				// An explicit account restriction is a stop signal for this
				// request. Do not expose another account to the same payload.
				fail(acct.UID)
				writeOpenAIError(w, status, "upstream_account_restricted", bodyText)
				setRequestError(st, "upstream_account_restricted", bodyText)
				return
			}
			if kind == upstream.ErrUnauthorized {
				h.recoverUnauthorized(acct)
				fail(acct.UID)
				continue
			}
			if kind == upstream.ErrRiskFlag {
				// 11140 账号级风控：账号侧已喂连续计数（达阈值自动 Disable）。
				// 这里换号重试——被标记的号对任何内容都失败，但健康号
				// 可能只是该内容触发审核，换号即活。不 break：单号 11140
				// 不应终结整个客户端请求。
				fail(acct.UID)
				continue
			}
			if kind == upstream.ErrClient {
				// 确定性 body 级 4xx（11128 首条须 system、11101 tool_choice 形态、
				// 11148 工具序列断裂等）：同一 body 换号重发必然复现同样错误，
				// 还会在上游按会话累积状态的场景下进一步污染会话。直接透传，
				// 让客户端看到真实原因。账号侧不罚（applyErrorPolicy 对 ErrClient
				// 本就只换号不喂熔断）。
				break
			}
			fail(acct.UID)
			continue
		}
		if h.cfg.PromptGuard != nil && rc != nil {
			rc = &promptErrorReader{ReadCloser: rc, blocked: func() { h.capturePrompt(routeModel, acct.UID, body, bodyDoc, scopeFromRequest(r), scopeAllow) }}
		}
		if stream {
			// 流式：透传结束后立即关闭上游 body，避免 defer 在轮转场景下堆积 fd。
			st.status = http.StatusOK
			stats := newChatStatsReaderSince(rc, st.start)
			streamErr := upstream.StreamWithOptionsAndID(w, stats, passthrough, upstreamHeaderID)
			st.ttfb = stats.TTFB()
			st.toks, _ = stats.Tokens()
			st.inputTokens, st.toks, st.totalTokens, st.cacheRead, st.cacheWrite, st.toolCalls = stats.UsageStats()
			st.trafficCacheKnown = stats.CacheUsageKnown()
			if _, ok := stats.Tokens(); !ok {
				st.toks = -1
			}
			if credits, ok := stats.CreditUsage(); ok {
				st.creditsConsumed = credits
				st.creditSource = "upstream"
			}
			if responseID := stats.ResponseID(); responseID != "" {
				st.id = responseID
			}
			rc.Close()
			if streamErr != nil {
				st.status = http.StatusBadGateway
				setRequestError(st, "upstream_stream_error", streamErr.Error())
				log.Printf("chat_stream model=%s: %v", st.model, streamErr)
				return
			}
			h.cfg.Pool.NoteSuccess(acct.UID)
			route.success(st, sent, stats.CacheUsageKnown())
			st.status = http.StatusOK
			st.errorCode = ""
			st.errorMessage = ""
			return
		}
		resp, err := upstream.AggregateWithID(rc, upstreamHeaderID)
		rc.Close()
		if err != nil {
			// 上游流解析失败：客户端还没看到任何输出，回 502 并告知原因。
			writeOpenAIError(w, http.StatusBadGateway, "upstream_parse", err.Error())
			st.status = http.StatusBadGateway
			setRequestError(st, "upstream_parse", err.Error())
			return
		}
		usageStats(resp, st)
		st.trafficCacheKnown = cacheUsagePresent(resp)
		if responseID := upstream.ResponseID(resp); responseID != "" {
			st.id = responseID
			if w.Header().Get("X-Request-Id") == "" {
				w.Header().Set("X-Request-Id", responseID)
			}
		}
		writeJSON(w, http.StatusOK, resp)
		h.cfg.Pool.NoteSuccess(acct.UID)
		route.success(st, sent, cacheUsagePresent(resp))
		st.status = http.StatusOK
		st.errorCode = ""
		st.errorMessage = ""
		st.toks = completionTokens(resp)
		return
	}
	if finishPlaygroundError(w, r, st, lastErr) {
		return
	}
	// A deterministic upstream 4xx (for example code=11128, which means the
	// first message must be system) is a request error, not an account-pool
	// outage. Preserve that status after rotation so clients can act on the
	// actual cause instead of receiving a misleading 503/no_healthy_account.
	if lastErr != nil && lastKind == upstream.ErrClient {
		if ue, ok := lastErr.(*upstream.Error); ok && ue.Status >= 400 && ue.Status < 500 {
			writeOpenAIError(w, ue.Status, "upstream_client_error", ue.Msg)
			st.status = ue.Status
			setRequestError(st, "upstream_client_error", ue.Msg)
			return
		}
	}
	msg := "all accounts unavailable (cooling/disabled)"
	if lastErr != nil {
		msg += ": " + lastErr.Error()
	}
	writeOpenAIError(w, http.StatusServiceUnavailable, "no_healthy_account", msg)
	st.status = http.StatusServiceUnavailable
	setRequestError(st, "no_healthy_account", msg)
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
