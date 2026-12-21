package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"workbuddy2api/internal/reqproxy"
)

func newProviderCountsHandler(t *testing.T) *Handler {
	t.Helper()
	dir := t.TempDir()
	state := reqproxy.DefaultState()
	state.Rules.SeparateProviderCounts = true
	state.Rules.SlotBudgetRPM = 137
	state.Rules.AccountsPerNode = 1
	// Keep background health maintenance from changing this static API fixture.
	state.Rules.TTFBGroup = "test-no-accounts"
	state.Rules.TTFBIntervalSeconds = 3600
	state.Rules.RegionRules = map[string][]string{"cn": {"CN"}}
	state.ManualNodes = []reqproxy.ManualNode{
		{ID: "occupied-node", Name: "occupied", Raw: "http://192.0.2.1:8080", RegionTag: "CN", GroupID: reqproxy.DefaultProxyGroupID},
		{ID: "empty-node", Name: "empty", Raw: "http://192.0.2.2:8080", RegionTag: "CN", GroupID: reqproxy.DefaultProxyGroupID},
	}
	state.Slots = []reqproxy.Slot{
		{ID: "occupied-slot", Port: 31080, NodeID: "occupied-node", Region: "cn"},
		{ID: "empty-slot", Port: 31081, NodeID: "empty-node", Region: "cn"},
	}
	for _, uid := range []string{"wb-a", "wb-b", "raccoon/rc-a", "ca_a"} {
		state.Bindings[uid] = reqproxy.Binding{SlotID: "occupied-slot"}
	}
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "reqproxy-state.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := reqproxy.NewManager(reqproxy.Config{StateFile: path, PortMin: 31080, PortMax: 31999, HealthInterval: 24 * time.Hour}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	// Synchronously rebuild manual nodes; no network is needed for imported URLs.
	if _, err := m.ImportManualNodes("http://192.0.2.3:8080", reqproxy.DefaultProxyGroupID); err != nil {
		t.Fatal(err)
	}
	return NewHandler(Config{APIKey: "admin-key", AuthDir: dir, ReqProxy: m, FrontendDir: "frontend"})
}

