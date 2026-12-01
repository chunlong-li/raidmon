package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// 阵列扩容（在线加盘，OCE / migrate option=add）
// ---------------------------------------------------------------------------

// handleExpandInfo 返回可扩容的阵列、可加的盘、以及当前迁移进度。
func (a *App) handleExpandInfo(w http.ResponseWriter, r *http.Request) {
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
	}
	var free []disk
	for _, p := range snap.PDs {
		if p.State == "UGood" && !p.Foreign {
			free = append(free, disk{p.EID, p.Slot, p.Size, sizeToBytes(p.Size), p.Model})
		}
	}
	type vdInfo struct {
		DG       int    `json:"dg"`
		VD       int    `json:"vd"`
		Level    string `json:"level"`
		Size     string `json:"size"`
		State    string `json:"state"`
		Members  int    `json:"members"`
		MinBytes int64  `json:"minBytes"`
		Migrate  string `json:"migrate"` // 迁移/扩容进度描述
	}
	var vds []vdInfo
	for _, v := range snap.VDs {
		members := 0
		var minB int64
		for _, p := range snap.PDs {
			if p.DG != v.DG || p.Foreign {
				continue
			}
			members++
			if b := sizeToBytes(p.Size); b > 0 && (minB == 0 || b < minB) {
				minB = b
			}
		}
		mi := ""
		if st, pr, eta := a.vdOpStatusKind(r.Context(), v.Num, "migrate"); st != "" && !strings.Contains(strings.ToLower(st), "not in progress") {
			mi = taskCN(st)
			if pr != "" && pr != "-" {
				mi += " " + pr + "%"
			}
			if eta != "" && eta != "-" {
				mi += "（剩余 " + etaCN(eta) + "）"
			}
		}
		vds = append(vds, vdInfo{v.DG, v.Num, v.Type, v.Size, v.StateCN, members, minB, mi})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "maintenance": a.maintenanceOn(),
		"vds": vds, "free": free,
	})
}

// vdOpStatusKind 读 VD 的操作状态（cc / migrate / init 等）。
func (a *App) vdOpStatusKind(ctx context.Context, vd int, kind string) (status, progress, eta string) {
	rd, err := a.cli.runJSON(ctx, fmt.Sprintf("/c0/v%d", vd), "show", kind, "J")
	if err != nil {
		return "", "", ""
	}
	if list, ok := rd["VD Operation Status"].([]any); ok && len(list) > 0 {
		if m, ok := list[0].(map[string]any); ok {
			return str(m["Status"]), str(m["Progress%"]), str(m["Estimated Time Left"])
		}
	}
	return "", "", ""
}

// handleExpand 在线加盘扩容。
func (a *App) handleExpand(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !a.requireMaintenance(w) {
		return
	}
	var req struct {
		VD      int       `json:"vd"`
		Drives  []slotRef `json:"drives"`
		Confirm string    `json:"confirm"`
		DryRun  bool      `json:"dryRun"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请求格式错误"})
		return
	}
	if len(req.Drives) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "先选要加进去的盘"})
		return
	}
	snap, err := a.readySnap(r.Context())
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	var vd *VD
	for i := range snap.VDs {
		if snap.VDs[i].Num == req.VD {
			vd = &snap.VDs[i]
			break
		}
	}
	if vd == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "找不到这个虚拟磁盘"})
		return
	}
	if vd.State != "Optl" {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok": false, "error": fmt.Sprintf("阵列当前是「%s」，只有正常（Optimal）状态下才能扩容", vd.StateCN),
		})
		return
	}
	if st, _, _ := a.vdOpStatusKind(r.Context(), req.VD, "migrate"); st != "" && !strings.Contains(strings.ToLower(st), "not in progress") {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "这个阵列已有扩容/迁移在进行中"})
		return
	}
	// RAID 级别与最少盘数
	level := strings.TrimPrefix(strings.ToUpper(vd.Type), "RAID")
	lv := num(level)
	memberCount := 0
	var minB int64
	for _, p := range snap.PDs {
		if p.DG != vd.DG || p.Foreign {
			continue
		}
		memberCount++
		if b := sizeToBytes(p.Size); b > 0 && (minB == 0 || b < minB) {
			minB = b
		}
	}
	var names []string
	var newCount int
	for _, d := range req.Drives {
		var pd *PD
		for i := range snap.PDs {
			if snap.PDs[i].EID == d.EID && snap.PDs[i].Slot == d.Slot {
				pd = &snap.PDs[i]
				break
			}
		}
		if pd == nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "找不到这块盘：" + d.String()})
			return
		}
		if pd.State != "UGood" || pd.Foreign {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"ok": false, "error": fmt.Sprintf("%s 当前是「%s」，只能用未配置可用的盘扩容", d.String(), pd.StateCN),
			})
			return
		}
		if minB > 0 && sizeToBytes(pd.Size) < minB {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"ok": false, "error": fmt.Sprintf("%s 容量 %s 小于阵列成员的最小容量 %s，不能加进这个阵列", d.String(), pd.Size, byteSizeCN(minB)),
			})
			return
		}
		names = append(names, d.String())
		newCount++
	}
	if lv == 1 || lv == 10 {
		if (memberCount+newCount)%2 != 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": fmt.Sprintf("RAID%d 加盘后必须是偶数块（当前 %d + 新增 %d）", lv, memberCount, newCount)})
			return
		}
	}
	if lv == 6 && memberCount+newCount < 4 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "RAID6 至少 4 块盘"})
		return
	}
	if lv == 5 && memberCount+newCount < 3 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "RAID5 至少 3 块盘"})
		return
	}
	label := fmt.Sprintf("%d/%d", vd.DG, vd.Num)
	phrase := fmt.Sprintf("确定给阵列%s加盘扩容 %s", label, strings.Join(names, ","))
	args := []string{fmt.Sprintf("/c0/v%d", req.VD), "start", "migrate", "type=raid" + strconv.Itoa(lv), "option=add", "drives=" + strings.Join(names, ",")}
	plan := map[string]any{
		"level": lv, "drives": names, "membersBefore": memberCount, "membersAfter": memberCount + newCount,
		"command": "storcli " + strings.Join(args, " "),
		"note":    "扩容在后台进行（重建式写入），期间阵列可用但性能下降；完成后容量才会变大，可能还需 expand 才能用满。",
	}
	if req.Confirm != phrase {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "确认短语不正确，请手输：" + phrase, "plan": plan})
		return
	}
	if req.DryRun {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "dryRun": true, "plan": plan,
			"message": fmt.Sprintf("预检通过：%s 从 %d 块扩到 %d 块（未执行）", label, memberCount, memberCount+newCount)})
		return
	}
	out, err := a.cli.RunWrite(r.Context(), args...)
	if err != nil || !strings.Contains(strings.ToLower(string(out)), "status = success") {
		a.audit(r, "expand", label, false, "storcli 返回失败")
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "扩容启动失败", "output": string(out)})
		return
	}
	a.audit(r, "expand", label, true, "加盘扩容："+strings.Join(names, ","))
	a.refreshUntil(r.Context(), 10*time.Second, func(s *Snapshot) bool { return true })
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "message": "已开始扩容（后台重建，进度可在「巡检 / 重建」里看）；完成后需要时可再做 expand 用满容量",
	})
}
