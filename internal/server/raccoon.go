package server

import (
	"context"
	"net/http"
	"sort"
	"strings"
	"time"
	"workbuddy2api/internal/groups"
	"workbuddy2api/internal/provider"
	rr "workbuddy2api/internal/raccoonruntime"
)

func (h *Handler) registerRaccoon() {
	for _, action := range []string{"export", "preview", "import"} {
		h.mux.HandleFunc("POST /admin/providers/raccoon/accounts/transfer/"+action, h.withFrontend(h.raccoonTransfer))
	}
	for _, path := range []string{"import/preview", "import", "{id}/reauthorize"} {
		h.mux.HandleFunc("POST /admin/providers/raccoon/accounts/"+path, h.withFrontend(h.raccoonImport))
	}
	h.mux.HandleFunc("PUT /admin/providers/raccoon/accounts/{id}/scheduling", h.withFrontend(h.raccoonScheduling))
	h.mux.HandleFunc("POST /admin/providers/raccoon/accounts/{id}/refresh", h.withFrontend(h.raccoonRefresh))
	h.registerRaccoonRegister()
}
func (h *Handler) raccoonAvailability(ctx context.Context) map[string]any {
	out := map[string]any{"enabled": h.cfg.RaccoonEnabled, "available": false, "servable": false}
	if h.cfg.Raccoon != nil {
		if all, err := h.cfg.Raccoon.List(ctx); err == nil {
			out["available"] = true
			counts := map[string]int{"total": len(all), "ready": 0, "busy": 0, "exhausted": 0, "expired": 0, "cooldown": 0, "disabled": 0, "in_flight": 0}
			for _, a := range all {
				counts["in_flight"] += a.InFlight()

				if a.Exhausted || a.Balance != nil && a.Spent >= *a.Balance {
					counts["exhausted"]++
				}
				if a.Version != 0 && a.Expires <= time.Now().Unix() {
					counts["expired"]++
				}
				switch reason := a.Reason(""); reason {
				case "":
					if max := h.cfg.Raccoon.MaxInFlight; max > 0 && a.InFlight() >= max {
						counts["busy"]++
					} else {
						counts["ready"]++
					}
				case "disabled":
					counts["disabled"]++
				case "account_restricted", "cooldown", "model_rate_limited":
					counts["cooldown"]++
				default:
					counts[reason+"_count"]++
				}
			}
			out["accounts"] = counts
			out["servable"] = counts["ready"] > 0
		}
	}
	return out
}
func raccoonRow(a *rr.Account) map[string]any {
	renewBefore := a.RenewalWindow()
	reason := a.Reason("")
	state := "available"
	if reason != "" {
		state = "unavailable"
	}
	if !a.Enabled {
		state = "disabled"
	} else if reason == "cooldown" || reason == "account_restricted" {
		state = "cooldown"
	}
	models := []string{}
	for _, m := range a.Models {
		models = append(models, "raccoon/"+m.Name)
	}
	status := "unverified"
	if a.AuthFailed || a.Expires <= time.Now().Unix() {
		status = "reauthorize_required"
	} else if a.ModelsAt > 0 {
		status = "ready"
	}
	actions := []string{"disable", "groups", "clear-cooldown", "clear-local", "delete", "label"}
	if a.Version > 0 && len(a.PendingGroups) == 0 {
		actions = append(actions, "enable")
	}
	if now := time.Now().Unix(); a.CanRenew() && a.RenewNotBefore(true) <= now && a.LimitUntil <= now && len(a.Leases) == 0 {
		actions = append(actions, "keepalive")
	}
	if a.Deleted {
		actions = []string{"delete"}
	}
	return map[string]any{
		"provider":             "raccoon",
		"account_id":           a.ID,
		"region":               "cn",
		"name":                 a.Label,
		"label":                a.Label,
		"label_revision":       a.LabelRevision(),
		"enabled":              a.Enabled,
		"disabled":             !a.Enabled,
		"disabled_reason":      a.DisabledReason,
		"disabled_at":          a.DisabledAt,
		"restriction_code":     a.RestrictionCode,
		"recovery_checked_at":  a.RecoveryCheckedAt,
		"recovery_error":       a.RecoveryError,
		"recovery_model":       a.RecoveryModel,
		"recovery_status":      a.RecoveryStatus,
		"next_recovery_at":     a.NextRecoveryAt,
		"availability":         state,
		"availability_reason":  reason,
		"available":            reason == "",
		"credential_status":    status,
		"renewable":            a.Renewable,
		"auto_renew_enabled":   renewBefore > 0,
		"renew_before_seconds": max(0, int64(renewBefore/time.Second)),
		"exhausted":            a.Exhausted,
		"renew_blocked":        a.AuthFailed && !a.RenewRequested,
		"renew_after":          a.RenewNotBefore(false),
		"balance_unconfirmed":  a.BalanceUnconfirmed(),
		"renewing":             a.RenewAttempt != "",
		"renew_error":          a.RenewError,
		"last_renew_at":        a.LastRenewAt,
		"renew_pending":        a.RenewRequested,
		"expires_at":           a.Expires,
		"models":               models,
		"catalog":              a.Models,
		"models_at":            a.ModelsAt,
		"balance":              a.Balance,
		"daily_claim":          a.Claim, "claim_at": a.ClaimAt, "bills_at": a.BillsAt, "bill_count": len(a.Bills),
		"trusted_device": a.Trusted, "session_at": a.SessionAt,
		"reauthorize_soon":           a.Version > 0 && a.Expires > time.Now().Unix() && a.Expires <= time.Now().Add(24*time.Hour).Unix(),
		"export_uid":                 a.ExportUID,
		"effective_credits":          a.EffectiveBalance(),
		"estimated_spent":            a.Spent,
		"unknown_charges":            a.UnknownCharges,
		"last_success_at":            a.LastSuccess,
		"last_failure_at":            a.LastFailure,
		"consecutive_failures":       a.Consecutive,
		"backoff_count":              a.Backoff,
		"err_total":                  a.Failures,
		"pending_groups":             a.PendingGroups,
		"balance_at":                 a.BalanceAt,
		"in_flight":                  a.InFlight(),
		"blocked_models":             a.Blocked,
		"disabled_models":            a.Scheduling.DisabledModels,
		"weight":                     a.Scheduling.WeightFactor(),
		"policy_revision":            a.PolicyRevision(),
		"reserve_credits":            a.Scheduling.ReserveCredits,
		"cooldown_until":             max(a.Cooling, a.LimitUntil),
		"last_error":                 a.LastError,
		"credential_cleanup_pending": len(a.PendingCleanup) > 0,
		"refresh_error":              a.RefreshError,
		"refresh_errors":             a.RefreshErrors,
		"success_count":              a.Success,
		"failure_count":              a.Failures,
		"capabilities": map[string]any{
			"actions": actions,
			"balance": true,
			"chat":    true,
			"label":   !a.Deleted, "scheduling": !a.Deleted, "online_actions": true,
		},
	}
}
func raccoonError(w http.ResponseWriter, err error) {
	f := rr.Failure(err)
	writeJSON(w, f.Status, map[string]any{"error": f.Code, "retryable": f.Status >= 500})
}

