package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
)

// 面板登录：HTTP Basic + 加盐迭代哈希（不存明文，不引第三方库）。

const authIterations = 120000

// hashPassword 用 salt 迭代 sha256 计算密码哈希。
func hashPassword(salt, password string) string {
	h := sha256.Sum256([]byte(salt + password))
	key := h[:]
	for i := 1; i < authIterations; i++ {
		m := hmac.New(sha256.New, key)
		m.Write([]byte(salt + password))
		key = m.Sum(nil)
	}
	return hex.EncodeToString(key)
}

// newSalt 生成随机盐。
func newSalt() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "raidmon-static-salt"
	}
	return hex.EncodeToString(b)
}

// authEnabled 面板是否启用了登录（命令行 -auth 优先，其次配置）。
func (a *App) authEnabled() bool {
	if a.auth != "" {
		return true
	}
	cfg := a.config()
	return cfg.Auth.Enabled && cfg.Auth.User != "" && cfg.Auth.Hash != ""
}

// checkAuth 校验用户名/密码。
func (a *App) checkAuth(user, pass string) bool {
	if a.auth != "" {
		u, p, _ := cutOnce(a.auth, ":")
		return subtle.ConstantTimeCompare([]byte(user), []byte(u)) == 1 &&
			subtle.ConstantTimeCompare([]byte(pass), []byte(p)) == 1
	}
	cfg := a.config()
	if !cfg.Auth.Enabled || cfg.Auth.User == "" || cfg.Auth.Hash == "" {
		return true
	}
	if user != cfg.Auth.User {
		return false
	}
	got := hashPassword(cfg.Auth.Salt, pass)
	return subtle.ConstantTimeCompare([]byte(got), []byte(cfg.Auth.Hash)) == 1
}

// withAuth 给所有路由加 Basic 认证（未启用时直通）。
func (a *App) withAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !a.authEnabled() || r.URL.Path == "/metrics" {
			next.ServeHTTP(w, r)
			return
		}
		u, p, ok := r.BasicAuth()
		if !ok || !a.checkAuth(u, p) {
			w.Header().Set("WWW-Authenticate", `Basic realm="raidmon", charset="UTF-8"`)
			http.Error(w, "需要登录", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func cutOnce(s, sep string) (string, string, bool) {
	for i := 0; i+len(sep) <= len(s); i++ {
		if s[i:i+len(sep)] == sep {
			return s[:i], s[i+len(sep):], true
		}
	}
	return s, "", false
}
