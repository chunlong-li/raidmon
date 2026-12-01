package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// 磁盘替换（手动重建）与回拷（copyback）
// ---------------------------------------------------------------------------

// handleReplaceInfo 列出降级/缺盘的阵列、可用的替换盘、热备与正在重建的盘。
func (a *App) handleReplaceInfo(w http.ResponseWriter, r *http.Request) {
	snap, err := a.readySnap(r.Context())
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	type disk struct {
		EID     int    `json:"eid"`
		Slot    int    `json:"slot"`
		Size    string `json:"size"`
		Model   string `json:"model"`
		StateCN string `json:"stateCn"`
	}
	type badVD struct {
		DG    int    `json:"dg"`
		VD    int    `json:"vd"`
		Level string `json:"level"`
		State string `json:"state"`
		Bad   []disk `json:"bad"`
		Rebld []disk `json:"rebuilding"`
	}
	var free, spares []disk
	for _, p := range snap.PDs {
		switch p.State {
		case "UGood":
			if !p.Foreign {
				free = append(free, disk{p.EID, p.Slot, p.Size, p.Model, p.StateCN})
			}
		case "GHS", "DHS":
			spares = append(spares, disk{p.EID, p.Slot, p.Size, p.Model, p.StateCN})
		}
	}
	var problems []badVD
	for _, v := range snap.VDs {
		b := badVD{DG: v.DG, VD: v.Num, Level: v.Type, State: v.StateCN}
		for _, p := range snap.PDs {
			if p.DG != v.DG || p.Foreign {
				continue
			}
			d := disk{p.EID, p.Slot, p.Size, p.Model, p.StateCN}
			switch p.State {
			case "Msng", "Offln", "UBad", "Dgrd":
				b.Bad = append(b.Bad, d)
			case "Rbld":
				b.Rebld = append(b.Rebld, d)
			}
		}
		if len(b.Bad) > 0 || len(b.Rebld) > 0 || v.State != "Optl" {
			problems = append(problems, b)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "maintenance": a.maintenanceOn(),
		"problems": problems, "free": free, "spares": spares,
	})
}

// handleReplace 执行重建/回拷。
func (a *App) handleReplace(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !a.requireMaintenance(w) {
		return
	}
	var req struct {
		Op         string `json:"op"` // rebuild | copyback
		EID        int    `json:"eid"`
		Slot       int    `json:"slot"`
		TargetEID  int    `json:"targetEid"`
		TargetSlot int    `json:"targetSlot"`
		Confirm    string `json:"confirm"`
		DryRun     bool   `json:"dryRun"`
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
	var pd *PD
	for i := range snap.PDs {
		if snap.PDs[i].EID == req.EID && snap.PDs[i].Slot == req.Slot {
			pd = &snap.PDs[i]
			break
		}
	}
	if pd == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "找不到这块盘"})
		return
	}
	label := fmt.Sprintf("%d:%d", req.EID, req.Slot)
	var phrase string
	var args []string
	switch req.Op {
	case "rebuild":
		if pd.State != "UGood" || pd.Foreign {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"ok": false, "error": fmt.Sprintf("%s 当前是「%s」，只有「未配置可用」的新盘才能开始重建", label, pd.StateCN),
			})
			return
		}
		degraded := false
		for _, v := range snap.VDs {
			if v.State != "Optl" {
				degraded = true
			}
		}
		if !degraded {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "当前没有降级/缺盘的阵列，不需要手动重建"})
			return
		}
		phrase = "确定在" + label + "上开始重建"
		args = []string{fmt.Sprintf("/c0/e%d/s%d", req.EID, req.Slot), "start", "rebuild"}
	case "copyback":
		if pd.State != "Onln" && pd.State != "GHS" && pd.State != "DHS" {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"ok": false, "error": fmt.Sprintf("%s 当前是「%s」，只有在线盘或热备盘能作为回拷源", label, pd.StateCN),
			})
			return
		}
		target := fmt.Sprintf("%d:%d", req.TargetEID, req.TargetSlot)
		var tp *PD
		for i := range snap.PDs {
			if snap.PDs[i].EID == req.TargetEID && snap.PDs[i].Slot == req.TargetSlot {
				tp = &snap.PDs[i]
				break
			}
		}
		if tp == nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "找不到回拷目标盘：" + target})
			return
		}
		if tp.State != "UGood" || tp.Foreign {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"ok": false, "error": fmt.Sprintf("回拷目标 %s 当前是「%s」，必须是未配置可用的盘", target, tp.StateCN),
			})
			return
		}
		phrase = "确定把" + label + "回拷到" + target
		args = []string{fmt.Sprintf("/c0/e%d/s%d", req.EID, req.Slot), "start", "copyback",
			fmt.Sprintf("target=%d:%d", req.TargetEID, req.TargetSlot)}
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "op 只能是 rebuild 或 copyback"})
		return
	}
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
		a.audit(r, "replace-"+req.Op, label, false, "storcli 返回失败")
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "操作失败", "output": string(out)})
		return
	}
	a.audit(r, "replace-"+req.Op, label, true, "磁盘"+req.Op)
	a.refreshUntil(r.Context(), 10*time.Second, func(s *Snapshot) bool { return true })
	msg := "已开始重建（后台进行，进度可在「巡检 / 重建」看）"
	if req.Op == "copyback" {
		msg = "已开始回拷（后台进行）"
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg})
}
