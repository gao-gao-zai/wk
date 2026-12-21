// reqproxy 管理端点（设计文档 3.7）。
//
// 挂载在 /admin/reqproxy/* 下，与登录代理池的 /admin/proxy/status 完全独立。
// 敏感信息纪律：订阅 URL 脱敏（token=***）、节点凭据（uuid/password）不下发。
package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/groups"
	"workbuddy2api/internal/lifecycle"
	"workbuddy2api/internal/reqproxy"
)

// reqproxyEnabled 模块未注入时统一 503。
func (h *Handler) reqproxyEnabled(w http.ResponseWriter) bool {
	if h.cfg.ReqProxy == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "请求代理模块未启用（reqproxy 未配置）"})
		return false
	}
	return true
}

// ---- config（enabled / 规则） ----

// Older clients omit these fields when replacing the rest of the rules.
// Pointers distinguish omission from explicitly disabling a feature or budget.
type reqproxyRulesInput struct {
	reqproxy.Rules
	SeparateProviderCounts *bool `json:"separate_provider_counts"`
	SlotBudgetRPM          *int  `json:"slot_budget_rpm"`
}

func (r reqproxyRulesInput) resolved(current reqproxy.Rules) reqproxy.Rules {
	rules := r.Rules
	rules.SeparateProviderCounts = current.SeparateProviderCounts
	if r.SeparateProviderCounts != nil {
		rules.SeparateProviderCounts = *r.SeparateProviderCounts
	}
	rules.SlotBudgetRPM = current.SlotBudgetRPM
	if r.SlotBudgetRPM != nil {
		rules.SlotBudgetRPM = *r.SlotBudgetRPM
	}
	return rules
}

func (h *Handler) reqproxyConfigGet(w http.ResponseWriter, r *http.Request) {
	if !h.reqproxyEnabled(w) {
		return
	}
	h.cfg.ReqProxy.View(func(st *reqproxy.State) {
		rules := st.Rules
		counts := map[string]int{}
		for uid := range st.Bindings {
			counts[reqproxy.BindingProvider(uid)]++
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"enabled":              st.Enabled,
			"rules":                rules,
			"subscriptions":        len(st.Subscriptions),
			"manual_nodes":         len(st.ManualNodes),
			"slots":                len(st.Slots),
			"bindings":             len(st.Bindings),
			"bindings_by_provider": counts,
		})
	})
}

