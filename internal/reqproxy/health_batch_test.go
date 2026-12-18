package reqproxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

type localHealthDial int

func (d localHealthDial) TempPort(NodeSpec, string) (int, func(), error) { return int(d), nil, nil }

func TestHealthBatchBoundedAndStale(t *testing.T) {
	p := newTestPool(t)
	defer p.store.Close()
	var nodes []NodeSpec
	for i := 0; i < 35; i++ {
		nodes = append(nodes, probedNode(fmt.Sprint(i)))
	}
	p.SetNodes(nodes)
	var live, peak, hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := live.Add(1)
		defer live.Add(-1)
		hits.Add(1)
		for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
		}
		time.Sleep(6 * time.Millisecond)
		w.WriteHeader(204)
	}))
	defer srv.Close()
	h := NewHealth(HealthConfig{RegionTargets: map[string]string{"cn": "http://example.invalid"}}, p, localHealthDial(srv.Listener.Addr().(*net.TCPAddr).Port))
	if ok, failed := h.RunOnce(); ok != len(nodes) || failed != 0 || hits.Load() != int64(len(nodes)) || peak.Load() > healthConcurrency {
		t.Fatalf("ok=%d fail=%d hits=%d peak=%d", ok, failed, hits.Load(), peak.Load())
	}
	targets, err := p.healthTargets()
	if err != nil {
		t.Fatal(err)
	}
	x, y := targets[0], targets[1]
	started := time.Now().Add(-time.Second)
	p.mu.Lock()
	p.nodes[x.node.ID].Spec["host"] = "changed.invalid"
	before := p.store.st.Health[x.node.ID].CheckedAt
	p.mu.Unlock()
	p.MarkProbed(y.node.ID, 987, nil)
	p.markHealthBatch([]healthProbeResult{
		{target: x, started: started, checked: time.Now(), latency: 999, completed: true},
		{target: y, started: started, checked: time.Now(), latency: 111, completed: true},
	})
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.store.st.Health[x.node.ID].CheckedAt.Equal(before) || p.store.st.Health[y.node.ID].LatencyMs != 987 {
		t.Fatal("late batch overwrote a replacement or fresher result")
	}
}
func TestHealthBatchStopCancelsWithoutPenalties(t *testing.T) {
	p := newTestPool(t)
	defer p.store.Close()
	p.SetNodes([]NodeSpec{probedNode("a")})
	started := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { started <- struct{}{}; <-r.Context().Done() }))
	defer srv.Close()
	h := NewHealth(HealthConfig{RegionTargets: map[string]string{"cn": "http://example.invalid"}, Timeout: time.Minute}, p, localHealthDial(srv.Listener.Addr().(*net.TCPAddr).Port))
	h.Start()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		h.Stop()
		t.Fatal("not started")
	}
	stopped := make(chan struct{})
	go func() { h.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("stop did not cancel probe")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if obs := p.store.st.Health["a"]; obs != nil && obs.FailStreak != 0 {
		t.Fatal("cancellation counted as failure")
	}
}

type noHealthPort struct{}

func (noHealthPort) TempPort(NodeSpec, string) (int, func(), error) {
	return 0, nil, errors.New("no local port")
}

