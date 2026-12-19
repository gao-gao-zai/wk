package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"workbuddy2api/internal/auth"
)

type rotationStore struct{ auth.SharedAuthority }

func (*rotationStore) Update(ctx context.Context, _ string, fn func(json.RawMessage) (json.RawMessage, error)) error {
	if _, err := fn(nil); err != nil {
		return err
	}
	return ctx.Err()
}

func TestDispatchDeadlineDoesNotDiscardRotatedCredential(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "fixture.json")
		raw := []byte(`{"accessToken":"old","refreshToken":"original","uid":"u","enterpriseId":"e"}`)
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		a, err := auth.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		a.FilePath = path
		defer auth.SetSharedAuthority(&rotationStore{})()
		var requests int
		c := testClient(func(r *http.Request) (*http.Response, error) {
			requests++
			switch r.URL.Path {
			case "/v2/plugin/auth/token/refresh":
				time.Sleep(2 * time.Second)
				return jsonResp(200, `{"code":0,"data":{"accessToken":"updated","refreshToken":"rotated","expiresIn":3600}}`), nil
			case "/v2/plugin/account":
				return jsonResp(200, `{"code":0,"data":{"uid":"u","enterpriseId":"e"}}`), nil
			}
			return nil, errors.New("unexpected request")
		})
		c.RefreshIdentityCheck = "strict"
		ctx := WithChatProxyDeadline(t.Context(), time.Now().Add(time.Second))
		persisted, err := c.RefreshForDispatch(ctx, a)
		if !persisted || err != nil || requests != 2 {
			t.Fatalf("refresh persisted=%t calls=%d error=%v", persisted, requests, err)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		saved, err := auth.Parse(b)
		if err != nil || saved.Snapshot().RefreshToken != "rotated" {
			t.Fatal("rotated credentials not committed")
		}
		if _, err := c.RefreshForDispatch(ctx, a); !errors.Is(err, context.DeadlineExceeded) || requests != 2 {
			t.Fatal("late refresh allowed")
		}
	})
}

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