func raccoonPatchError(w http.ResponseWriter, err error, completed []string, failed string) {
	f := rr.Failure(err)
	writeJSON(w, f.Status, map[string]any{"error": f.Code, "retryable": f.Status >= 500, "completed_actions": completed, "failed_action": failed, "partial": len(completed) > 0})
}

func (h *Handler) raccoonAllow(s requestScope) map[string]bool {
	if !providerAllowed(s, provider.Raccoon) {
		return map[string]bool{}
	}
	if s.kind == "admin" && s.keyID != "" && !s.adminKey {
		return map[string]bool{}
	}
	if s.kind != "group" && s.kind != "playground" {
		return nil
	}
	out := map[string]bool{}
	if s.group != "" {
		if h.cfg.Groups == nil || h.cfg.Groups.CheckShared() != nil || !groups.RegionCompatible(h.cfg.Groups.RegionOf(s.group), groups.RegionCN) {
			return out
		}
		for key := range h.cfg.Groups.AccountsInGroup(s.group) {
			if id, ok := strings.CutPrefix(key, "raccoon/"); ok && (s.kind != "playground" || s.selection[id]) {
				out[id] = true
			}
		}
	} else if s.kind == "playground" {
		for id, yes := range s.selection {
			if yes {
				out[id] = true
			}
		}
	}
	return out
}
func (h *Handler) raccoonModels(r *http.Request) []map[string]any {
	all, err := h.cfg.Raccoon.List(r.Context())
	if err != nil {
		return nil
	}
	allowed := h.raccoonAllow(scopeFromRequest(r))
	seen := map[string]bool{}
	var out []map[string]any
	for id, a := range all {
		if allowed != nil && !allowed[id] {
			continue
		}
		for _, m := range a.Models {
			if !seen[m.Name] && a.Reason(m.Name) == "" {
				seen[m.Name] = true
				out = append(out, map[string]any{"id": "raccoon/" + m.Name, "object": "model", "provider": "raccoon", "owned_by": "raccoon", "native_model": m.Name})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i]["id"].(string) < out[j]["id"].(string) })
	return out
}