func TestHealthLocalCapacityDoesNotPenalizeNode(t *testing.T) {
	p := newTestPool(t)
	defer p.store.Close()
	p.SetNodes([]NodeSpec{probedNode("a")})
	h := NewHealth(DefaultHealthConfig(), p, noHealthPort{})
	for range 3 {
		if ok, failed := h.RunOnce(); ok != 0 || failed != 0 {
			t.Fatal("local port failure counted as a probe")
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if obs := p.store.st.Health["a"]; obs != nil && obs.FailStreak != 0 {
		t.Fatal("local capacity failure penalized a node")
	}
}

func TestSharedRequestTransactionsAndBatchedHealth(t *testing.T) {
	s := proxyCoordinator(t)
	st := DefaultState()
	st.Enabled = true
	nodes := map[string]*Node{}
	for i := 0; i < 230; i++ {
		n := probedNode(fmt.Sprintf("node-%03d", i))
		n.GroupID = DefaultProxyGroupID
		nodes[n.ID] = &Node{NodeSpec: n, Probed: true}
	}
	if err := s.Update(context.Background(), "reqproxy/runtime", func(json.RawMessage) (json.RawMessage, error) {
		return json.Marshal(sharedSnapshot{State: st, Nodes: nodes})
	}); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.StateFile = filepath.Join(t.TempDir(), "state.json")
	k, err := NewKernelAt("127.0.0.24")
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewSharedManager(cfg, k, s, "127.0.0.24", false)
	if err != nil {
		k.Close()
		t.Fatal(err)
	}
	defer m.Close()
	var calls atomic.Int64
	m.pool.mu.local.Lock()
	m.pool.mu.onSharedBegin = func() { calls.Add(1) }
	m.pool.mu.local.Unlock()
	u, err := m.DialProxy("a", "cn")
	if err != nil || u == nil {
		t.Fatal("dial", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("cold install transactions=%d", calls.Load())
	}
	calls.Store(0)
	u, err = m.DialProxy("a", "cn")
	if err != nil || u == nil {
		t.Fatal("warm dial", err)
	}
	port, _ := strconv.Atoi(u.Port())
	id, _, group, _, ok := m.RouteAtPort(port)
	if !ok || group != DefaultProxyGroupID || id == "" || calls.Load() != 2 {
		t.Fatalf("bad identity or transaction count: %v %d", ok, calls.Load())
	}
	calls.Store(0)
	targets, err := m.pool.healthTargets()
	if err != nil || len(targets) != 230 {
		t.Fatal("targets", err, len(targets))
	}
	for i := 0; i < len(targets); i += healthBatchSize {
		var batch []healthProbeResult
		for _, target := range targets[i:min(i+healthBatchSize, len(targets))] {
			if target.port != 0 {
				t.Fatal("shared port treated as local listener")
			}
			batch = append(batch, healthProbeResult{target: target, started: time.Now(), checked: time.Now(), latency: 10, completed: true})
		}
		if err := m.pool.markHealthBatch(batch); err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 16 || m.SharedError() != nil {
		t.Fatalf("health transactions=%d err=%v", calls.Load(), m.SharedError())
	}
	calls.Store(0)
	if m.fixupUnhealthySlots() != 0 || calls.Load() != 1 {
		t.Fatalf("healthy fixup transactions=%d", calls.Load())
	}
	raw, err := s.View(t.Context(), "reqproxy/runtime")
	var snap sharedSnapshot
	if err != nil || json.Unmarshal(raw, &snap) != nil || len(snap.State.Health) != 230 || len(snap.State.Bindings) != 1 {
		t.Fatal("lost bindings or health")
	}
	// A delayed request must not undo a same-ID subscription update.
	old, err := m.selectRequestProxy("a", "cn")
	if err != nil {
		t.Fatal(err)
	}
	m.pool.mu.Lock()
	m.pool.nodes[old.node.ID].Name = "updated"
	m.pool.mu.Unlock()
	if _, err := m.DialProxy("a", "cn"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.installRequestRoute("a", old); !errors.Is(err, ErrNoNode) {
		t.Fatal("stale route reinstalled", err)
	}
	if err := m.countSelectedRequest("a", old); !errors.Is(err, ErrNoNode) {
		t.Fatal("stale route counted as current", err)
	}
	if _, name, _, _, ok := m.RouteAtPort(port); !ok || name != "updated" {
		t.Fatal("stale route reverted the kernel target")
	}
	m.pool.mu.local.Lock()
	m.pool.mu.fenced = errors.New("test authority failure")
	m.pool.mu.local.Unlock()
	if _, err := m.pool.healthTargets(); err == nil {
		t.Fatal("fenced health snapshot was accepted")
	}
	if err := m.pool.markHealthBatch([]healthProbeResult{{target: targets[0], completed: true}}); err == nil {
		t.Fatal("fenced health update was accepted")
	}
	if u, err := m.DialProxy("a", "cn"); u != nil || err == nil {
		t.Fatal("fenced manager allowed routing")
	}
}
