package upstream

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"testing"
	"testing/synctest"
	"time"

	"workbuddy2api/internal/auth"
)

func TestChatAdmissionHeaderTimeoutDuringAuthorization(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New()
		sent, admitted, observed, entered := false, false, false, false
		c.HTTP.Transport = rtFunc(func(*http.Request) (*http.Response, error) {
			sent = true
			return nil, errors.New("unexpected POST")
		})
		ctx := WithChatObserver(t.Context(), func(event ChatObservation) {
			if event.Phase == "result" {
				observed = true
				if event.Dispatched {
					t.Error("unstarted POST marked dispatched")
				}
			}
		})
		ctx = WithChatAdmission(ctx, func(wait context.Context) error {
			entered = true
			<-wait.Done()
			return nil
		}, func() error { admitted = true; return nil })
		_, _, _, _, err := c.chatStreamPrepared(ctx, &auth.Auth{UID: "test"}, []byte(`{"model":"glm-5.3-flash"}`), StreamPolicy{HeaderWait: time.Second})
		if !errors.Is(err, ErrStreamHeaderTimeout) || !entered || !observed || sent || admitted {
			t.Fatalf("gate=%v result=%v sent=%v start=%v err=%v", entered, observed, sent, admitted, err)
		}
	})
}

func TestChatProxyDeadlineAlsoBoundsRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New()
		sent := false
		c.HTTP.Transport = rtFunc(func(*http.Request) (*http.Response, error) {
			sent = true
			return nil, errors.New("unexpected refresh")
		})
		c.DialProxy = func(string, string) (*url.URL, error) {
			time.Sleep(20 * time.Second)
			return nil, nil
		}
		start := time.Now()
		ctx := WithChatProxyDeadline(t.Context(), start.Add(15*time.Second))
		ctx = WithProxyObserver(ctx, func(*url.URL) { t.Error("refresh reported chat proxy") })
		a := &auth.Auth{UID: "test", RefreshToken: "synthetic"}
		_, err := c.refreshCredential(ctx, a, a.Snapshot())
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 15*time.Second {
			t.Fatalf("refresh waited %v: %v", time.Since(start), err)
		}
		time.Sleep(6 * time.Second)
		synctest.Wait()
		if sent || len(c.proxyWaiters) > 0 {
			t.Fatal("late refresh or leaked proxy waiter")
		}
	})
}

func TestChatProxyDeadlineHandlesBrokenManager(t *testing.T) {
	c := New()
	c.DialProxy = func(string, string) (*url.URL, error) { panic("sensitive proxy state") }
	ctx := WithChatProxyDeadline(t.Context(), time.Now().Add(time.Second))
	_, err := c.proxyClientForContext(ctx, &auth.Auth{UID: "test"})
	if !errors.Is(err, ErrNoProxyNode) || len(c.proxyWaiters) > 0 {
		t.Fatal("broken manager did not release lookup and fail closed")
	}
}
