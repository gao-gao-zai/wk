package server

import (
	"strings"
	"testing"
	"time"
)

func TestWorkBuddyTimingBoundaries(t *testing.T) {
	base := time.Unix(1000, 0)
	at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }
	var w workBuddyTiming
	w.addRouting(base, at(5))
	w.addRouting(at(7), at(11))
	w.begin(at(20))
	w.selectedProxy(at(50))
	w.admit(at(58))
	w.finishHTTP(at(158), 200)
	w.firstFrame(base, 168*time.Millisecond)
	fields := w.logFields(base)
	for _, field := range []string{"routing_total_ms=9", "attempt_start_ms=20", "proxy_ready_ms=30", "dispatch_check_ms=8", "http_return_ms=100", "first_frame_ms=110"} {
		if !strings.Contains(fields, field) {
			t.Errorf("missing %s in %s", field, fields)
		}
	}
	w.begin(at(200))
	w.selectedProxy(at(208))
	w.finishHTTP(at(220), 403)
	w.firstFrame(base, 300*time.Millisecond)
	fields = w.logFields(base)
	for _, field := range []string{"timing_attempts=2", "dispatch_check_ms=-1", "http_return_ms=-1", "first_frame_ms=-1"} {
		if !strings.Contains(fields, field) {
			t.Errorf("invalid retry: %s", fields)
		}
	}
	h := &Handler{}
	st := &chatStat{}
	c := chatRoute{h: h, wait: 4 * time.Millisecond}
	c.log(st)
	if st.queueWait != c.wait {
		t.Fatal("queue wait missing without cache logger")
	}
}
func TestRestrictionGateFastPath(t *testing.T) {
	var g restrictionGate
	now := time.Unix(100, 0)
	if g.active(now) {
		t.Fatal("empty gate blocked")
	}
	g.noteAt("cn", "a", time.Minute, 2, now)
	if g.active(now) {
		t.Fatal("below threshold")
	}
	g.noteAt("cn", "b", time.Minute, 2, now)
	if !g.active(now) || g.active(now.Add(30*time.Second)) {
		t.Fatal("hold lifetime incorrect")
	}
}
