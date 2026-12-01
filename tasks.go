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
// 巡检（Patrol Read）与重建（Rebuild）控制
// ---------------------------------------------------------------------------

type driveTask struct {
	EID      int    `json:"eid"`
	Slot     int    `json:"slot"`
	Status   string `json:"status"`
	StatusCN string `json:"statusCn"`
	Progress string `json:"progress"`
	ETA      string `json:"eta"`
}

// driveTaskStatus 读某块盘的巡检/重建进度（用 J 输出，避免按列切词出错）。
func (a *App) driveTaskStatus(ctx context.Context, eid, slot int, kind string) (status, progress, eta string) {
	rd, err := a.cli.runJSON(ctx, fmt.Sprintf("/c0/e%d/s%d", eid, slot), "show", kind, "J")
	if err != nil {
		return "", "", ""
	}
	for _, key := range []string{"Drive Patrol Read Status", "Drive Rebuild Status", "Drive "} {
		if list, ok := rd[key].([]any); ok && len(list) > 0 {
			if m, ok := list[0].(map[string]any); ok {
				return str(m["Status"]), str(m["Progress%"]), str(m["Estimated Time Left"])
			}
		}
	}
	// 兜底：Response Data 直接是数组
	for _, v := range rd {
		if list, ok := v.([]any); ok && len(list) > 0 {
			if m, ok := list[0].(map[string]any); ok {
				if st := str(m["Status"]); st != "" {
					return st, str(m["Progress%"]), str(m["Estimated Time Left"])
				}
			}
		}
	}
	return "", "", ""
}

// handleTasks 巡检模式、重建速率、每块盘的巡检/重建进度。
func (a *App) handleTasks(w http.ResponseWriter, r *http.Request) {
	snap, err := a.readySnap(r.Context())
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	prMode, prState, prDelay, prNext := "", "", 0, ""
	if rd, err := a.cli.runJSON(r.Context(), "/c0", "show", "patrolread", "J"); err == nil {
		if list, ok := rd["Controller Properties"].([]any); ok {
			for _, it := range list {
				m, ok := it.(map[string]any)
				if !ok {
					continue
				}
				switch str(m["Ctrl_Prop"]) {
				case "PR Mode":
					prMode = str(m["Value"])
				case "PR Current State":
					prState = str(m["Value"])
				case "PR Execution Delay":
					prDelay = num(strings.Fields(str(m["Value"]))[0])
				case "PR Next Start time":
					prNext = str(m["Value"])
				}
			}
		}
	}
	rebuildRate := -1
	if rd, err := a.cli.runJSON(r.Context(), "/c0", "show", "rebuildrate", "J"); err == nil {
		if list, ok := rd["Controller Properties"].([]any); ok {
			for _, it := range list {
				m, ok := it.(map[string]any)
				if !ok || str(m["Ctrl_Prop"]) != "Rebuildrate" {
					continue
				}
				rebuildRate = num(strings.TrimSuffix(str(m["Value"]), "%"))
			}
		}
	}
	var patrol, rebuild []driveTask
	for _, p := range snap.PDs {
		if p.State == "Onln" || p.State == "Rbld" || p.State == "Optl" {
			st, pr, eta := a.driveTaskStatus(r.Context(), p.EID, p.Slot, "patrolread")
			if st != "" && !strings.Contains(strings.ToLower(st), "not in progress") {
				patrol = append(patrol, driveTask{p.EID, p.Slot, st, taskCN(st), pr, etaCN(eta)})
			}
		}
		if p.State == "Rbld" {
			st, pr, eta := a.driveTaskStatus(r.Context(), p.EID, p.Slot, "rebuild")
			rebuild = append(rebuild, driveTask{p.EID, p.Slot, st, taskCN(st), pr, etaCN(eta)})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "maintenance": a.maintenanceOn(),
		"prMode": prMode, "prState": prState, "prDelayHours": prDelay, "prNext": prNext,
		"rebuildRate": rebuildRate,
		"patrol":      patrol, "rebuild": rebuild,
	})
}

