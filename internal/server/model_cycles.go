package server

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"workbuddy2api/internal/metricsstore"
)

func (h *Handler) modelCycles(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := metricsstore.CycleFilter{View: q.Get("view"), AccountUID: q.Get("account_uid"), Model: q.Get("model"), Page: 1, PageSize: 50}
	for key, target := range map[string]*int{"page": &f.Page, "page_size": &f.PageSize} {
		if q.Has(key) {
			n, err := strconv.Atoi(q.Get(key))
			if err != nil || n < 1 || key == "page_size" && n > 100 {
				writeOpenAIError(w, http.StatusBadRequest, "invalid_page", "invalid cycle pagination")
				return
			}
			*target = n
		}
	}
	if len(f.AccountUID) > 256 || len(f.Model) > 256 || (f.View != "" && f.View != "current" && f.View != "limits" && f.View != "history") {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_filter", "invalid cycle filter")
		return
	}
	f.FirstOnly = q.Get("first_only") == "1"
	w.Header().Set("Cache-Control", "no-store")
	if store, ok := h.cfg.MetricsStore.(metricsstore.CycleStore); ok {
		ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
		defer cancel()
		if page, err := store.QueryModelCycles(ctx, f); err == nil {
			writeJSON(w, http.StatusOK, page)
			return
		}
	}
	writeOpenAIError(w, http.StatusServiceUnavailable, "cycles_unavailable", "model cycles unavailable")
}