func (h *Handler) reqproxyConfigPut(w http.ResponseWriter, r *http.Request) {
	if !h.reqproxyEnabled(w) {
		return
	}
	var req struct {
		Enabled *bool               `json:"enabled"`
		Rules   *reqproxyRulesInput `json:"rules"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确"})
		return
	}
	if req.Rules != nil {
		// 节奏参数越界直接拒绝（Normalize 只兜旧数据，不兜手写 payload）。
		if err := reqproxy.ValidateTTFBRules(req.Rules.Rules); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
	}
	wasEnabled := false
	h.cfg.ReqProxy.View(func(st *reqproxy.State) { wasEnabled = st.Enabled })
	h.cfg.ReqProxy.Update(func(st *reqproxy.State) {
		if req.Enabled != nil {
			st.Enabled = *req.Enabled
		}
		if req.Rules != nil {
			rr := req.Rules.resolved(st.Rules)
			if rr.IncludeKeywords == nil {
				rr.IncludeKeywords = []string{}
			}
			if rr.ExcludeKeywords == nil {
				rr.ExcludeKeywords = []string{}
			}
			if rr.RegionRules == nil {
				rr.RegionRules = map[string][]string{}
			}
			rr.NormalizeTTFB()
			st.Rules = rr
		}
	})
	// 开关 false→true：立即预热（不等下一轮测速；未测速节点静态筛选
	// 通过即可分配，坏押注由首轮测速后的 fixup 修正）。
	if !wasEnabled && req.Enabled != nil && *req.Enabled {
		lifecycle.Go(h.cfg.ReqProxy.PrewarmIfDue)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---- subscriptions ----

var subTokenPattern = regexp.MustCompile(`(?i)([?&])(token|key|auth|password|pass|secret)=[^&]*`)

// maskSubURL 订阅 URL 脱敏：token 类参数值打码。
func maskSubURL(u string) string {
	return subTokenPattern.ReplaceAllString(u, "$1$2=***")
}

func hasMaskedSubURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	for name, values := range u.Query() {
		switch strings.ToLower(name) {
		case "token", "key", "auth", "password", "pass", "secret":
			for _, value := range values {
				if value == "***" {
					return true
				}
			}
		}
	}
	return false
}

func (h *Handler) reqproxySubsGet(w http.ResponseWriter, r *http.Request) {
	if !h.reqproxyEnabled(w) {
		return
	}
	h.cfg.ReqProxy.View(func(st *reqproxy.State) {
		out := make([]map[string]any, 0, len(st.Subscriptions))
		for _, s := range st.Subscriptions {
			region := ""
			for _, g := range st.ProxyGroups {
				if g.ID == s.GroupID {
					region = g.Region
				}
			}
			out = append(out, map[string]any{
				"id": s.ID, "name": s.Name, "url": maskSubURL(s.URL),
				"auto_refresh": s.AutoRefresh, "interval": s.Interval,
				"last_refreshed_at": s.LastRefreshedAt,
				"last_status":       s.LastStatus, "last_error": reqproxy.RedactDiagnostic(s.LastError),
				"group_id": s.GroupID, "region": region,
				"userinfo": s.Userinfo,
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": out})
	})
}

func (h *Handler) reqproxySubsPost(w http.ResponseWriter, r *http.Request) {
	if !h.reqproxyEnabled(w) {
		return
	}
	var req struct {
		Name        string `json:"name"`
		URL         string `json:"url"`
		AutoRefresh bool   `json:"auto_refresh"`
		Interval    string `json:"interval"`
		Region      string `json:"region"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确"})
		return
	}
	if strings.TrimSpace(req.Name) == "" || strings.TrimSpace(req.URL) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name 和 url 必填"})
		return
	}
	if req.Region != groups.RegionCN && req.Region != groups.RegionGlobal && req.Region != groups.RegionAll {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "新建订阅必须指定区域（cn、global 或 all）：订阅节点将归入对应区域的专属代理分组（all = 不限制区域）"})
		return
	}
	if req.Interval == "" {
		req.Interval = "1h"
	}
	sub, err := h.cfg.ReqProxy.AddSubscription(req.Name, req.URL, req.AutoRefresh, req.Interval, req.Region)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": sub.ID, "group_id": sub.GroupID, "region": req.Region})
}