func taskCN(s string) string {
	switch {
	case strings.Contains(s, "In progress"):
		return "进行中"
	case strings.Contains(s, "Not in progress"):
		return "未在运行"
	case strings.Contains(s, "Suspended"):
		return "已暂停"
	case strings.Contains(s, "Completed"):
		return "已完成"
	case strings.Contains(s, "Failed"):
		return "失败"
	}
	return s
}

// handleTask 执行巡检/重建相关操作。
func (a *App) handleTask(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !a.requireMaintenance(w) {
		return
	}
	var req struct {
		Op      string `json:"op"` // patrol-start | patrol-stop | patrol-pause | patrol-resume | rebuild-stop | set-rebuildrate
		EID     int    `json:"eid"`
		Slot    int    `json:"slot"`
		Rate    int    `json:"rate"`
		Mode    string `json:"mode"`
		Confirm string `json:"confirm"`
		DryRun  bool   `json:"dryRun"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请求格式错误"})
		return
	}
	var phrase string
	var args []string
	label := fmt.Sprintf("%d:%d", req.EID, req.Slot)
	switch req.Op {
	case "patrol-start":
		phrase = "确定开始巡检"
		args = []string{"/c0", "start", "patrolread"}
	case "patrol-stop":
		phrase = "确定停止巡检"
		args = []string{"/c0", "stop", "patrolread"}
	case "patrol-pause":
		phrase = "确定暂停巡检"
		args = []string{"/c0", "pause", "patrolread"}
	case "patrol-resume":
		phrase = "确定恢复巡检"
		args = []string{"/c0", "resume", "patrolread"}
	case "rebuild-stop":
		if req.EID <= 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "要指定是哪块盘"})
			return
		}
		{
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
			if pd.State != "Rbld" {
				writeJSON(w, http.StatusBadRequest, map[string]any{
					"ok": false, "error": fmt.Sprintf("%s 当前是「%s」，没有在重建，不需要停止", label, pd.StateCN),
				})
				return
			}
		}
		phrase = "确定停止重建 " + label
		args = []string{fmt.Sprintf("/c0/e%d/s%d", req.EID, req.Slot), "stop", "rebuild"}
	case "pr-delay":
		if req.Rate < 1 || req.Rate > 720 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "巡检周期只能是 1–720 小时"})
			return
		}
		phrase = fmt.Sprintf("确定把巡检周期设为%d小时", req.Rate)
		args = []string{"/c0", "set", "patrolread", fmt.Sprintf("delay=%d", req.Rate)}
	case "pr-mode":
		mode := strings.ToLower(strings.TrimSpace(req.Mode))
		switch mode {
		case "auto", "manual":
			phrase = "确定把巡检计划设为" + map[string]string{"auto": "自动", "manual": "手动"}[mode]
			args = []string{"/c0", "set", "patrolread", "on", "mode=" + mode}
		case "off":
			phrase = "确定关闭巡检计划"
			args = []string{"/c0", "set", "patrolread", "off"}
		default:
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "mode 只能是 auto / manual / off"})
			return
		}
	case "set-rebuildrate":
		if req.Rate < 0 || req.Rate > 100 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "重建速率只能是 0–100"})
			return
		}
		phrase = fmt.Sprintf("确定把重建速率设为%d", req.Rate)
		args = []string{"/c0", "set", fmt.Sprintf("rebuildrate=%d", req.Rate)}
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "未知操作"})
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
		a.audit(r, "task-"+req.Op, label, false, "storcli 返回失败")
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "操作失败", "output": string(out)})
		return
	}
	a.audit(r, "task-"+req.Op, label, true, "阵列任务 "+req.Op)
	a.refreshUntil(r.Context(), 8*time.Second, func(s *Snapshot) bool { return true })
	msg := map[string]string{
		"patrol-start":    "已开始巡检（后台运行）",
		"patrol-stop":     "已停止巡检",
		"patrol-pause":    "已暂停巡检",
		"patrol-resume":   "已恢复巡检",
		"rebuild-stop":    "已停止重建（阵列进入降级状态，请尽快换盘）",
		"set-rebuildrate": fmt.Sprintf("重建速率已设为 %d%%", req.Rate),
	}[req.Op]
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg})
}
