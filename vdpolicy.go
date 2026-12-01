package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// 阵列（VD）策略在线调整：写缓存 / 读预读 / IO 策略 / 磁盘缓存 / 访问策略
// ---------------------------------------------------------------------------

type vdPolicy struct {
	DG         int    `json:"dg"`
	VD         int    `json:"vd"`
	Level      string `json:"level"`
	Size       string `json:"size"`
	Name       string `json:"name"`
	Cache      string `json:"cache"`      // 原始串，如 RWBD
	WriteCache string `json:"writeCache"` // WB / WT / AWB
	ReadCache  string `json:"readCache"`  // R / NR
	IOPolicy   string `json:"ioPolicy"`   // C / D
	PDPolicy   string `json:"pdPolicy"`   // On / Off / Default
	Strip      string `json:"strip"`      // "64 KB"
	Access     string `json:"access"`     // RW / RO
}

// vdPolicyOf 读某个 VD 的策略：概要（Cache 串）来自 show J，细项来自 show all。
func (a *App) vdPolicyOf(ctx context.Context, v VD) (vdPolicy, bool) {
	p := vdPolicy{VD: v.Num, DG: v.DG, Level: v.Type, Size: v.Size, Name: v.Name}
	if rd, err := a.cli.runJSON(ctx, fmt.Sprintf("/c0/v%d", v.Num), "show", "J"); err == nil {
		if list, ok := rd["Virtual Drives"].([]any); ok {
			for _, it := range list {
				m, ok := it.(map[string]any)
				if !ok || str(m["DG/VD"]) != fmt.Sprintf("%d/%d", v.DG, v.Num) {
					continue
				}
				p.Cache = str(m["Cache"])
				p.Access = str(m["Access"])
				if n := str(m["Name"]); n != "" {
					p.Name = n
				}
			}
		}
	}
	out, err := a.cli.run(ctx, fmt.Sprintf("/c0/v%d", v.Num), "show", "all")
	if err != nil {
		return p, true
	}
	for _, line := range strings.Split(string(out), "\n") {
		t := strings.TrimSpace(line)
		k, val, ok := strings.Cut(t, "=")
		if !ok {
			continue
		}
		k, val = strings.TrimSpace(k), strings.TrimSpace(val)
		switch k {
		case "Strip Size":
			p.Strip = val
		case "Write Cache(initial setting)":
			p.WriteCache = val
		case "Disk Cache Policy":
			p.PDPolicy = val
		}
	}
	if p.Cache != "" {
		if strings.HasPrefix(p.Cache, "NR") {
			p.ReadCache = "NR"
		} else {
			p.ReadCache = "R"
		}
		if strings.Contains(p.Cache, "AWB") {
			p.WriteCache = "AWB"
		} else if strings.Contains(p.Cache, "WT") {
			p.WriteCache = "WT"
		} else if strings.Contains(p.Cache, "WB") {
			p.WriteCache = "WB"
		}
		if strings.HasSuffix(p.Cache, "C") {
			p.IOPolicy = "C"
		} else {
			p.IOPolicy = "D"
		}
	}
	return p, true
}

// handleVDPolicy 列出所有 VD 的策略。
func (a *App) handleVDPolicy(w http.ResponseWriter, r *http.Request) {
	snap, err := a.readySnap(r.Context())
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	var out []vdPolicy
	for _, v := range snap.VDs {
		if p, ok := a.vdPolicyOf(r.Context(), v); ok {
			out = append(out, p)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "maintenance": a.maintenanceOn(), "vds": out})
}

// handleVDSetPolicy 在线调整策略。
func (a *App) handleVDSetPolicy(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !a.requireMaintenance(w) {
		return
	}
	var req struct {
		VD      int    `json:"vd"`
		Write   string `json:"write"` // WB | WT | AWB | ""
		Read    string `json:"read"`  // RA | NoRA | ""
		IO      string `json:"io"`    // Cached | Direct | ""
		PD      string `json:"pd"`    // On | Off | Default | ""
		Confirm string `json:"confirm"`
		DryRun  bool   `json:"dryRun"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请求格式错误"})
		return
	}
	snap, err := a.readySnap(r.Context())
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	var target *VD
	for i := range snap.VDs {
		if snap.VDs[i].Num == req.VD {
			target = &snap.VDs[i]
			break
		}
	}
	if target == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "找不到这个虚拟磁盘"})
		return
	}
	label := fmt.Sprintf("%d/%d", target.DG, target.Num)
	args := []string{fmt.Sprintf("/c0/v%d", req.VD), "set"}
	var parts []string
	add := func(key, val, name string) bool {
		switch val {
		case "":
			return true
		case "WB", "WT", "AWB", "RA", "NoRA", "Cached", "Direct", "On", "Off", "Default":
			args = append(args, key+"="+val)
			parts = append(parts, name+"="+val)
			return true
		}
		return false
	}
	if !add("wrcache", req.Write, "写缓存") || !add("rdcache", req.Read, "读预读") ||
		!add("iopolicy", req.IO, "IO策略") || !add("pdcache", req.PD, "盘缓存") {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "策略取值不合法"})
		return
	}
	if len(parts) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "没有要修改的项"})
		return
	}
	phrase := "确定调整阵列" + label + "的策略"
	if req.Confirm != phrase {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "确认短语不正确，请手输：" + phrase})
		return
	}
	if req.DryRun {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "dryRun": true,
			"message": "将执行：storcli " + strings.Join(args, " ") + "（未执行）",
		})
		return
	}
	out, err := a.cli.RunWrite(r.Context(), args...)
	if err != nil || !strings.Contains(strings.ToLower(string(out)), "status = success") {
		a.audit(r, "vd-policy", label, false, "storcli 返回失败")
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "调整失败", "output": string(out)})
		return
	}
	a.audit(r, "vd-policy", label, true, strings.Join(parts, " "))
	a.refreshUntil(r.Context(), 8*time.Second, func(s *Snapshot) bool { return true })
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "策略已调整：" + strings.Join(parts, "、")})
}
