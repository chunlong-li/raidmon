package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// 赞助提示：每台机器（每次安装）只自动弹一次，记在数据目录里，与浏览器无关。

func (a *App) sponsorFlagPath() string {
	return filepath.Join(a.dataDir, "sponsor-shown.json")
}

// sponsorShown 是否已经自动弹过。
func (a *App) sponsorShown() bool {
	_, err := os.Stat(a.sponsorFlagPath())
	return err == nil
}

// handleSponsorState GET /api/sponsor/state -> {shown:bool}
func (a *App) handleSponsorState(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "shown": a.sponsorShown()})
}

// handleSponsorSeen POST /api/sponsor/seen —— 标记"已弹过"（幂等）
func (a *App) handleSponsorSeen(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if a.sponsorShown() {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "shown": true})
		return
	}
	rec := map[string]any{"at": time.Now().Format("2006-01-02 15:04:05"), "ip": clientIP(r)}
	b, _ := json.Marshal(rec)
	if err := os.WriteFile(a.sponsorFlagPath(), b, 0o644); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "shown": true})
}
