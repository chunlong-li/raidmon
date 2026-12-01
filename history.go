package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---------------------------------------------------------------------------
// 历史采样：给温度/CRC 做趋势曲线（默认 5 分钟一条，保留约 7 天）
// ---------------------------------------------------------------------------

type histDisk struct {
	Slot int `json:"slot"`
	Temp int `json:"temp"`
	CRC  int `json:"crc"`
}

type histSample struct {
	At    string     `json:"at"`
	ROC   int        `json:"roc"`
	Disks []histDisk `json:"disks"`
}

type historyStore struct {
	mu   sync.Mutex
	path string
	last time.Time
}

func newHistoryStore(dataDir string) *historyStore {
	return &historyStore{path: filepath.Join(dataDir, "history.jsonl")}
}

// maybeAppend 按配置的间隔记一条（默认 5 分钟）。
func (h *historyStore) maybeAppend(snap *Snapshot, every time.Duration) {
	if h == nil || snap == nil {
		return
	}
	now := time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	if every <= 0 {
		every = 5 * time.Minute
	}
	if !h.last.IsZero() && now.Sub(h.last) < every {
		return
	}
	s := histSample{At: now.Format("2006-01-02 15:04:05"), ROC: snap.Controller.ROCTemp}
	for _, p := range snap.PDs {
		s.Disks = append(s.Disks, histDisk{Slot: p.Slot, Temp: p.Temp, CRC: intOr0(p.UDMACRC)})
	}
	b, err := json.Marshal(s)
	if err != nil {
		return
	}
	f, err := os.OpenFile(h.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	_, _ = f.Write(append(b, '\n'))
	_ = f.Close()
	h.last = now
	h.trimLocked()
}

// trimLocked 文件过大时只保留最后 4000 条（约 14 天）。
func (h *historyStore) trimLocked() {
	st, err := os.Stat(h.path)
	if err != nil || st.Size() < 1<<20 { // 1MB 以下不管
		return
	}
	b, err := os.ReadFile(h.path)
	if err != nil {
		return
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) <= 4000 {
		return
	}
	lines = lines[len(lines)-4000:]
	_ = os.WriteFile(h.path, []byte(strings.Join(lines, "\n")+"\n"), 0o644)
}

// load 读取最近 hours 小时的采样。
func (h *historyStore) load(hours int) []histSample {
	b, err := os.ReadFile(h.path)
	if err != nil {
		return nil
	}
	cutoff := time.Now().Add(-time.Duration(hours) * time.Hour)
	var out []histSample
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var s histSample
		if json.Unmarshal([]byte(line), &s) != nil {
			continue
		}
		if t, err := time.Parse("2006-01-02 15:04:05", s.At); err == nil && t.Before(cutoff) {
			continue
		}
		out = append(out, s)
	}
	return out
}

// handleHistory GET /api/history?hours=24
func (a *App) handleHistory(w http.ResponseWriter, r *http.Request) {
	hours := 24
	if v := r.URL.Query().Get("hours"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 24*14 {
			hours = n
		}
	}
	samples := a.hist.load(hours)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "hours": hours, "samples": samples})
}

func intOr0(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}
