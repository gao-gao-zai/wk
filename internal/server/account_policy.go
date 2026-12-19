package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"workbuddy2api/internal/accountpolicy"
	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/groups"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/provider"
)

func (h *Handler) workBuddyScopeContext(ctx context.Context, r *http.Request) (map[string]bool, error) {
	return h.workBuddyScopeWithMembership(ctx, r, nil)
}

func (h *Handler) workBuddyScopeWithMembership(ctx context.Context, r *http.Request, member *groups.RoutingMembership) (map[string]bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	scope := scopeFromRequest(r)
	store := h.cfg.Groups
	frontend := false
	if !scope.adminKey && (scope.kind == "playground" || scope.kind == "admin" && scope.keyID == "") {
		frontend = h.frontendSession(r.WithContext(ctx))
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	var selection map[string]bool
	var token, keyID string
	switch {
	case scope.kind == "playground":
		if !(scope.adminKey && h.validAPIKey(r) || frontend) {
			return nil, pool.ErrRouteScopeRevoked
		}
		selection = make(map[string]bool, len(scope.selection))
		if h.cfg.Pool != nil {
			accounts, err := h.cfg.Pool.RoutingAccounts(ctx, scope.selection)
			if err != nil {
				return nil, err
			}
			for _, a := range accounts {
				if scope.selection[a.UID] && (scope.accountUID == "" || scope.accountUID == a.UID) {
					selection[a.UID] = true
				}
			}
		}
	case scope.kind == "admin" && scope.adminKey:
		if !h.validAPIKey(r) {
			return nil, pool.ErrRouteScopeRevoked
		}
	case scope.keyID != "" && (scope.kind == "group" && scope.group != "" || scope.kind == "admin" && scope.group == ""):
		var bearer bool
		token, bearer = strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if store == nil || !bearer || h.validAPIKey(r) {
			return nil, pool.ErrRouteScopeRevoked
		}
		keyID = scope.keyID
	case scope.kind == "admin" && frontend:
	default:
		return nil, pool.ErrRouteScopeRevoked
	}
	if store == nil {
		if selection != nil && scope.group != "" && scope.group != groups.DefaultGroup {
			clear(selection)
		}
		return selection, ctx.Err()
	}
	grants, allow, err := store.ReadRoutingScope(ctx, token, keyID, scope.group, selection, member)
	if errors.Is(err, groups.ErrNotFound) || err == nil && keyID != "" && !provider.Allows(grants, provider.WorkBuddy) {
		return nil, pool.ErrRouteScopeRevoked
	}
	return allow, err
}

func (h *Handler) canDispatchWorkBuddy(r *http.Request, a *auth.Auth, model string) bool {
	return (&chatRoute{h: h, model: model}).authorize(r, a) == nil
}

func rejectScope(w http.ResponseWriter, st *chatStat) {
	st.status = http.StatusForbidden
	setRequestError(st, "account_scope_changed", "Account authorization or eligibility changed")
	writeOpenAIError(w, st.status, "account_scope_changed", "Account authorization or eligibility changed")
}

// Project only known categories. A persisted reason may contain private upstream text.
func workBuddyDisabledReason(s pool.Status) string {
	if !s.Disabled {
		return ""
	}
	if s.DisableCause != "" {
		s.Reason = s.DisableCause
	}
	switch {
	case s.Deleting:
		return "deletion_pending"
	case len(s.PendingGroups) > 0:
		return "group_required"
	case s.Reason == "manual disabled":
		return "manually_disabled"
	case strings.HasPrefix(s.Reason, "imported;"):
		return "import_pending"
	case strings.Contains(s.Reason, "12153"), strings.Contains(s.Reason, "session_dead"), strings.Contains(s.Reason, "session dead"):
		return "session_expired"
	case strings.HasPrefix(s.Reason, "11140"):
		return "risk_threshold"
	case strings.Contains(s.Reason, "upstream account disabled"), strings.Contains(s.Reason, "account_disabled"):
		return "account_restricted"
	default:
		return "disabled_unknown"
	}
}

func workBuddyActions(s pool.Status) []string {
	if s.Deleting {
		return []string{"delete"}
	}
	actions := []string{"disable", "groups", "delete", "clear-cooldown", "clear-local", "label"}
	if len(s.PendingGroups) == 0 {
		actions = append(actions, "enable")
	}
	if s.HasRefresh && !s.Disabled {
		actions = append(actions, "keepalive")
		if s.Region != auth.RegionGlobal {
			actions = append(actions, "checkin")
		}
	}
	return actions
}

func (h *Handler) workBuddyHealth() map[string]any {
	out := map[string]any{"enabled": h.cfg.Pool != nil, "available": false, "servable": false}
	if h.cfg.Pool == nil {
		return out
	}
	total, healthy, cooling, disabled, busy := h.cfg.Pool.CountsDetailed()
	if h.cfg.Pool.SharedError() != nil {
		return out
	}
	return workBuddyHealthFromCounts(total, healthy, cooling, disabled, busy)
}

func workBuddyHealthFromCounts(total, healthy, cooling, disabled, busy int) map[string]any {
	out := map[string]any{"enabled": true, "available": true}
	out["servable"] = healthy > busy
	out["accounts"] = map[string]int{"total": total, "ready": healthy - busy, "cooldown": cooling, "disabled": disabled, "busy": busy}
	return out
}

func (h *Handler) saveWorkBuddyPolicy(w http.ResponseWriter, id, revision string, policy *accountpolicy.Scheduling, label *string) {
	if h.cfg.Pool == nil {
		writeJSON(w, 503, map[string]string{"error": "account_store_unavailable"})
		return
	}
	h.accountAdminMu.Lock()
	defer h.accountAdminMu.Unlock()
	err := h.cfg.Pool.UpdatePolicy(id, revision, policy, label)
	if errors.Is(err, pool.ErrPolicyChanged) {
		writeJSON(w, 409, map[string]string{"error": "account_policy_changed"})
		return
	}
	if err != nil {
		writeJSON(w, 503, map[string]string{"error": "account_persistence_failed"})
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

var errMembershipChanged = groups.ErrMembershipChanged

func (h *Handler) cleanupMembership(key string) error {
	if h.cfg.Groups != nil {
		if err := h.cfg.Groups.RemoveAccountChecked(key); err != nil {
			return err
		}
	}
	if h.cfg.Collection != nil {
		if err := h.cfg.Collection.Forget(key); err != nil {
			return &registryActionError{503, "collection_cleanup_pending", true}
		}
	}
	if h.cfg.ReqProxy != nil {
		if err := h.cfg.ReqProxy.UnbindAccount(key); err != nil {
			return &registryActionError{503, "proxy_cleanup_pending", true}
		}
	}
	return nil
}

// Confirmation binds the parsed inputs and their resolved outcomes. No token
// or preview session is cached, including during a management handoff.
func importDigest(input []byte, rows any, revisions ...string) string {
	sum := sha256.New()
	sum.Write(input)
	sum.Write([]byte{0})
	_ = json.NewEncoder(sum).Encode(rows)
	for _, revision := range revisions {
		sum.Write([]byte(revision))
	}
	return hex.EncodeToString(sum.Sum(nil))
}

func (h *Handler) workBuddyRiskBlocked(w http.ResponseWriter, st *chatStat, a *auth.Auth) bool {
	if remaining := h.waf.remaining(); remaining > 0 {
		writeChatRiskHold(w, st, remaining, "upstream_waf_hold")
		return true
	}
	if h.cfg.RestrictionHold > 0 {
		if remaining := h.restrictions.remaining(a.Region()); remaining > 0 {
			writeChatRiskHold(w, st, remaining, "upstream_restriction_hold")
			return true
		}
	}
	return false
}
