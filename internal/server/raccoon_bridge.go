package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	rc "workbuddy2api/internal/providers/raccoon"
)

// raccoonRegisterScript 默认桥脚本路径（相对 config 文件目录）。
const raccoonRegisterScript = "scripts/raccoon_route_b_bridge.py"

func (h *Handler) registerRaccoonRegister() {
	h.mux.HandleFunc("POST /admin/providers/raccoon/accounts/register", h.withFrontend(h.raccoonRegister))
}

// raccoonRegisterBridgeOut 桥脚本 stdout JSON 契约。
type raccoonRegisterBridgeOut struct {
	OK      bool   `json:"ok"`
	Error   string `json:"error,omitempty"`
	Account *struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token,omitempty"`
		ExpiresAt    int64  `json:"expires_at"`
		UID          string `json:"uid"`
		Nickname     string `json:"nickname"`
		Phone        string `json:"phone"`
		RegisteredAt string `json:"registered_at"`
	} `json:"account,omitempty"`
}

type raccoonRegisterReq struct {
	Count      int    `json:"count"`
	Keyword    string `json:"ecode_keyword"`
	Headless   *bool  `json:"headless"`
	Group      string `json:"group"`
	PollSecond int    `json:"poll_seconds"`
}

func (h *Handler) raccoonRegisterScript() string {
	if p := strings.TrimSpace(h.cfg.RaccoonRegisterBin); p != "" {
		return p
	}
	if p := strings.TrimSpace(os.Getenv("RACCOON_REGISTER_BIN")); p != "" {
		return p
	}
	if h.cfg.ConfigPath != "" {
		candidate := filepath.Join(filepath.Dir(h.cfg.ConfigPath), raccoonRegisterScript)
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	return raccoonRegisterScript
}

// raccoonRegister 跑一次 Python 注册流程（路线 B：指纹浏览器只取 captcha_token，
// 发码/登录/confirm 纯 HTTP），把注册出的账号按既有 raccoon 账号模型导入账号池。
//
// 一次只允许注册 1 个号（桥脚本逐个跑，避免并发撞 IP 频控）。
// 返回 {"success":1,"account_id":...,"group":...}；失败 {"success":0,"error":...}。
func (h *Handler) raccoonRegister(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if h.cfg.Raccoon == nil {
		raccoonError(w, rc.Fail(503, "raccoon_unavailable"))
		return
	}
	raw, readErr := io.ReadAll(io.LimitReader(r.Body, 8<<10))
	var req raccoonRegisterReq
	if readErr != nil || len(raw) == 0 || json.Unmarshal(raw, &req) != nil {
		raccoonError(w, rc.Fail(400, "invalid_raccoon_register"))
		return
	}
	if req.Count == 0 {
		req.Count = 1
	}
	if req.Count != 1 {
		raccoonError(w, rc.Fail(400, "register_count_must_be_one"))
		return
	}
	if req.Keyword == "" {
		req.Keyword = "商汤科技"
	}
	headless := false
	if req.Headless != nil {
		headless = *req.Headless
	}
	script := h.raccoonRegisterScript()
	args := []string{script, "--ecode-keyword", req.Keyword}
	if headless {
		args = append(args, "--headless")
	}
	if req.PollSecond > 0 {
		args = append(args, "--poll-seconds", strconv.Itoa(req.PollSecond))
	}
	python := strings.TrimSpace(h.cfg.RaccoonRegisterPython)
	if python == "" {
		python = "python"
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, python, args...)
	if dir := filepath.Dir(h.cfg.ConfigPath); dir != "" && dir != "." {
		cmd.Dir = dir
	}
	cmd.Env = os.Environ()
	out, err := cmd.Output()
	if err != nil {
		stderr := ""
		if ee, ok := err.(*exec.ExitError); ok {
			stderr = strings.TrimSpace(string(ee.Stderr))
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"success": 0,
			"error":   "raccoon_register_failed",
			"detail":  redactBridgeDetail(stderr, 200),
		})
		return
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	last := ""
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.HasPrefix(strings.TrimSpace(lines[i]), "{") {
			last = strings.TrimSpace(lines[i])
			break
		}
	}
	var res raccoonRegisterBridgeOut
	if last == "" || json.Unmarshal([]byte(last), &res) != nil || !res.OK || res.Account == nil ||
		res.Account.AccessToken == "" {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"success": 0,
			"error":   "raccoon_register_no_account",
			"detail":  truncateText(res.Error, 200),
		})
		return
	}
	desc := res.Account
	cred := rc.Credential{AccessToken: desc.AccessToken, RefreshToken: desc.RefreshToken}
	label := strings.TrimSpace(req.Group)
	if label == "" {
		label = desc.Nickname
	}
	if label == "" {
		label = "小浣熊"
	}
	id, err := h.cfg.Raccoon.Import(r.Context(), cred, label, "")
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{
			"success": 0,
			"error":   "raccoon_import_failed",
			"detail":  truncateText(err.Error(), 200),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success":    1,
		"account_id": id,
		"group":      label,
		"expires_at": desc.ExpiresAt,
	})
}

func truncateText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// redactBridgeDetail 清理子进程 stderr 再返回前端：去掉可能包含的
// 凭据形态（JWT、Bearer、token=<...>、长数字串）并截断。
// 绝不返回完整环境变量、命令行或凭据。
func redactBridgeDetail(s string, n int) string {
	if s == "" {
		return ""
	}
	// JWT（三段 base64url，点连接）
	jwt := regexp.MustCompile(`eyJ[A-Za-z0-9_\-]+\.[A-Za-z0-9_\-]+\.[A-Za-z0-9_\-]+`)
	s = jwt.ReplaceAllString(s, "<REDACTED>")
	// Bearer ...
	bearer := regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._\-]{8,}`)
	s = bearer.ReplaceAllString(s, "Bearer <REDACTED>")
	// key=value 形态的 token/secret/password/key
	kv := regexp.MustCompile(`(?i)\b(token|secret|password|api[-_]?key|access[-_]?token|refresh[-_]?token|captcha[-_]?token)\s*[=:]\s*[^\s"']+`)
	s = kv.ReplaceAllString(s, "$1=<REDACTED>")
	// 11 位手机号或 6 位验证码形态的纯数字串（保守：只打掉长数字）
	longnum := regexp.MustCompile(`\b\d{7,}\b`)
	s = longnum.ReplaceAllString(s, "<NUM>")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) > n {
		s = s[:n] + "…"
	}
	return s
}