func (h *Handler) reqproxySubPutDelete(w http.ResponseWriter, r *http.Request) {
	if !h.reqproxyEnabled(w) {
		return
	}
	id := r.PathValue("id")
	switch r.Method {
	case http.MethodDelete:
		pgID := h.cfg.ReqProxy.DeleteSubscription(id)
		// 连带清理账号分组绑定侧对该专属分组的引用。
		if pgID != "" && h.cfg.Groups != nil {
			if n := h.cfg.Groups.RemoveProxyGroupRef(pgID); n > 0 {
				h.cfg.ReqProxy.Emit("info", "订阅删除：已解除 "+strconv.Itoa(n)+" 个账号分组对分组 "+pgID+" 的绑定引用")
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	case http.MethodPut:
		var req struct {
			Name        *string `json:"name"`
			URL         *string `json:"url"`
			AutoRefresh *bool   `json:"auto_refresh"`
			Interval    *string `json:"interval"`
			Region      *string `json:"region"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确"})
			return
		}
		// A changed URL still containing the display sentinel is not a new secret.
		// Validate before region/name changes. An unchanged old form omits URL just
		// like the current page, preserving even a concurrently updated real URL.
		if req.URL != nil && hasMaskedSubURL(*req.URL) {
			unchanged := false
			h.cfg.ReqProxy.View(func(st *reqproxy.State) {
				for _, sub := range st.Subscriptions {
					if sub.ID == id && *req.URL == maskSubURL(sub.URL) {
						unchanged = true
					}
				}
			})
			if !unchanged {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请填写完整的新订阅地址，不能保存脱敏占位值"})
				return
			}
			req.URL = nil
		}
		// 区域变更：专属分组区域同步 + 反向绑定校验。
		if req.Region != nil && *req.Region != "" {
			region := *req.Region
			if region != groups.RegionCN && region != groups.RegionGlobal && region != groups.RegionAll {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "订阅区域必须是 cn、global 或 all"})
				return
			}
			// 找到该订阅的专属分组 ID 做反向校验。
			var pgID string
			h.cfg.ReqProxy.View(func(st *reqproxy.State) {
				for _, s := range st.Subscriptions {
					if s.ID == id {
						pgID = s.GroupID
					}
				}
			})
			if pgID != "" {
				if err := h.checkProxyGroupRegionChange(pgID, region); err != nil {
					writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
					return
				}
			}
			if err := h.cfg.ReqProxy.SetSubscriptionRegion(id, region); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
		}
		h.cfg.ReqProxy.Update(func(st *reqproxy.State) {
			for i := range st.Subscriptions {
				if st.Subscriptions[i].ID == id {
					if req.Name != nil {
						st.Subscriptions[i].Name = *req.Name
					}
					// Older pages submit the masked GET value as part of the full form.
					// Compare against the current value under the same state lock.
					if req.URL != nil && *req.URL != maskSubURL(st.Subscriptions[i].URL) {
						st.Subscriptions[i].URL = *req.URL
					}
					if req.AutoRefresh != nil {
						st.Subscriptions[i].AutoRefresh = *req.AutoRefresh
					}
					if req.Interval != nil && *req.Interval != "" {
						st.Subscriptions[i].Interval = *req.Interval
					}
				}
			}
		})
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}
}

func (h *Handler) reqproxySubRefresh(w http.ResponseWriter, r *http.Request) {
	if !h.reqproxyEnabled(w) {
		return
	}
	// 任务化：立即返回任务 ID，前端轮询 /admin/reqproxy/jobs 驱动 loading
	id := h.cfg.ReqProxy.RefreshSubscriptionJob(r.PathValue("id"))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "job_id": id})
}

func (h *Handler) reqproxySubPreview(w http.ResponseWriter, r *http.Request) {
	if !h.reqproxyEnabled(w) {
		return
	}
	var req struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil || strings.TrimSpace(req.URL) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "url 必填"})
		return
	}
	res, err := reqproxy.FetchSubscription(req.URL)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	// 只回节点概要（名称/协议/地区），不含凭据
	nodes := make([]map[string]any, 0, len(res.Nodes))
	for _, n := range res.Nodes {
		nodes = append(nodes, map[string]any{"name": n.Name, "protocol": n.Protocol, "region": n.Region})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"total":    len(res.Nodes),
		"nodes":    nodes,
		"userinfo": res.Userinfo,
		"warnings": res.Warnings,
	})
}

// ---- nodes ----

func (h *Handler) reqproxyNodesGet(w http.ResponseWriter, r *http.Request) {
	if !h.reqproxyEnabled(w) {
		return
	}
	nodes := h.cfg.ReqProxy.NodesSnapshot()
	slots, bindings := h.cfg.ReqProxy.Views()
	countsByNode := map[string]map[string]int{}
	for _, b := range bindings {
		if b.NodeID == "" {
			continue
		}
		if countsByNode[b.NodeID] == nil {
			countsByNode[b.NodeID] = map[string]int{}
		}
		countsByNode[b.NodeID][b.Provider]++
	}
	ttfb := h.cfg.ReqProxy.TTFBResults()
	pointed := map[string]int{}
	for _, s := range slots {
		if s.NodeID != "" {
			pointed[s.NodeID]++
		}
	}
	out := make([]map[string]any, 0, len(nodes))
	loads := h.cfg.ReqProxy.NodeLoads()
	healthByNode := h.cfg.ReqProxy.HealthSnapshot()
	for _, n := range nodes {
		health := healthByNode[n.ID]
		counts := countsByNode[n.ID]
		if counts == nil {
			counts = map[string]int{}
		}
		row := map[string]any{
			"id": n.ID, "name": n.Name, "protocol": n.Protocol,
			"source": n.Source, "region": n.Region,
			"group_id":       n.GroupID,
			"probed":         n.Probed,
			"pointed_slots":  pointed[n.ID],
			"account_counts": counts,
			"requests":       loads[n.ID], // 累计请求数（真实负载）
			"latency_ms":     health.LatencyMs, "checked_at": health.CheckedAt,
			"unhealthy": health.Unhealthy, "unhealthy_until": health.UnhealthyUntil,
			"fail_streak": health.FailStreak, // >0 且非 unhealthy = 测过但失败（UI 区分"未测"与"失败"）
		}
		if health.TTFBChecked.IsZero() {
			if t, ok := ttfb[n.ID]; ok {
				row["ttfb_ms"] = t.TTFBMs
				row["ttfb_error"] = t.Error
				row["ttfb_checked_at"] = t.CheckedAt
				row["ttfb_skipped"] = t.Skipped
			}
		} else {
			row["ttfb_ms"] = health.TTFBMs
			row["ttfb_error"] = health.TTFBError
			row["ttfb_checked_at"] = health.TTFBChecked
		}
		out = append(out, row)
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": out})
}

func (h *Handler) reqproxyNodesImport(w http.ResponseWriter, r *http.Request) {
	if !h.reqproxyEnabled(w) {
		return
	}
	var req struct {
		Text    string `json:"text"`
		GroupID string `json:"group_id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确"})
		return
	}
	added, err := h.cfg.ReqProxy.ImportManualNodes(req.Text, req.GroupID)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "added": added, "group_id": req.GroupID})
}

