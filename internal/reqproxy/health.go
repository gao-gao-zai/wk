// Health：周期测速 + 摘除联动（设计文档 3.4）。
//
// 测速目标按账号 region：cn → copilot.tencent.com，global → workbuddy.ai。
// 测速路径：为节点开临时内核出站 → 经本地端口发 HEAD 请求 → 记录首字节延迟 → 拆除。
// Manager 使用独立临时通道，避免共享槽位的逻辑端口被误作本地监听端口。
package reqproxy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"time"

	"workbuddy2api/internal/lifecycle"
)

func mustParseURL(raw string) *url.URL {
	u, _ := url.Parse(raw)
	return u
}

var errProbeUnavailable = errors.New("无测速通道")

// HealthConfig 测速参数。
type HealthConfig struct {
	Interval          time.Duration     // 周期，默认 15m
	Timeout           time.Duration     // 单次，默认 5s
	UnhealthyCooldown time.Duration     // 摘除冷却，默认 10m
	RegionTargets     map[string]string // region → 测速 URL
}

// DefaultHealthConfig 默认参数。
func DefaultHealthConfig() HealthConfig {
	return HealthConfig{
		Interval:          15 * time.Minute,
		Timeout:           5 * time.Second,
		UnhealthyCooldown: 10 * time.Minute,
		RegionTargets: map[string]string{
			"cn":     "https://copilot.tencent.com",
			"global": "https://www.workbuddy.ai",
		},
	}
}

// Health 周期测速器。
type Health struct {
	cfg     HealthConfig
	pool    *Pool
	dial    TempPortDialer // 临时通道：为节点取一个可测的本地端口
	after   func()         // 每轮结束后回调（Manager 注入：预热未绑定账号）
	client  *http.Client
	mu      sync.Mutex
	roundMu sync.Mutex // RunOnce 串行化：周期轮与手动轮绝不并发（临时槽位 tag 冲突 + 完成语义）
	stop    chan struct{}
	done    chan struct{}

	// skipRound 返回 true 时本轮跳过（自动首字测速开启后 HEAD 让位）。
	// nil = 永不让位。每拍（含启动首轮）都会询问。
	skipRound func() bool
}

// TempPortDialer 为测速提供节点的本地端口。
// 已有槽位指向该节点 → 返回槽位端口；否则临时开通道（测试用 stub）。
type TempPortDialer interface {
	// TempPort 返回该节点可用的本地端口，用完调 Release。
	TempPort(node NodeSpec, region string) (port int, release func(), err error)
}

// NewHealth 构建测速器。dial 为 nil 时只用槽位端口（保守）。
func NewHealth(cfg HealthConfig, pool *Pool, dial TempPortDialer) *Health {
	if cfg.Interval <= 0 {
		cfg.Interval = 15 * time.Minute
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 5 * time.Second
	}
	if cfg.UnhealthyCooldown <= 0 {
		cfg.UnhealthyCooldown = 10 * time.Minute
	}
	return &Health{
		cfg:  cfg,
		pool: pool,
		dial: dial,
		client: &http.Client{
			Timeout: cfg.Timeout,
			// 禁止跟随重定向：只测首连接
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		stop: make(chan struct{}),
		done: make(chan struct{}),
	}
}

// SetSkipRound 注入让位判断（自动首字测速开启 → HEAD 周期轮跳过）。
func (h *Health) SetSkipRound(fn func() bool) { h.skipRound = fn }

// SetAfterRound 每轮测速结束后的回调（预热挂点）。nil = 无。
func (h *Health) SetAfterRound(fn func()) { h.after = fn }

// Start 启动周期测速。
func (h *Health) Start() {
	h.start(true)
}

func (h *Health) start(immediate bool) {
	go func() {
		defer close(h.done)
		t := time.NewTicker(h.cfg.Interval)
		defer t.Stop()
		if immediate && !h.shouldSkip() {
			h.runAutomatic() // 启动立即测一轮（首轮隔离需要数据；让位时跳过）
		}
		for {
			select {
			case <-t.C:
				if h.shouldSkip() {
					continue // 自动首字测速在管健康：HEAD 让位
				}
				h.runAutomatic()
			case <-h.stop:
				return
			}
		}
	}()
}

// shouldSkip 自动首字测速是否接管了健康维护。
func (h *Health) shouldSkip() bool {
	if h.skipRound == nil {
		return false
	}
	return h.skipRound()
}

// Stop 停止。
func (h *Health) Stop() {
	close(h.stop)
	<-h.done
}

// RunOnce 全量测速一轮（手动触发同入口）。
// 返回 (成功数, 失败数)。结束后触发 after 回调（预热）。
// roundMu 串行化：周期轮与手动按钮轮绝不并发——并发时两个轮次会对同一批
// 节点开同名 probe 槽位（tag 冲突 → 内核报错 → 探测全挂），且先结束的
// 轮次会把任务标完成，动画停了而后一轮还在跑。
func (h *Health) RunOnce() (ok, fail int) {
	return h.runOnce(context.Background())
}

// Only scheduled rounds are canceled by Stop. Manual rounds retain their full
// completion semantics, including serialization and the after callback.
func (h *Health) runAutomatic() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-h.stop:
			cancel()
		case <-done:
		}
	}()
	h.runOnce(ctx)
}

