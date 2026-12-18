package server

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRaccoonRegisterBridgeImportsAccount(t *testing.T) {
	rt := testRaccoon()
	dir := t.TempDir()
	// fake 桥脚本：输出一行 JSON（含 payable 的 JWT，由 fakeRaccoon 生成合法 token）
	c := fakeRaccoon("777")
	_, exp, _ := c.Identity(time.Now())
	script := filepath.Join(dir, "fake_bridge.py")
	body := fmt.Sprintf("print('{\"ok\":true,\"account\":{\"access_token\":%q,\"expires_at\":%d,\"uid\":\"777\",\"nickname\":\"Fake\"}}')\n", c.AccessToken, exp*1000)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	h := newTestHandler(t, Config{APIKey: testAPIKey, Raccoon: rt, RaccoonEnabled: true,
		RaccoonRegisterBin: script, RaccoonRegisterPython: "python"})
	res := codeArtsRequest(h, "POST", "/admin/providers/raccoon/accounts/register", testAPIKey, `{"count":1}`)
	if res.Code != 200 {
		t.Fatalf("expected 200 got %d body=%s", res.Code, res.Body.String())
	}
	if !contains(res.Body.String(), `"success":1`) {
		t.Fatalf("unexpected body: %s", res.Body.String())
	}
	// 账号应进入号池
	if list, err := rt.List(t.Context()); err != nil || len(list) != 1 {
		t.Fatalf("account not imported: len=%d err=%v", len(list), err)
	}
}

func TestRaccoonRegisterRejectsCountAndBadBody(t *testing.T) {
	rt := testRaccoon()
	h := newTestHandler(t, Config{APIKey: testAPIKey, Raccoon: rt, RaccoonEnabled: true})
	for _, raw := range []string{`{"count":2}`, `not-json`, ``} {
		res := codeArtsRequest(h, "POST", "/admin/providers/raccoon/accounts/register", testAPIKey, raw)
		if res.Code == 200 {
			t.Fatalf("expected failure for body %q got 200", raw)
		}
	}
}

func TestRaccoonRegisterRedactsStderrAndDoesNotImport(t *testing.T) {
	rt := testRaccoon()
	dir := t.TempDir()
	// fake 桥：往 stderr 打敏感形态 + 退出非零；账号不应被导入
	script := filepath.Join(dir, "bad_bridge.py")
	body := "import sys\nsys.stderr.write('jwt=eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ4In0.sig token=secret123 phone=13800138000\\n')\nsys.exit(1)\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	h := newTestHandler(t, Config{APIKey: testAPIKey, Raccoon: rt, RaccoonEnabled: true,
		RaccoonRegisterBin: script, RaccoonRegisterPython: "python"})
	res := codeArtsRequest(h, "POST", "/admin/providers/raccoon/accounts/register", testAPIKey, `{"count":1}`)
	if res.Code == 200 {
		t.Fatalf("expected failure got 200: %s", res.Body.String())
	}
	for _, secret := range []string{"eyJhbGciOiJIUzI1NiJ9", "secret123", "13800138000"} {
		if contains(res.Body.String(), secret) {
			t.Fatalf("secret leaked in response: %s", res.Body.String())
		}
	}
	if list, err := rt.List(t.Context()); err != nil || len(list) != 0 {
		t.Fatalf("account imported on failure: len=%d err=%v", len(list), err)
	}
}

func TestRaccoonRegisterRejectsUnconfirmedBridgeOutput(t *testing.T) {
	rt := testRaccoon()
	dir := t.TempDir()
	script := filepath.Join(dir, "unconfirmed.py")
	body := "print('{\"ok\":false,\"error\":\"registration_unconfirmed:logged_in_but_not_registered\"}')\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	h := newTestHandler(t, Config{APIKey: testAPIKey, Raccoon: rt, RaccoonEnabled: true,
		RaccoonRegisterBin: script, RaccoonRegisterPython: "python"})
	res := codeArtsRequest(h, "POST", "/admin/providers/raccoon/accounts/register", testAPIKey, `{"count":1}`)
	if res.Code == 200 {
		t.Fatalf("expected failure got 200: %s", res.Body.String())
	}
	if list, err := rt.List(t.Context()); err != nil || len(list) != 0 {
		t.Fatalf("account imported on unconfirmed: len=%d err=%v", len(list), err)
	}
}

func TestRedactBridgeDetail(t *testing.T) {
	in := "jwt eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ4In0.sig token=abc123 phone 13800138000\nAuthorization: Bearer abcdefgh12345678"
	out := redactBridgeDetail(in, 1000)
	for _, leak := range []string{"eyJhbGciOiJIUzI1NiJ9", "abc123", "13800138000", "abcdefgh12345678"} {
		if contains(out, leak) {
			t.Fatalf("leak %q in %q", leak, out)
		}
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
