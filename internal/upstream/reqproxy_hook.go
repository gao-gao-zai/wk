// reqproxy 接入：Client 的 DialProxy 钩子 + 按账号隔离 Transport。
//
// 设计文档 3.6：账号级统一路由——绑定账号的一切上游流量走它的槽位端口。
// DialProxy == nil（模块关闭）时保留原有出口，连接池仍按账号隔离。
package upstream

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"time"

	"workbuddy2api/internal/auth"
)

// ErrNoProxyNode 代理层没有可用节点（reqproxy D4）。
// 这是池级故障：请求必须失败，但调用方不应把它记成账号的错
// （不喂熔断、不禁用）。reqproxy 侧用 errors.Is 可识别的同名错误包装进来。
var ErrNoProxyNode = errors.New("无可用代理节点")

// DialProxyFunc 返回该账号应走的本地代理（reqproxy 槽位端口）。
//
// uid: 账号 UID（绑定表索引）；region: cn|global（新槽位分域）。
// 返回 (nil, nil) = 直连（模块关闭/空池降级）；err = 无可用节点（不回退直连）。
type DialProxyFunc func(uid, region string) (*url.URL, error)

// transportCache is retained for callers of transportFor. Account requests use
// Client.connectionPools instead: a proxy URL alone is not an account identity.
type transportCache struct {
	mu    sync.Mutex
	cache map[string]*http.Transport
	used  map[string]time.Time
}

var proxyTransports = &transportCache{cache: map[string]*http.Transport{}}

// transportFor 取（或建）指向 proxy 的 Transport。proxy 为 nil 返回 nil（直连）。
func (t *transportCache) transportFor(proxy *url.URL) *http.Transport {
	if proxy == nil {
		return nil
	}
	key := proxy.String()
	now := time.Now()
	t.mu.Lock()
	if t.cache == nil {
		t.cache = map[string]*http.Transport{}
	}
	if t.used == nil {
		t.used = map[string]time.Time{}
	}
	var retired []*http.Transport
	for k, used := range t.used {
		if t.cache[k] == nil {
			delete(t.used, k)
			continue
		}
		if now.Sub(used) >= defaultConnectionPoolIdle {
			retired = append(retired, t.cache[k])
			delete(t.cache, k)
			delete(t.used, k)
		}
	}
	for k := range t.cache {
		if _, exists := t.used[k]; !exists {
			t.used[k] = now
		}
	}
	if tr, ok := t.cache[key]; ok {
		t.used[key] = now
		t.mu.Unlock()
		for _, old := range retired {
			old.CloseIdleConnections()
		}
		return tr
	}
	if len(t.cache) >= defaultConnectionPoolLimit {
		var oldestKey string
		var oldest time.Time
		for k, used := range t.used {
			if oldestKey == "" || used.Before(oldest) {
				oldestKey, oldest = k, used
			}
		}
		retired = append(retired, t.cache[oldestKey])
		delete(t.cache, oldestKey)
		delete(t.used, oldestKey)
	}
	base := cloneAccountTransport(http.DefaultTransport.(*http.Transport), proxy, true, defaultConnectionPoolIdle)
	t.cache[key] = base
	t.used[key] = now
	t.mu.Unlock()
	for _, old := range retired {
		old.CloseIdleConnections()
	}
	return base
}

// authOpt 账号的最小识别信息（从 *auth.Auth 提取，避免多处重复）。
type authOpt struct {
	uid    string
	region string
}

func authOptOf(a *auth.Auth) *authOpt {
	if a == nil {
		return nil
	}
	s := a.Snapshot()
	return &authOpt{uid: s.UID, region: authFromCredentials(s).Region()}
}

// proxyClientFor 返回该账号应使用的 http.Client 配置快照。
// 走代理时仅替换 Transport，保留 Timeout 等策略和连接池复用。
func (c *Client) proxyClientFor(a *auth.Auth) (*http.Client, error) {
	return c.proxyClientForContext(context.Background(), a)
}

