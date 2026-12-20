package traffic

import (
	"encoding/json"
	"testing"
	"time"
)

func TestLivePointsTrackClientEventsInTheirOwnSeconds(t *testing.T) {
	start := time.Unix(1000, 0)
	now := start
	tracker := NewWithClock(nil, func() time.Time { return now })
	client := Entity{Dimension: "total", ID: "all"}
	tracker.Begin(Entity{Dimension: "account", ID: "upstream"}).End(Counters{Completed: 1, Failures: 1})
	lease := tracker.Begin(client, client, Entity{Dimension: "total", ID: "duplicate-projection"}, Entity{Dimension: "key", ID: "client"})
	if points := tracker.LivePoints(now, 0); len(points) != 0 {
		t.Fatalf("open second was sampled: %+v", points)
	}

	now = start.Add(1500 * time.Millisecond)
	tracker.ObserveFirstToken(3500 * time.Microsecond)
	points := tracker.LivePoints(now, 0)
	if len(points) != 1 || points[0].At != start.Unix() || points[0].CurrentConcurrency != 1 || points[0].RPM != 1 || points[0].AverageTTFB != nil {
		t.Fatalf("start second: %+v", points)
	}
	now = start.Add(2 * time.Second)
	points = tracker.LivePoints(now, start.Unix())
	if len(points) != 1 || points[0].Completed != 0 || points[0].CurrentConcurrency != 1 || points[0].AverageTTFB == nil {
		t.Fatalf("first-token second before completion: %+v", points)
	}
	near(t, *points[0].AverageTTFB, 3.5)
	*points[0].AverageTTFB = 1000

	now = start.Add(3 * time.Second)
	lease.End(Counters{
		Completed: 1, Successes: 1, InputTokens: 100, OutputTokens: 20, TotalTokens: 120,
		CacheInputTokens: 100, CacheReadTokens: 25, TTFBSamples: 1, TTFBMillis: 1000,
		LatencyMillis: 3000, CreditsUpstream: 0.1, CreditsEstimated: 0.2, CreditUnknownRequests: 1,
	})
	lease.End(Counters{Completed: 1, Failures: 1})
	now = start.Add(4 * time.Second)
	points = tracker.LivePoints(now, 0)
	if len(points) != 4 || points[1].AverageTTFB == nil {
		t.Fatalf("full history: %+v", points)
	}
	near(t, *points[1].AverageTTFB, 3.5)
	point := points[3]
	if point.At != start.Unix()+3 || point.RPM != 1 || point.TPM != 120 || point.Completed != 1 || point.Successes != 1 || point.Failures != 0 ||
		point.CurrentConcurrency != 0 || point.CreditUnknownRequests != 1 || point.InputTokens != 100 || point.OutputTokens != 20 {
		t.Fatalf("completion second: %+v", point)
	}
	if point.AverageTTFB == nil || point.AverageLatency == nil || point.CacheRate == nil || point.SuccessRate == nil {
		t.Fatalf("completion rates: %+v", point)
	}
	near(t, *point.AverageTTFB, 3.5)
	near(t, *point.AverageLatency, 3000)
	near(t, *point.CacheRate, 25)
	near(t, *point.SuccessRate, 100)
	near(t, point.CreditsConsumed, 0.3)

	now = start.Add(64 * time.Second)
	points = tracker.LivePoints(now, 0)
	if len(points) != 64 || points[59].RPM != 1 || points[60].RPM != 0 || points[60].AverageTTFB == nil || points[61].AverageTTFB != nil ||
		points[62].Completed != 1 || points[63].Completed != 0 || points[63].AverageLatency != nil || points[63].CacheRate != nil ||
		points[63].SuccessRate != nil || points[63].CreditsConsumed != 0 || points[63].TPM != 0 {
		t.Fatalf("sliding-window boundaries: %+v", points[max(len(points)-5, 0):])
	}
	data, err := json.Marshal(points[63])
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"avg_ttfb_ms", "avg_latency_ms", "cache_rate", "success_rate"} {
		if string(fields[key]) != "null" {
			t.Errorf("%s should be null for an empty window: %s", key, data)
		}
	}
}

func TestLivePointsRebuildRetainedHourAcrossAnIdleGap(t *testing.T) {
	start := time.Unix(1000, 0)
	now := start
	tracker := NewWithClock(nil, func() time.Time { return now })
	client := Entity{Dimension: "total", ID: "all"}
	long := tracker.Begin(client)
	now = start.Add(62 * time.Second)
	tracker.Begin(client).End(Counters{Completed: 1, Failures: 1, TotalTokens: 17})
	now = start.Add(liveRawSeconds * time.Second)
	long.End(Counters{Completed: 1, Successes: 1}) // Reuses the bucket in which the lease started.
	now = now.Add(time.Second)
	points := tracker.LivePoints(now, 0)
	if len(points) != liveHistorySeconds || points[0].At != now.Unix()-liveHistorySeconds || points[len(points)-1].At != now.Unix()-1 {
		t.Fatalf("retained hour: len=%d", len(points))
	}
	if first := points[0]; first.CurrentConcurrency != 1 || first.RPM != 1 || first.Completed != 1 || first.Failures != 1 || first.TPM != 17 {
		t.Fatalf("oldest point did not include preceding 59 seconds: %+v", first)
	}
	if second := points[1]; second.CurrentConcurrency != 1 || second.RPM != 0 || second.Completed != 0 || second.TPM != 0 {
		t.Fatalf("idle point in long request: %+v", second)
	}
	if last := points[len(points)-1]; last.CurrentConcurrency != 0 || last.Completed != 1 || last.Successes != 1 {
		t.Fatalf("long request completion: %+v", last)
	}
	old := tracker.LivePoints(now.Add(-time.Second), now.Unix()-3)
	if len(old) != 1 || old[0].At != now.Unix()-2 || old[0].CurrentConcurrency != 1 {
		t.Fatalf("earlier reader did not reuse cached history: %+v", old)
	}
	now = now.Add(time.Second)
	points = tracker.LivePoints(now, now.Unix()-3)
	if len(points) != 2 || points[0].At != now.Unix()-2 || points[1].At != now.Unix()-1 || points[1].Completed != 1 {
		t.Fatalf("earlier reader disturbed the newest sample: %+v", points)
	}
}

func BenchmarkLiveTrackerHotPath(b *testing.B) {
	now := time.Unix(1000, 0)
	tracker := NewWithClock(nil, func() time.Time { return now })
	c := Counters{Completed: 1, Successes: 1, InputTokens: 1024, OutputTokens: 64, TotalTokens: 1088, LatencyMillis: 3000}
	b.ReportAllocs()
	for b.Loop() {
		tracker.live.begin(now.Unix())
		tracker.ObserveFirstToken(50 * time.Millisecond)
		tracker.live.end(now.Unix(), c)
	}
}