func (h *Health) runOnce(ctx context.Context) (ok, fail int) {
	done, admitted := lifecycle.Default.Enter()
	if !admitted {
		return 0, 0
	}
	defer done()
	h.roundMu.Lock()
	defer h.roundMu.Unlock()
	if ctx.Err() != nil {
		return 0, 0
	}
	targets, err := h.pool.healthTargets()
	if err != nil {
		return 0, 0
	}
	for offset := 0; offset < len(targets) && ctx.Err() == nil; offset += healthBatchSize {
		end := offset + healthBatchSize
		if end > len(targets) {
			end = len(targets)
		}
		batch := targets[offset:end]
		results := make([]healthProbeResult, len(batch))
		var wg sync.WaitGroup
		jobs := make(chan int)
		for worker := 0; worker < healthConcurrency; worker++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range jobs {
					if ctx.Err() != nil {
						continue
					}
					target := batch[i]
					started := time.Now()
					latency, probeErr := h.probeTarget(ctx, target)
					// Cancellation and local capacity failures say nothing about the exit.
					if ctx.Err() != nil || errors.Is(probeErr, errProbeUnavailable) {
						continue
					}
					results[i] = healthProbeResult{target: target, started: started, checked: time.Now(), latency: latency, err: probeErr, completed: true}
				}
			}()
		}
		for i := range batch {
			select {
			case jobs <- i:
			case <-ctx.Done():
			}
		}
		close(jobs)
		wg.Wait()
		if err := h.pool.markHealthBatch(results); err != nil {
			return ok, fail // Never prewarm from a failed authority write.
		}
		for _, result := range results {
			if !result.completed {
				continue
			}
			if result.err != nil {
				fail++
			} else {
				ok++
			}
		}
	}
	if ctx.Err() == nil && h.after != nil {
		h.after()
	}
	return
}

// probe 测单节点：经节点本地端口对 region 目标发 HEAD，量首字节延迟。
func (h *Health) probe(n Node) (int64, error) {
	target := healthProbeTarget{node: n}
	if h.dial == nil {
		targets, err := h.pool.healthTargets()
		if err != nil {
			return -1, err
		}
		for _, current := range targets {
			if current.node.ID == n.ID {
				target = current
				break
			}
		}
	}
	return h.probeTarget(context.Background(), target)
}

func (h *Health) probeTarget(ctx context.Context, t healthProbeTarget) (int64, error) {
	n := t.node
	// 节点的地区（HK/JP/...）不决定测速目标——目标按账号 region（cn/global）分；
	// 节点没有账号维度，统一按 cn 目标测（两个目标都是上游真实地址，可达性高度相关）。
	region := "cn"
	target, ok := h.cfg.RegionTargets[region]
	if !ok {
		for _, v := range h.cfg.RegionTargets {
			target = v
			break
		}
	}
	port, release, err := h.targetPort(t, region)
	if err != nil {
		return -1, fmt.Errorf("节点 %s %w: %w", n.Name, errProbeUnavailable, err)
	}
	if release != nil {
		defer release()
	}

	proxyURL := fmt.Sprintf("http://%s:%d", proxyHost(h.dial), port)
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, target, nil)
	if err != nil {
		return -1, err
	}
	client := &http.Client{
		Timeout: h.cfg.Timeout,
		Transport: &http.Transport{
			Proxy: http.ProxyURL(mustParseURL(proxyURL)),
			// 每次新连接：测的是完整握手 + 出站延迟
			DisableKeepAlives: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return -1, err
	}
	defer resp.Body.Close()
	// 任意 HTTP 状态都算连通（403/404 也说明代理通）
	return time.Since(start).Milliseconds(), nil
}

// targetPort never interprets an authoritative shared Slot.Port as a local
// listener. Manager owns the process-local kernel mapping and leases probes.
func (h *Health) targetPort(t healthProbeTarget, region string) (int, func(), error) {
	if dial, ok := h.dial.(interface {
		healthTempPort(NodeSpec, string) (int, func(), error)
	}); ok {
		return dial.healthTempPort(t.node.NodeSpec, region)
	}
	if h.dial != nil {
		return h.dial.TempPort(t.node.NodeSpec, region)
	}
	if t.port > 0 {
		return t.port, nil, nil
	}
	return 0, nil, fmt.Errorf("无临时通道")
}