type proxyObserverKey struct{}
type chatProxyDeadlineKey struct{}

// WithChatProxyDeadline limits the legacy synchronous proxy lookup only. The
// model response body has the lifetime of the original request.
func WithChatProxyDeadline(ctx context.Context, deadline time.Time) context.Context {
	return context.WithValue(ctx, chatProxyDeadlineKey{}, deadline)
}

func (c *Client) lookupRequestProxy(ctx context.Context, uid, region string) (*url.URL, error) {
	deadline, limited := ctx.Value(chatProxyDeadlineKey{}).(time.Time)
	if !limited {
		return c.DialProxy(uid, region)
	}
	wait, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if err := wait.Err(); err != nil {
		return nil, err
	}
	// DialProxy cannot be canceled halfway through a shared slot installation.
	// Only the manager and immutable identifiers may outlive a timed-out wait.
	// Bound outstanding lookups at the client's existing per-host pool size.
	c.proxyWaitOnce.Do(func() { c.proxyWaiters = make(chan struct{}, 512) })
	select {
	case c.proxyWaiters <- struct{}{}:
	case <-wait.Done():
		return nil, wait.Err()
	}
	type result struct {
		proxy *url.URL
		err   error
	}
	done := make(chan result, 1)
	go func(dial DialProxyFunc, slots chan struct{}, stopped <-chan struct{}) {
		defer func() {
			<-slots
			if recover() != nil {
				done <- result{err: errors.New("proxy lookup interrupted")}
			}
		}()
		select {
		case <-stopped:
			return
		default:
		}
		proxy, err := dial(uid, region)
		done <- result{proxy, err}
	}(c.DialProxy, c.proxyWaiters, wait.Done())
	select {
	case r := <-done:
		if err := wait.Err(); err != nil {
			return nil, err
		}
		return r.proxy, r.err
	case <-wait.Done():
		return nil, wait.Err()
	}
}

// WithProxyObserver observes only the model request carrying this context,
// after proxy selection. Maintenance calls never inherit the observer.
func WithProxyObserver(ctx context.Context, observe func(*url.URL)) context.Context {
	return context.WithValue(ctx, proxyObserverKey{}, observe)
}

// ObserveSelectedProxy lets an independent provider report its selected route
// without borrowing a Tencent credential or transport.
func ObserveSelectedProxy(ctx context.Context, proxy *url.URL) {
	if observe, ok := ctx.Value(proxyObserverKey{}).(func(*url.URL)); ok && observe != nil {
		observe(proxy)
	}
}

func (c *Client) proxyClientForContext(ctx context.Context, a *auth.Auth) (*http.Client, error) {
	if route := c.growthRouteFor(a); route != nil {
		if err := route.check(); err != nil {
			return nil, err
		}
		ObserveSelectedProxy(ctx, route.proxy)
		return c.wireClient(route.client), nil
	}
	observe, _ := ctx.Value(proxyObserverKey{}).(func(*url.URL))
	if c.DialProxy == nil {
		if observe != nil {
			observe(nil)
		}
		return c.wireClient(c.accountClientFor(c.HTTP, a, nil)), nil
	}
	ao := authOptOf(a)
	if ao == nil {
		if observe != nil {
			observe(nil)
		}
		return c.wireClient(c.accountClientFor(c.HTTP, a, nil)), nil
	}
	proxy, err := c.lookupRequestProxy(ctx, ao.uid, ao.region)
	if err != nil {
		// D4：无可用节点，调用方必须让请求失败。
		// 包一层哨兵：账号侧可以识别出"这是代理池的错"，不惩罚账号。
		return nil, fmt.Errorf("%w: %w", ErrNoProxyNode, err)
	}
	if observe != nil {
		observe(proxy)
	}
	return c.wireClient(c.accountClientFor(c.HTTP, a, proxy)), nil
}