func (h *Handler) reqproxyNodeDelete(w http.ResponseWriter, r *http.Request) {
	if !h.reqproxyEnabled(w) {
		return
	}
	h.cfg.ReqProxy.DeleteManualNode(r.PathValue("id"))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---- slots ----

func (h *Handler) reqproxySlotsGet(w http.ResponseWriter, r *http.Request) {
	if !h.reqproxyEnabled(w) {
		return
	}
	slots, bindings := h.cfg.ReqProxy.Views()
	bySlot := map[string][]string{}
	countsBySlot := map[string]map[string]int{}
	for _, b := range bindings {
		bySlot[b.SlotID] = append(bySlot[b.SlotID], b.UID)
		if countsBySlot[b.SlotID] == nil {
			countsBySlot[b.SlotID] = map[string]int{}
		}
		countsBySlot[b.SlotID][b.Provider]++
	}
	nodes := map[string]map[string]any{}
	healthByNode := h.cfg.ReqProxy.HealthSnapshot()
	for _, n := range h.cfg.ReqProxy.NodesSnapshot() {
		health := healthByNode[n.ID]
		nodes[n.ID] = map[string]any{
			"name": n.Name, "region": n.Region, "protocol": n.Protocol,
			"latency_ms": health.LatencyMs, "unhealthy": health.Unhealthy,
			"ttfb_ms": health.TTFBMs,
		}
	}
	out := make([]map[string]any, 0, len(slots))
	for _, s := range slots {
		counts := countsBySlot[s.ID]
		if counts == nil {
			counts = map[string]int{}
		}
		entry := map[string]any{
			"id": s.ID, "port": s.Port, "region": s.Region, "since": s.Since,
			"accounts":       bySlot[s.ID],
			"account_counts": counts,
		}
		if s.NodeID != "" {
			entry["node_id"] = s.NodeID
			entry["node"] = nodes[s.NodeID]
		}
		out = append(out, entry)
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": out})
}

func (h *Handler) reqproxySlotPut(w http.ResponseWriter, r *http.Request) {
	if !h.reqproxyEnabled(w) {
		return
	}
	var req struct {
		NodeID string `json:"node_id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确"})
		return
	}
	if err := h.cfg.ReqProxy.ManualRetarget(r.PathValue("id"), req.NodeID); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---- bindings ----

func (h *Handler) reqproxyBindingsGet(w http.ResponseWriter, r *http.Request) {
	if !h.reqproxyEnabled(w) {
		return
	}
	_, bindings := h.cfg.ReqProxy.Views()
	writeJSON(w, http.StatusOK, map[string]any{"data": bindings})
}

func (h *Handler) reqproxyBindingPut(w http.ResponseWriter, r *http.Request) {
	if !h.reqproxyEnabled(w) {
		return
	}
	var req struct {
		SlotID       *string `json:"slot_id"`
		PinnedNodeID *string `json:"pinned_node_id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确"})
		return
	}
	uid := r.PathValue("uid")
	switch {
	case req.SlotID != nil && *req.SlotID == "":
		if err := h.cfg.ReqProxy.UnbindAccount(uid); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "proxy_cleanup_pending"})
			return
		}
	case req.PinnedNodeID != nil:
		h.cfg.ReqProxy.PinAccount(uid, *req.PinnedNodeID)
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "slot_id 或 pinned_node_id 必填其一"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---- health ----

