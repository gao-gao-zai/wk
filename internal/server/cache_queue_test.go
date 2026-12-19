package server

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"workbuddy2api/internal/cacheroute"
	"workbuddy2api/internal/pool"
)

func TestQueueAlternativePrefillBudget(t *testing.T) {
	now := time.Now()
	cfg := cacheroute.Config{InitialPrefillTPS: 5000}
	target := cacheroute.Plan{UID: "A", CacheTokens: 32000}
	plans := []cacheroute.Plan{target, {UID: "B", CacheTokens: 31000}}
	states := []pool.RoutingState{{UID: "A", Healthy: true}, {UID: "B", Healthy: true}}
	q := queueAlternatives(now, 5*time.Second, target, plans, cfg, states, nil)
	if !q.ColdAt.IsZero() || !q.ComparableAt.IsZero() || len(q.Comparable) != 0 {
		t.Fatalf("large prefix allowed an alternate: %+v", q)
	}
	target.CacheTokens = 24400
	plans[0], plans[1].CacheTokens = target, 24000
	q = queueAlternatives(now, 5*time.Second, target, plans, cfg, states, nil)
	if !q.ColdAt.IsZero() || q.ComparableAt.Sub(now) != 120*time.Millisecond || len(q.Comparable) != 1 || !q.Comparable[0].Related {
		t.Fatalf("expected comparable switch only: %+v", q)
	}
	target.CacheTokens = 5000
	q = queueAlternatives(now, 5*time.Second, target, nil, cfg, states, nil)
	if q.ColdAt.Sub(now) != 1120*time.Millisecond || !q.ComparableAt.IsZero() {
		t.Fatalf("lost prefill: %+v", q)
	}
	q = queueAlternatives(now, 5*time.Second, target, nil, cfg, states, map[string]bool{"B": true})
	if !q.ColdAt.IsZero() {
		t.Fatal("armed timer for excluded accounts")
	}
}

func TestCacheRouteEarlySwitchRequiresSuccess(t *testing.T) {
	const model = "deepseek-v4.1-flash"
	p := routingPool()
	p.SetMaxInFlight(1)
	p.Acquire("A")
	defer p.Release("A")
	sess := routingSession(p)
	h := newTestHandler(t, Config{Pool: p, Session: sess, CacheRouting: cacheroute.Config{WaitTimeout: 2 * time.Second}})
	req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	id := h.sessionResolver.Resolve(routeNamespace(req), map[string]any{"conversation_id": "sticky"}, map[string]any{}, req.Header)
	key := id.AccountKey(model)
	sess.Bind(key, "A")
	c := h.beginResolvedChatRoute(req, id, model, map[string]any{}, nil)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	a, err := c.acquire(ctx, nil, nil)
	if err != nil || a == nil || a.UID != "B" || c.queueReason != "early_cold_switch" || c.predicted != 0 || c.wait < 120*time.Millisecond {
		t.Fatalf("switch result %q, wait %v, err %v", c.queueReason, c.wait, err)
	}
	if err = c.release(a.UID); err != nil {
		t.Fatal(err)
	}
	if l, ok := sess.LookupLease(key); !ok || l != c.lease || l.UID != "A" {
		t.Fatal("displaced healthy primary")
	}
	awaitRouteQueue(t, p, "A", 0)
}
