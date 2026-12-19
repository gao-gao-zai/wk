package server

import (
	"context"
	"net/http"

	"workbuddy2api/internal/inference"
)

type anthropicAffinityKey struct{}

type anthropicAffinity struct {
	finishSwitch func(bool) string
	logSwitch    func(string)
}

// WorkBuddy records a candidate during the synchronous Chat call. The outer
// Messages handler confirms it after Chat returns and its own response ends.
func withAnthropicAffinity(r *http.Request) (*http.Request, *anthropicAffinity) {
	affinity := &anthropicAffinity{}
	ctx := context.WithValue(r.Context(), anthropicAffinityKey{}, affinity)
	return r.WithContext(ctx), affinity
}

func (a *anthropicAffinity) complete(ctx context.Context, delivered bool) {
	if finish := a.finishSwitch; finish != nil {
		a.finishSwitch = nil
		// Flush has no return value on http.Flusher. The request observer
		// records transport errors even behind an optional capture writer.
		output := inference.FromContext(ctx).Snapshot().Output
		result := finish(delivered && output == inference.Confirmed && ctx.Err() == nil)
		if a.logSwitch != nil {
			a.logSwitch(result)
		}
	}
}