func (h *Handler) reqproxyHealthRun(w http.ResponseWriter, r *http.Request) {
	if !h.reqproxyEnabled(w) {
		return
	}
	if nodeID := r.PathValue("node_id"); nodeID != "" {
		// 同步探测（秒级）：响应里直接带结果，按钮动画与结果同一条时序。
		latency, err := h.cfg.ReqProxy.ProbeNode(nodeID)
		if err != nil {
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "latency_ms": latency})
		return
	}
	// 任务化：立即返回任务 ID，前端轮询驱动 loading（刷新不丢）
	id := h.cfg.ReqProxy.RunHealthOnce()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "job_id": id, "note": "全量测速已开始（结束后自动预热+再平衡）"})
}

// reqproxyTTFBRun 用指定分组的账号对全部节点打一次最小对话，量真实首字。
//
// 与连通性测速分开：结果只供查看，不写健康状态、不参与摘除。
// body: {"group": "测速", "model": "glm-5.3", "concurrency": 4, "timeout_seconds": 60}
func (h *Handler) reqproxyTTFBRun(w http.ResponseWriter, r *http.Request) {
	if !h.reqproxyEnabled(w) {
		return
	}
	var req struct {
		Group          string `json:"group"`
		Model          string `json:"model"`
		Concurrency    int    `json:"concurrency"`
		TimeoutSeconds int    `json:"timeout_seconds"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<10)).Decode(&req); err != nil && err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确"})
		return
	}
	if req.Concurrency <= 0 {
		req.Concurrency = 4
	}
	if req.Concurrency > 16 {
		req.Concurrency = 16
	}
	if req.TimeoutSeconds <= 0 {
		req.TimeoutSeconds = 60
	}
	if req.TimeoutSeconds > 180 {
		req.TimeoutSeconds = 180
	}
	id, err := h.cfg.ReqProxy.RunTTFB(req.Group, req.Model, req.Concurrency, time.Duration(req.TimeoutSeconds)*time.Second)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "job_id": id, "note": "真实首字测速已开始"})
}

// ttfbAccountSource 把分组存储 + 账号池适配成 reqproxy 的测速账号来源。
type ttfbAccountSource struct{ h *Handler }

func (s ttfbAccountSource) AccountsForGroup(group string) []reqproxy.TTFBAccount {
	var allow map[string]bool
	if group != "" && s.h.cfg.Groups != nil {
		allow = s.h.cfg.Groups.AccountsInGroup(group)
	}
	var out []reqproxy.TTFBAccount
	for _, uid := range s.h.cfg.Pool.UIDs() {
		if allow != nil && !allow[uid] {
			continue
		}
		a := s.h.cfg.Pool.AuthByUID(uid)
		if a == nil {
			continue
		}
		out = append(out, reqproxy.TTFBAccount{Auth: a, Region: a.Region()})
	}
	return out
}

// ttfbTokenRefresher 探测前按需刷新账号 token（自动/手动首字测速共用）。
type ttfbTokenRefresher struct{ h *Handler }

func (s ttfbTokenRefresher) EnsureFresh(a *auth.Auth) error {
	if a == nil {
		return fmt.Errorf("nil auth")
	}
	if s.h.cfg.Upstream == nil {
		return fmt.Errorf("upstream client 未配置")
	}
	if !a.NeedsRefresh(s.h.cfg.RefreshSkew) {
		return nil // 未到期：不打刷新接口
	}
	if err := s.h.cfg.Upstream.RefreshToken(a); err != nil {
		return err
	}
	// 刷新成功落盘（与线上请求路径同一份持久化）。
	if err := a.SaveAtomic(); err != nil {
		return fmt.Errorf("刷新成功但落盘失败: %w", err)
	}
	return nil
}

// reqproxyRebalancePost 手动触发负载再平衡（任务化）。
func (h *Handler) reqproxyRebalancePost(w http.ResponseWriter, r *http.Request) {
	if !h.reqproxyEnabled(w) {
		return
	}
	id, _ := h.cfg.ReqProxy.RebalanceNow()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "job_id": id})
}

// reqproxyJobsGet 任务列表（前端恢复 running 动画 + 展示最近结果）。
func (h *Handler) reqproxyJobsGet(w http.ResponseWriter, r *http.Request) {
	if !h.reqproxyEnabled(w) {
		return
	}
	limit := 20
	if s := r.URL.Query().Get("limit"); s != "" {
		_, _ = fmt.Sscanf(s, "%d", &limit)
	}
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": h.cfg.ReqProxy.Jobs(limit)})
}

// reqproxyPrewarmPost 手动触发预热（任务化）。
func (h *Handler) reqproxyPrewarmPost(w http.ResponseWriter, r *http.Request) {
	if !h.reqproxyEnabled(w) {
		return
	}
	id := h.cfg.ReqProxy.PrewarmNow()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "job_id": id})
}

// reqproxyCompactPost 槽位整合（同节点多槽合并、删空槽；任务化）。
func (h *Handler) reqproxyCompactPost(w http.ResponseWriter, r *http.Request) {
	if !h.reqproxyEnabled(w) {
		return
	}
	id := h.cfg.ReqProxy.CompactNow()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "job_id": id})
}

// reqproxyReassignPost 全量重分配槽位（清空重来；任务化）。
func (h *Handler) reqproxyReassignPost(w http.ResponseWriter, r *http.Request) {
	if !h.reqproxyEnabled(w) {
		return
	}
	id := h.cfg.ReqProxy.ReassignNow()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "job_id": id})
}

// ---- events ----

func (h *Handler) reqproxyEventsGet(w http.ResponseWriter, r *http.Request) {
	if !h.reqproxyEnabled(w) {
		return
	}
	since := int64(0)
	if s := r.URL.Query().Get("since"); s != "" {
		_, _ = fmt.Sscanf(s, "%d", &since)
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": h.cfg.ReqProxy.EventsSince(since)})
}

// ---- rules preview ----

func (h *Handler) reqproxyRulesPreview(w http.ResponseWriter, r *http.Request) {
	if !h.reqproxyEnabled(w) {
		return
	}
	var req struct {
		Rules *reqproxyRulesInput `json:"rules"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确"})
		return
	}
	var draft *reqproxy.Rules
	if req.Rules != nil {
		h.cfg.ReqProxy.View(func(st *reqproxy.State) {
			rules := req.Rules.resolved(st.Rules)
			draft = &rules
		})
	}
	writeJSON(w, http.StatusOK, h.cfg.ReqProxy.PreviewRules(draft))
}
