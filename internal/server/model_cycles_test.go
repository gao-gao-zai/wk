package server

import (
	"context"
	"net/http/httptest"
	"testing"
	"workbuddy2api/internal/metricsstore"
)

type cycleAPIStore struct {
	modelLimitTestMetrics
	filter metricsstore.CycleFilter
}

func (s *cycleAPIStore) QueryModelCycles(_ context.Context, f metricsstore.CycleFilter) (metricsstore.CyclePage, error) {
	s.filter = f
	return metricsstore.CyclePage{}, nil
}
func TestModelCyclesAdminOnly(t *testing.T) {
	s := new(cycleAPIStore)
	h := newTestHandler(t, Config{APIKey: "test-secret", MetricsStore: s, Pool: testPoolWith()})
	for _, tc := range []struct {
		q    string
		code int
	}{{"", 401}, {"?page=0", 400}, {"?view=any", 400}, {"?page_size=200", 400}, {"?view=limits&model=glm&account_uid=a&first_only=1", 200}} {
		r := httptest.NewRequest("GET", "/admin/model-cycles"+tc.q, nil)
		if tc.code != 401 {
			r.Header.Set("Authorization", "Bearer test-secret")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.code {
			t.Fatalf("%s: got %d", tc.q, w.Code)
		}
	}
	if !s.filter.FirstOnly || s.filter.Model != "glm" || s.filter.AccountUID != "a" || s.filter.View != "limits" {
		t.Fatal(s.filter)
	}
}
