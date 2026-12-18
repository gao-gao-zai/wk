package reqproxy

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Run the same test file on both revisions with an isolated PostgreSQL and
// loopback Xray. This measures route selection, never a model response.
// The foreground cohort starts 100ms after launching a full HEAD round.
func TestProxyDispatchDuringHealth(t *testing.T) {
	if os.Getenv("WB2API_BENCH_ISOLATED") != "1" || os.Getenv("WB2API_PROXY_REPLAY") != "1" {
		t.Skip("opt-in isolated proxy replay")
	}
	s := proxyCoordinator(t)
	up := fakeUpstream(t, "ok")
	defer up.Close()
	st := DefaultState()
	st.Enabled = true
	nodes := map[string]*Node{}
	for i := 0; i < 230; i++ {
		n := httpNodeSpec(fmt.Sprintf("local-%03d", i), strings.TrimPrefix(up.URL, "http://"))
		n.GroupID = DefaultProxyGroupID
		nodes[n.ID] = &Node{NodeSpec: n, Probed: true}
	}
	if err := s.Update(context.Background(), "reqproxy/runtime", func(json.RawMessage) (json.RawMessage, error) {
		return json.Marshal(sharedSnapshot{State: st, Nodes: nodes})
	}); err != nil {
		t.Fatal("seed failed")
	}
	k, err := NewKernelAt("127.0.0.27")
	if err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.StateFile = filepath.Join(t.TempDir(), "state.json")
	m, err := NewSharedManager(cfg, k, s, "127.0.0.27", false)
	if err != nil {
		k.Close()
		t.Fatal(err)
	}
	defer m.Close()
	const workers = 8
	selectRoute := func(i int) bool {
		u, err := m.DialProxy(fmt.Sprint("local-", i), "cn")
		if err != nil || u == nil {
			return false
		}
		port, _ := strconv.Atoi(u.Port())
		_, _, group, _, ok := m.RouteAtPort(port)
		return ok && group == DefaultProxyGroupID
	}
	for i := 0; i < workers; i++ {
		if !selectRoute(i) {
			t.Fatal("warm-up failed")
		}
	}
	h := NewHealth(HealthConfig{RegionTargets: map[string]string{"cn": up.URL}}, m.pool, m)
	var ok, fail int
	start := time.Now()
	done := make(chan struct{})
	go func() {
		defer close(done)
		ok, fail = h.RunOnce()
	}()
	time.Sleep(100 * time.Millisecond)
	var wg sync.WaitGroup
	var latencies [workers * 5]time.Duration
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				at := time.Now()
				if !selectRoute(i) {
					t.Error("route selection failed")
					return
				}
				latencies[j*workers+i] = time.Since(at)
			}
		}()
	}
	wg.Wait()
	<-done
	if ok+fail != len(nodes) || m.SharedError() != nil {
		t.Fatal("round incomplete or authority fenced")
	}
	sort.Slice(latencies[:], func(i, j int) bool { return latencies[i] < latencies[j] })
	t.Logf("replay n=%d p50_ms=%d p95_ms=%d max_ms=%d combined_ms=%d head_ok=%d head_failed=%d",
		len(latencies), latencies[19].Milliseconds(), latencies[37].Milliseconds(), latencies[39].Milliseconds(), time.Since(start).Milliseconds(), ok, fail)
}
