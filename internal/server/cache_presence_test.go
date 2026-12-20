package server

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"workbuddy2api/internal/auth"
)

func TestWorkBuddyRequestLogDistinguishesExplicitZeroCacheReads(t *testing.T) {
	for _, tc := range []struct {
		name, cacheFields string
		known             bool
		cached            int64
	}{
		{name: "missing", cacheFields: `"prompt_cache_miss_tokens":1,`},
		{name: "zero", cacheFields: `"prompt_tokens_details":{"cached_tokens":0},`, known: true},
		{name: "positive", cacheFields: `"prompt_cache_hit_tokens":1,`, known: true, cached: 1},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(tc.name+"/stream="+strconv.FormatBool(stream), func(t *testing.T) {
				store := &captureRequestLogStore{}
				upstream := strings.Replace(sseOK, `"usage":{`, `"usage":{`+tc.cacheFields, 1)
				up := newFakeUpstream(t, func(string) (int, string, bool) { return http.StatusOK, upstream, true })
				handler := newTestHandler(t, Config{
					Pool:            testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
					Upstream:        up,
					RequestLogStore: store,
				})
				response := httptest.NewRecorder()
				body := `{"model":"glm-5.2","messages":[],"stream":` + strconv.FormatBool(stream) + `}`
				handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)))
				if response.Code != http.StatusOK || len(store.records) != 1 {
					t.Fatalf("status=%d, request logs=%+v, response=%s", response.Code, store.records, response.Body)
				}
				row := store.records[0]
				if row.CacheReadKnown != tc.known || row.CacheReadTokens != tc.cached {
					t.Fatalf("cache read known=%v, tokens=%d, want %v/%d", row.CacheReadKnown, row.CacheReadTokens, tc.known, tc.cached)
				}
			})
		}
	}
}
