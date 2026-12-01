package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// 热备盘（hot spare）：全局 / 指定阵列
// ---------------------------------------------------------------------------

// handleSpares 返回可设为热备的盘、现有热备、以及可选的阵列。
func (a *App) handleSpares(w http.ResponseWriter, r *http.Request) {
	snap, err := a.readySnap(r.Context())
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	type disk struct {
		EID       int    `json:"eid"`
		Slot      int    `json:"slot"`
		Size      string `json:"size"`
		SizeBytes int64  `json:"sizeBytes"`
		Model     string `json:"model"`
		StateCN   string `json:"stateCn"`
		DG        int    `json:"dg"`
	}
	var free, spares []disk
	for _, p := range snap.PDs {
		d := disk{p.EID, p.Slot, p.Size, sizeToBytes(p.Size), p.Model, p.StateCN, p.DG}
		switch p.State {
		case "UGood":
			if !p.Foreign {
				free = append(free, d)
			}
		case "GHS", "DHS":
			spares = append(spares, d)
		}
	}
	// 每个 DG 里最小成员容量，用来提示"热备盘不能比成员小"
	minByDG := map[int]int64{}
	for _, p := range snap.PDs {
		if p.DG < 0 || p.Foreign {
			continue
		}
		b := sizeToBytes(p.Size)
		if b == 0 {
			continue
		}
		if cur, ok := minByDG[p.DG]; !ok || b < cur {
			minByDG[p.DG] = b
		}
	}
	type vdInfo struct {
		DG    int    `json:"dg"`
		Level string `json:"level"`
		Size  string `json:"size"`
	}
	var vds []vdInfo
	for _, v := range snap.VDs {
		vds = append(vds, vdInfo{v.DG, v.Type, v.Size})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "maintenance": a.maintenanceOn(),
		"free": free, "spares": spares, "vds": vds,
	})
}

// handleSpare 设置/取消热备。
func (a *App) handleSpare(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !a.requireMaintenance(w) {
		return
	}
	var req struct {
		EID     int    `json:"eid"`
		Slot    int    `json:"slot"`
		Op      string `json:"op"` // add | remove
		DG      int    `json:"dg"` // -1=全局；>=0 指定阵列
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
	case "add":
		if pd.State != "UGood" || pd.Foreign {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"ok": false, "error": fmt.Sprintf("%s 当前是「%s」，只能把「未配置可用」的盘设为热备", label, pd.StateCN),
			})
			return
		}
		if req.DG >= 0 {
			phrase = fmt.Sprintf("确定设为阵列%d的专属热备 %s", req.DG, label)
			args = []string{fmt.Sprintf("/c0/e%d/s%d", req.EID, req.Slot), "add", "hotsparedrive", fmt.Sprintf("DGs=%d", req.DG)}
		} else {
			phrase = "确定设为全局热备 " + label
			args = []string{fmt.Sprintf("/c0/e%d/s%d", req.EID, req.Slot), "add", "hotsparedrive"}
		}
		// 容量提示：热备盘不能小于成员，否则起不到保护作用
		if req.DG >= 0 {
			if min := minMemberBytes(snap, req.DG); min > 0 && sizeToBytes(pd.Size) < min {
				writeJSON(w, http.StatusBadRequest, map[string]any{
					"ok":    false,
					"error": fmt.Sprintf("%s 容量 %s 小于阵列 %d 成员的最小容量 %s，不能做该阵列的热备", label, pd.Size, req.DG, byteSizeCN(min)),
				})
				return
			}
		}
	case "remove":
		if pd.State != "GHS" && pd.State != "DHS" {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"ok": false, "error": fmt.Sprintf("%s 当前是「%s」，不是热备盘", label, pd.StateCN),
			})
			return
		}
		phrase = "确定取消热备 " + label
		args = []string{fmt.Sprintf("/c0/e%d/s%d", req.EID, req.Slot), "delete", "hotsparedrive"}
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "op 只能是 add 或 remove"})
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
		a.audit(r, "spare-"+req.Op, label, false, "storcli 返回失败")
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "操作失败", "output": string(out)})
		return
	}
	a.audit(r, "spare-"+req.Op, label, true, "热备盘 "+req.Op)
	a.refreshUntil(r.Context(), 10*time.Second, func(s *Snapshot) bool {
		for _, p := range s.PDs {
			if p.EID == req.EID && p.Slot == req.Slot {
				if req.Op == "add" {
					return p.State == "GHS" || p.State == "DHS"
				}
				return p.State == "UGood"
			}
		}
		return false
	})
	msg := "已设为热备盘"
	if req.Op == "remove" {
		msg = "已取消热备"
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg})
}

// minMemberBytes 某个 DG 里最小的成员盘容量。
func minMemberBytes(snap *Snapshot, dg int) int64 {
	var min int64
	for _, p := range snap.PDs {
		if p.DG != dg || p.Foreign {
			continue
		}
		if b := sizeToBytes(p.Size); b > 0 && (min == 0 || b < min) {
			min = b
		}
	}
	return min
}
