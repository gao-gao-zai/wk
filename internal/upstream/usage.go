package upstream

import (
	"encoding/json"
	"math"
	"slices"
	"strconv"
)

// UsageTokenCount accepts nonnegative integer values expressed as JSON numbers.
func UsageTokenCount(v any) (int, bool) {
	var f float64
	switch n := v.(type) {
	case int:
		if n < 0 {
			return 0, false
		}
		return n, true
	case int64:
		if n < 0 || int64(int(n)) != n {
			return 0, false
		}
		return int(n), true
	case float32:
		f = float64(n)
	case float64:
		f = n
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return UsageTokenCount(i)
		}
		var err error
		f, err = n.Float64()
		if err != nil {
			return 0, false
		}
	default:
		return 0, false
	}
	if f < 0 || f >= math.Ldexp(1, strconv.IntSize-1) || math.Trunc(f) != f {
		return 0, false
	}
	return int(f), true
}

var usageTokenFields = []string{
	"input_tokens", "prompt_tokens", "output_tokens", "completion_tokens", "total_tokens",
	"prompt_cache_hit_tokens", "cache_read_input_tokens", "prompt_cache_miss_tokens", "cache_creation_input_tokens",
}
var usageDetailTokenFields = []string{"cached_tokens", "cache_creation_input_tokens", "cache_write_tokens"}

// MergeUsage merges partial cumulative usage snapshots. Missing fields do not
// erase prior observations; an explicitly supplied zero does. Alias groups
// are replaced together so a stale flat field cannot override a new nested
// cache counter through a later max() conversion.
func MergeUsage(dst, src map[string]any) map[string]any {
	if dst == nil {
		dst = map[string]any{}
	}
	present := func(values map[string]any, keys ...string) bool {
		for _, k := range keys {
			if _, ok := UsageTokenCount(values[k]); ok {
				return true
			}
		}
		return false
	}
	nested := func(object string, keys ...string) bool {
		m, _ := src[object].(map[string]any)
		return present(m, keys...)
	}
	input := present(src, "input_tokens", "prompt_tokens")
	output := present(src, "output_tokens", "completion_tokens")
	if input {
		delete(dst, "input_tokens")
		delete(dst, "prompt_tokens")
	}
	if output {
		delete(dst, "output_tokens")
		delete(dst, "completion_tokens")
	}
	if (input || output) && !present(src, "total_tokens") {
		delete(dst, "total_tokens")
	}
	read := present(src, "prompt_cache_hit_tokens", "cache_read_input_tokens") || nested("prompt_tokens_details", "cached_tokens") || nested("input_tokens_details", "cached_tokens")
	// A cache miss can occur without a cache write. Keep the miss and creation
	// counters independent even when they are reported in separate snapshots.
	write := present(src, "cache_creation_input_tokens") ||
		nested("input_tokens_details", "cache_creation_input_tokens", "cache_write_tokens") ||
		nested("prompt_tokens_details", "cache_creation_input_tokens", "cache_write_tokens")
	if read {
		delete(dst, "prompt_cache_hit_tokens")
		delete(dst, "cache_read_input_tokens")
		for _, k := range []string{"prompt_tokens_details", "input_tokens_details"} {
			if m, ok := dst[k].(map[string]any); ok {
				delete(m, "cached_tokens")
			}
		}
	}
	if write {
		delete(dst, "cache_creation_input_tokens")
		for _, key := range []string{"input_tokens_details", "prompt_tokens_details"} {
			if m, ok := dst[key].(map[string]any); ok {
				delete(m, "cache_creation_input_tokens")
				delete(m, "cache_write_tokens")
			}
		}
	}
	mergeUsageFields(dst, src, usageTokenFields, true)
	return dst
}

func mergeUsageFields(dst, src map[string]any, tokenFields []string, root bool) {
	for key, value := range src {
		if value == nil {
			continue
		}
		if slices.Contains(tokenFields, key) {
			if _, ok := UsageTokenCount(value); !ok {
				continue
			}
		}
		isDetails := root && (key == "input_tokens_details" || key == "prompt_tokens_details")
		child, isObject := value.(map[string]any)
		if !isObject {
			if !isDetails {
				dst[key] = value
			}
			continue
		}
		old, _ := dst[key].(map[string]any)
		if old == nil {
			old = map[string]any{}
		}
		var childTokenFields []string
		if isDetails {
			childTokenFields = usageDetailTokenFields
		}
		mergeUsageFields(old, child, childTokenFields, false)
		dst[key] = old
	}
}
