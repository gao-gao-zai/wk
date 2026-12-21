package reqproxy

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func quotaPool(t *testing.T, limit int, separate bool) *Pool {
	t.Helper()
	p := newTestPool(t)
	p.store.Update(func(s *State) {
		s.Enabled = true
		s.Rules.SeparateProviderCounts = separate
		s.Rules.AccountsPerNode = limit
	})
	p.SetNodes([]NodeSpec{probedNode("a")})
	return p
}

func quotaAssign(t *testing.T, p *Pool, uid string) string {
	t.Helper()
	if port, _, err := p.Assign(uid, "cn"); err != nil || port == 0 {
		t.Fatalf("assign %q: port %d err %v", uid, port, err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.bindngs[uid].SlotID
}

func TestProviderQuotaLegacyKeys(t *testing.T) {
	for uid, want := range map[string]string{
		"abc": "workbuddy", "raccoon-user": "workbuddy", "ca": "workbuddy",
		"codearts-loginx": "workbuddy", "ca_synthetic": "codearts",
		"codearts-login": "codearts", "codearts-login-test": "codearts",
		"raccoon/ca_42": "raccoon", "raccoon/42": "raccoon",
	} {
		if got := BindingProvider(uid); got != want {
			t.Errorf("provider(%q) = %s, want %s", uid, got, want)
		}
	}
	var legacy Rules
	if err := json.Unmarshal([]byte(`{"accounts_per_node":1}`), &legacy); err != nil || legacy.SeparateProviderCounts {
		t.Fatal("legacy rules must share capacity")
	}
	p := quotaPool(t, 1, false)
	if quotaAssign(t, p, "wb") == quotaAssign(t, p, "raccoon/rc") {
		t.Fatal("shared mode exceeded cap")
	}
}

func TestProviderQuotaDialProxy(t *testing.T) {
	p := quotaPool(t, 1, true)
	m := &Manager{store: p.store, pool: p}
	dial := func(uid string) string {
		t.Helper()
		u, err := m.DialProxy(uid, "cn")
		if err != nil || u == nil || u.Port() == "" {
			t.Fatalf("DialProxy(%q) = %v, %v", uid, u, err)
		}
		return u.Port()
	}
	first := dial("wb-one")
	if dial("raccoon/one") != first || dial("ca_one") != first {
		t.Fatal("different providers did not share the first slot")
	}
	if dial("wb-two") == first || dial("wb-one") != first {
		t.Fatal("request routing exceeded quota or moved an existing binding")
	}
}

func TestProviderQuotaIsolationAndToggle(t *testing.T) {
	p := quotaPool(t, 1, true)
	id := quotaAssign(t, p, "wb")
	for _, uid := range []string{"ca_x", "raccoon/rc"} {
		if quotaAssign(t, p, uid) != id {
			t.Fatalf("%s was blocked by another provider", uid)
		}
	}
	if quotaAssign(t, p, "raccoon/rc2") == id || quotaAssign(t, p, "codearts-login-test") == id {
		t.Fatal("same provider overflow")
	}
	p.store.Update(func(s *State) { s.Rules.SeparateProviderCounts = false })
	if quotaAssign(t, p, "wb") != id || quotaAssign(t, p, "raccoon/rc") != id {
		t.Fatal("mode change moved an existing binding")
	}
	if quotaAssign(t, p, "wb2") == id {
		t.Fatal("shared mode added an account to an already full slot")
	}
	if _, empty := p.UnbindAccount("wb"); empty {
		t.Fatal("slot with other providers was reclaimed")
	}
	p.store.Update(func(s *State) { s.Rules.SeparateProviderCounts = true })
	if !p.matchImportSlot("wb3", "cn", id, nil, true, 0) || p.matchImportSlot("wb4", "cn", id, nil, true, 0) {
		t.Fatal("released capacity must be available only once")
	}
}

func TestProviderQuotaImportAndSharedBudget(t *testing.T) {
	p := quotaPool(t, 2, true)
	id := quotaAssign(t, p, "wb1")
	quotaAssign(t, p, "wb2")
	for n, want := range []bool{true, true, false} {
		if got := p.matchImportSlot("raccoon/test", "cn", id, nil, false, n); got != want {
			t.Fatalf("pending %d: %v, want %v", n, got, want)
		}
	}
	if len(p.bindngs) != 2 || !p.matchImportSlot("raccoon/one", "cn", id, nil, true, 0) ||
		!p.matchImportSlot("raccoon/two", "cn", id, nil, true, 0) ||
		p.matchImportSlot("raccoon/three", "cn", id, nil, true, 0) {
		t.Fatal("preview mutated bindings or commit overbooked")
	}
	p.store.Update(func(s *State) { s.Rules.AccountsPerNode = 0 })
	if !p.matchImportSlot("raccoon/three", "cn", id, nil, true, 0) {
		t.Fatal("zero must remove the account cap")
	}
	for i := 0; i < 600; i++ {
		p.CountRequest("wb1")
	}
	if p.matchImportSlot("ca_idle", "cn", id, nil, false, 0) || quotaAssign(t, p, "ca_idle") == id {
		t.Fatal("provider mode bypassed the shared traffic budget")
	}
	if p.NodeLoadsSnapshot()["a"] != 600 {
		t.Fatal("physical node request counts changed")
	}
}

func TestProviderQuotaCannotReuseUnhealthySlot(t *testing.T) {
	p := quotaPool(t, 1, true)
	original := quotaAssign(t, p, "wb")
	p.SetNodes([]NodeSpec{probedNode("a"), probedNode("b")})
	p.store.Update(func(s *State) {
		s.Health["a"] = &NodeHealth{Unhealthy: true, UnhealthyUntil: time.Now().Add(time.Hour)}
	})
	if p.matchImportSlot("raccoon/test", "cn", original, nil, false, 0) {
		t.Fatal("preview allowed an unhealthy slot")
	}
	if got := quotaAssign(t, p, "raccoon/test"); got == original || p.slots[got].NodeID != "b" {
		t.Fatal("independent quota bypassed shared node health")
	}
}

func TestProviderQuotaRankingAndRetarget(t *testing.T) {
	p := quotaPool(t, 3, true)
	p.slots["a"] = &Slot{ID: "a", NodeID: "a", Region: "cn", Port: 31080}
	p.slots["b"] = &Slot{ID: "b", NodeID: "a", Region: "cn", Port: 31081}
	p.bindngs["raccoon/one"] = Binding{SlotID: "a"}
	p.bindngs["wb1"] = Binding{SlotID: "b"}
	p.bindngs["wb2"] = Binding{SlotID: "b"}
	if got := quotaAssign(t, p, "raccoon/two"); got != "b" {
		t.Fatalf("tie should use same-provider occupancy, got %s", got)
	}
	p.SetGroupResolver(resolverStub{"wb1": {"pg1"}})
	p.SetNodes([]NodeSpec{{ID: "a", GroupID: "pg1"}, {ID: "b", GroupID: "pg2"}})
	markHealthy(t, p, "a", 300)
	markHealthy(t, p, "b", 1)
	if op, err := p.Retarget("b", "cn"); err != nil || op.NodeSpec.ID != "a" {
		t.Fatalf("unrestricted co-tenant relaxed another account's group: %+v %v", op, err)
	}
}

func TestProviderQuotaRebalanceAndCompact(t *testing.T) {
	t.Cleanup(func() { delete(lastMovedAt, "raccoon/migrate") })
	p := quotaPool(t, 1, true)
	p.SetNodes([]NodeSpec{probedNode("a"), probedNode("b")})
	p.slots["heavy"] = &Slot{ID: "heavy", NodeID: "a", Region: "cn", Port: 31080}
	p.slots["light"] = &Slot{ID: "light", NodeID: "b", Region: "cn", Port: 31081}
	p.bindngs["raccoon/migrate"] = Binding{SlotID: "heavy"}
	p.bindngs["wb"] = Binding{SlotID: "light"}
	seedWindow(p, "a", 3600)
	ops := p.PlanRebalance()
	if len(ops) != 1 || ops[0].ToSlot != "light" {
		t.Fatalf("unexpected plan: %+v", ops)
	}
	p.bindngs["raccoon/raced"] = Binding{SlotID: "light"}
	if n, _ := p.ApplyRebalance(ops); n != 0 {
		t.Fatal("stale plan overbooked the destination")
	}
	delete(p.bindngs, "raccoon/raced")
	if n, _ := p.ApplyRebalance(ops); n != 1 {
		t.Fatal("independent capacity was not available")
	}
	if p.bindngs["raccoon/migrate"].SlotID != "light" {
		t.Fatal("bad destination")
	}
	p.slots["other"] = &Slot{ID: "other", NodeID: "b", Region: "cn", Port: 31082}
	p.bindngs["raccoon/keep"] = Binding{SlotID: "other"}
	p.bindngs["ca_x"] = Binding{SlotID: "other", PinnedNodeID: "b"}
	p.CompactSlots()
	if p.bindngs["raccoon/keep"].SlotID == p.bindngs["raccoon/migrate"].SlotID ||
		p.bindngs["ca_x"].PinnedNodeID != "b" || p.bindngs["ca_x"].SlotID != "light" {
		t.Fatal("compact must preserve pin and independent cap")
	}
}

func TestProviderQuotaPreview(t *testing.T) {
	p := quotaPool(t, 1, true)
	for _, uid := range []string{"wb", "raccoon/one", "ca_x"} {
		quotaAssign(t, p, uid)
	}
	m := &Manager{store: p.store, pool: p}
	preview := m.PreviewRules(nil)
	if preview.SharedPerNode["cn"] != 3 || len(preview.Notes) != 0 || len(preview.SharedPerNodeByProvider) != 3 ||
		preview.SharedPerNodeByProvider["raccoon"]["cn"] != 1 {
		t.Fatalf("wrong estimate with unrestricted regions: %+v", preview)
	}
	quotaAssign(t, p, "raccoon/two")
	preview = m.PreviewRules(nil)
	if len(preview.Notes) != 1 || !strings.Contains(preview.Notes[0], "raccoon") {
		t.Fatalf("wrong provider warning: %+v", preview.Notes)
	}
	shared := p.store.st.Rules
	shared.SeparateProviderCounts = false
	if r := m.PreviewRules(&shared); len(r.Notes) != 1 || r.SharedPerNode["cn"] != 4 || r.SharedPerNodeByProvider != nil {
		t.Fatalf("wrong shared estimate: %+v", r)
	}
}

type quotaWorkBuddyRoster struct{}

func (quotaWorkBuddyRoster) UIDs() []string         { return []string{"wb"} }
func (quotaWorkBuddyRoster) RegionOf(string) string { return "cn" }

func TestProviderQuotaReassignRestoresOtherProviders(t *testing.T) {
	p := quotaPool(t, 1, false)
	m := &Manager{store: p.store, pool: p}
	m.SetAccounts(quotaWorkBuddyRoster{})
	for _, uid := range []string{"wb", "raccoon/x", "ca_y"} {
		quotaAssign(t, p, uid)
	}
	m.PinAccount("raccoon/x", "a")
	m.Update(func(s *State) { s.Rules.SeparateProviderCounts = true })
	if n, msg := m.reassignAll(); n != 3 || msg != "" {
		t.Fatalf("reassign %d %q", n, msg)
	}
	slots, bindings := m.Views()
	if len(slots) != 1 || len(bindings) != 3 {
		t.Fatalf("unexpected reassign: %d slots, %d accounts", len(slots), len(bindings))
	}
	for _, b := range bindings {
		if b.SlotID != slots[0].ID || b.Region != "cn" || (b.Pinned == "a") != (b.UID == "raccoon/x") {
			t.Fatalf("incorrect region, pin or slot: %+v", b)
		}
	}
	m.Update(func(s *State) { s.Rules.SeparateProviderCounts = false })
	if n, msg := m.reassignAll(); n != 3 || msg != "" || len(p.slots) != 3 {
		t.Fatalf("shared reassign %d %q slots %d", n, msg, len(p.slots))
	}
}

func TestReassignKeepsPinnedRouteAndRejectsInconsistentPin(t *testing.T) {
	p := quotaPool(t, 1, true)
	m := &Manager{store: p.store, pool: p}
	m.SetAccounts(quotaWorkBuddyRoster{})
	id := quotaAssign(t, p, "raccoon/x")
	quotaAssign(t, p, "wb")
	m.PinAccount("raccoon/x", "a")
	original := *p.slots[id]
	p.SetNodes([]NodeSpec{probedNode("a"), probedNode("b")})
	markHealthy(t, p, "a", 200)
	markHealthy(t, p, "b", 1)
	if n, msg := m.reassignAll(); n != 2 || msg != "" {
		t.Fatalf("reassign %d %q", n, msg)
	}
	u, err := m.DialProxy("raccoon/x", "cn")
	b := p.bindngs["raccoon/x"]
	if err != nil || u == nil || u.Port() != fmt.Sprint(original.Port) || b.PinnedNodeID != "a" ||
		b.SlotID != id || p.slots[id] == nil || p.slots[id].NodeID != "a" || p.bindngs["wb"].SlotID != id {
		t.Fatalf("pinned route changed: %v %v %+v", u, err, b)
	}
	if quotaAssign(t, p, "raccoon/y") == id {
		t.Fatal("retained occupant was not counted")
	}
	m.PinAccount("raccoon/x", "b")
	before, _ := json.Marshal(p.store.st)
	if n, msg := m.reassignAll(); n != 0 || msg == "" {
		t.Fatal("inconsistent pin accepted")
	}
	after, _ := json.Marshal(p.store.st)
	if string(before) != string(after) {
		t.Fatal("invalid pin caused a partial reset")
	}
}

func TestReassignReclaimsOnlyStaleLoginBindings(t *testing.T) {
	p := quotaPool(t, 1, true)
	m := &Manager{store: p.store, pool: p}
	m.SetAccounts(quotaWorkBuddyRoster{})
	quotaAssign(t, p, "codearts-login-live")
	original := p.bindngs["codearts-login-live"]
	for _, uid := range []string{"codearts-login", "codearts-login-old", "ca_real", "raccoon/x"} {
		quotaAssign(t, p, uid)
	}
	m.Update(func(st *State) {
		b := st.Bindings["codearts-login-old"]
		b.Since = time.Now().Add(-time.Hour)
		st.Bindings["codearts-login-old"] = b
	})
	if n, msg := m.reassignAll(); n != 4 || msg != "" {
		t.Fatalf("reassign %d %q", n, msg)
	}
	if len(p.bindngs) != 4 || p.bindngs["codearts-login-live"] != original ||
		p.bindngs["ca_real"].SlotID == "" || p.bindngs["raccoon/x"].SlotID == "" || p.bindngs["wb"].SlotID == "" {
		t.Fatalf("unexpected retained bindings: %+v", p.bindngs)
	}
}

func TestUnbindDropsOnlyLastOccupantsSlot(t *testing.T) {
	p := quotaPool(t, 1, true)
	m := &Manager{store: p.store, pool: p}
	id := quotaAssign(t, p, "wb")
	if quotaAssign(t, p, "codearts-login-live") != id {
		t.Fatal("expected shared slot")
	}
	if err := m.UnbindAccount("codearts-login-live"); err != nil || p.slots[id] == nil {
		t.Fatalf("shared slot removed: %v", err)
	}
	if err := m.UnbindAccount("wb"); err != nil || p.slots[id] != nil {
		t.Fatalf("closed slot still available: %v", err)
	}
	if _, op, err := p.Assign("codearts-login-new", "cn"); err != nil || op == nil || op.Kind != "add-slot" {
		t.Fatalf("missing new listener: %+v %v", op, err)
	}
}

func TestProviderQuotaSharedPostgres(t *testing.T) {
	db := proxyCoordinator(t)
	state := DefaultState()
	state.Rules.AccountsPerNode = 2
	state.Rules.SeparateProviderCounts = true
	node := probedNode("a")
	if err := db.Update(context.Background(), "reqproxy/runtime", func(json.RawMessage) (json.RawMessage, error) {
		return json.Marshal(sharedSnapshot{State: state, Nodes: map[string]*Node{"a": {NodeSpec: node}}})
	}); err != nil {
		t.Fatal(err)
	}
	newRelay := func(addr string) *Manager {
		cfg := DefaultConfig()
		cfg.StateFile = filepath.Join(t.TempDir(), "state.json")
		m, err := NewSharedManager(cfg, nil, db, addr, false)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(m.Close)
		return m
	}
	a := newRelay("127.0.0.31")
	b := newRelay("127.0.0.32")
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			uid := []string{"wb", "raccoon/", "ca_"}[i%3] + fmt.Sprint(i)
			m := []*Manager{a, b}[i%2]
			if port, _, err := m.pool.Assign(uid, "cn"); err != nil || port == 0 {
				t.Errorf("assign %s: %v", uid, err)
			}
		}(i)
	}
	wg.Wait()
	for _, m := range []*Manager{a, b} {
		slots, bindings := m.Views()
		if len(slots) != 2 || len(bindings) != 12 || m.SharedError() != nil {
			t.Fatalf("relays disagree: %d %d %v", len(slots), len(bindings), m.SharedError())
		}
		counts := map[[2]string]int{}
		for _, b := range bindings {
			counts[[2]string{b.SlotID, b.Provider}]++
		}
		if len(counts) != 6 {
			t.Fatalf("missing provider buckets: %v", counts)
		}
		for key, n := range counts {
			if n != 2 {
				t.Fatalf("overbooked %v: %d", key, n)
			}
		}
	}
}
