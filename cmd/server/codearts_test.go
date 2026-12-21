package main

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"workbuddy2api/internal/codeartsruntime"
	"workbuddy2api/internal/reqproxy"
)

func TestCodeArtsLoginOnlyBindsDuringExchange(t *testing.T) {
	cfg := reqproxy.DefaultConfig()
	cfg.StateFile = filepath.Join(t.TempDir(), "proxy.json")
	m, err := reqproxy.NewManager(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	m.Update(func(st *reqproxy.State) { st.Enabled = true })
	if _, err := m.ImportManualNodes("http://127.0.0.1:8080", ""); err != nil {
		t.Fatal(err)
	}
	network := &standardCodeArtsTransport{manager: m}
	defer network.Close()
	if _, err := network.client(context.Background(), "", "login"); err != nil {
		t.Fatal(err)
	}
	if _, bindings := m.Views(); len(bindings) != 0 {
		t.Fatal("local URL generation consumed a proxy")
	}
	if _, err := network.client(context.Background(), "abc", "login"); err != nil {
		t.Fatal(err)
	}
	if _, bindings := m.Views(); len(bindings) != 1 || bindings[0].UID != "codearts-login-abc" {
		t.Fatalf("unexpected login bindings: %+v", bindings)
	}
}

func TestCodeArtsHandoffQuiescenceRequiresLiveManagementScope(t *testing.T) {
	if _, err := codeArtsHandoffQuiesce(context.Background()); !errors.Is(err, codeartsruntime.ErrUnavailable) {
		t.Fatal("recovery admitted outside managed request", err)
	}
	ctx, end := codeartsruntime.BeginHandoffQuiescence(context.Background())
	defer end()
	copy := context.WithoutCancel(ctx)
	if release, err := codeArtsHandoffQuiesce(copy); err != nil {
		t.Fatal("live management proof rejected", err)
	} else {
		release()
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := codeArtsHandoffQuiesce(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled recovery was admitted", err)
	}
	end()
	if _, err := codeArtsHandoffQuiesce(copy); !errors.Is(err, codeartsruntime.ErrUnavailable) {
		t.Fatal("proof survived management handler exit", err)
	}
}

func TestCodeArtsConfigOffIsOmittedAndDoesNotOpenBackend(t *testing.T) {
	cfg := &Config{}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"codearts"`) {
		t.Fatal("nil provider changed legacy overlap input")
	}
	for _, c := range []*CodeArtsConfig{nil, {Enabled: false, CredentialBackend: "does-not-exist"}} {
		cfg.CodeArts = c
		rt, closeFn, err := openCodeArts(cfg, nil, nil)
		if err != nil || rt != nil {
			t.Fatalf("disabled provider opened backend: %v", err)
		}
		closeFn()
	}
}

func TestCodeArtsConfigRejectsUnsafeBackendAndBounds(t *testing.T) {
	for _, cfg := range []CodeArtsConfig{
		{Enabled: true, CredentialBackend: "json", BackendIdentity: "test"},
		{Enabled: true, CredentialBackend: "pass", BackendIdentity: "test", PassDirectory: "relative"},
		{MaxInFlight: 101}, {LeaseTTL: "1s"}, {RefreshTimeout: "1h"},
		{QueueCapacity: -1}, {QueueCapacity: 10001}, {QueueWait: "0s"}, {QueueWait: "61s"},
		{ModelRefreshInterval: "59s"}, {ModelRefreshInterval: "25h"},
		{ModelRefreshTimeout: "4s"}, {ModelRefreshTimeout: "4m"},
	} {
		if cfg.validate() == nil {
			t.Fatalf("accepted unsafe CodeArts configuration: backend=%q", cfg.CredentialBackend)
		}
	}
	cfg := CodeArtsConfig{Enabled: true, CredentialBackend: "pass", BackendIdentity: "test", PassDirectory: t.TempDir(), MaxInFlight: 1, LeaseTTL: "1m", RefreshTimeout: "45s", ModelRefreshInterval: "1h", ModelRefreshTimeout: "45s"}
	if err := cfg.validate(); err != nil {
		t.Fatal(err)
	}
}