func proxyHTTPJSON(t *testing.T, handler http.HandlerFunc, method, body string) map[string]json.RawMessage {
	t.Helper()
	w := httptest.NewRecorder()
	handler(w, httptest.NewRequest(method, "/", strings.NewReader(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("HTTP %d: %s", w.Code, w.Body.String())
	}
	var result map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestReqProxyProviderCountResponses(t *testing.T) {
	h := newProviderCountsHandler(t)
	want := map[string]int{"workbuddy": 2, "raccoon": 1, "codearts": 1}
	assertCounts := func(raw json.RawMessage, expected map[string]int) {
		t.Helper()
		var counts map[string]int
		if err := json.Unmarshal(raw, &counts); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(counts, expected) {
			t.Fatalf("counts = %s, want %v", raw, expected)
		}
	}
	config := proxyHTTPJSON(t, h.reqproxyConfigGet, http.MethodGet, "")
	assertCounts(config["bindings_by_provider"], want)
	if string(config["bindings"]) != "4" || string(config["slots"]) != "2" {
		t.Fatalf("legacy totals changed: %v", config)
	}
	for _, tc := range []struct {
		name     string
		handler  http.HandlerFunc
		occupied string
		empty    string
		legacy   string
	}{
		{"nodes", h.reqproxyNodesGet, "occupied-node", "empty-node", "pointed_slots"},
		{"slots", h.reqproxySlotsGet, "occupied-slot", "empty-slot", "accounts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := proxyHTTPJSON(t, tc.handler, http.MethodGet, "")
			var rows []map[string]json.RawMessage
			if err := json.Unmarshal(result["data"], &rows); err != nil {
				t.Fatal(err)
			}
			seen := map[string]bool{}
			for _, row := range rows {
				var id string
				if err := json.Unmarshal(row["id"], &id); err != nil {
					t.Fatal(err)
				}
				seen[id] = true
				if id == tc.occupied {
					assertCounts(row["account_counts"], want)
				} else {
					assertCounts(row["account_counts"], map[string]int{})
				}
				if _, ok := row[tc.legacy]; !ok {
					t.Fatalf("legacy field %q missing: %v", tc.legacy, row)
				}
			}
			if !seen[tc.occupied] || !seen[tc.empty] {
				t.Fatalf("expected occupied and empty rows, got %v", seen)
			}
		})
	}
	h.cfg.ReqProxy.Update(func(st *reqproxy.State) { st.Bindings = map[string]reqproxy.Binding{} })
	config = proxyHTTPJSON(t, h.reqproxyConfigGet, http.MethodGet, "")
	assertCounts(config["bindings_by_provider"], map[string]int{})
}

func TestReqProxyRulesOldClientPreservesProviderModeAndBudget(t *testing.T) {
	h := newProviderCountsHandler(t)
	for _, tc := range []struct {
		name       string
		mode       any
		budget     any
		wantMode   bool
		wantBudget int
	}{
		{"old client", nil, nil, true, 137},
		{"explicit disable", false, nil, false, 137},
		{"omitted after disable", nil, nil, false, 137},
		{"explicit enable and budget", true, 89, true, 89},
		{"explicit zero budget", nil, 0, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := proxyHTTPJSON(t, h.reqproxyConfigGet, http.MethodGet, "")
			var rules map[string]any
			if err := json.Unmarshal(config["rules"], &rules); err != nil {
				t.Fatal(err)
			}
			delete(rules, "separate_provider_counts")
			delete(rules, "slot_budget_rpm")
			if tc.mode != nil {
				rules["separate_provider_counts"] = tc.mode
			}
			if tc.budget != nil {
				rules["slot_budget_rpm"] = tc.budget
			}
			raw, err := json.Marshal(map[string]any{"rules": rules})
			if err != nil {
				t.Fatal(err)
			}
			proxyHTTPJSON(t, h.reqproxyConfigPut, http.MethodPut, string(raw))
			config = proxyHTTPJSON(t, h.reqproxyConfigGet, http.MethodGet, "")
			var actual reqproxy.Rules
			if err := json.Unmarshal(config["rules"], &actual); err != nil {
				t.Fatal(err)
			}
			if actual.SeparateProviderCounts != tc.wantMode || actual.SlotBudgetRPM != tc.wantBudget {
				t.Fatalf("mode=%v budget=%d, want %v/%d", actual.SeparateProviderCounts, actual.SlotBudgetRPM, tc.wantMode, tc.wantBudget)
			}
		})
	}
}

func TestReqProxyRulesPreviewPreservesOmittedProviderMode(t *testing.T) {
	h := newProviderCountsHandler(t)
	for _, current := range []bool{true, false} {
		h.cfg.ReqProxy.Update(func(st *reqproxy.State) { st.Rules.SeparateProviderCounts = current })
		config := proxyHTTPJSON(t, h.reqproxyConfigGet, http.MethodGet, "")
		var rules map[string]any
		if err := json.Unmarshal(config["rules"], &rules); err != nil {
			t.Fatal(err)
		}
		delete(rules, "separate_provider_counts")
		delete(rules, "slot_budget_rpm")
		raw, err := json.Marshal(map[string]any{"rules": rules})
		if err != nil {
			t.Fatal(err)
		}
		omitted := proxyHTTPJSON(t, h.reqproxyRulesPreview, http.MethodPost, string(raw))
		rules["separate_provider_counts"] = current
		rules["slot_budget_rpm"] = 137
		raw, err = json.Marshal(map[string]any{"rules": rules})
		if err != nil {
			t.Fatal(err)
		}
		explicit := proxyHTTPJSON(t, h.reqproxyRulesPreview, http.MethodPost, string(raw))
		if !reflect.DeepEqual(omitted, explicit) {
			t.Fatalf("omitted mode differs from explicit %v: %v / %v", current, omitted, explicit)
		}
		h.cfg.ReqProxy.View(func(st *reqproxy.State) {
			if st.Rules.SeparateProviderCounts != current || st.Rules.SlotBudgetRPM != 137 {
				t.Fatal("preview changed persisted rules")
			}
		})
	}
}
