package main

import (
	"archive/zip"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// 1) SMART 自检（短/长/中止）
// ---------------------------------------------------------------------------

// handleSelfTest 对某块盘启动/中止 SMART 自检。
func (a *App) handleSelfTest(w http.ResponseWriter, r *http.Request) {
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
		Kind    string `json:"kind"` // short | long | abort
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
	if pd == nil || pd.DID <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "找不到这块盘（或拿不到 DID）"})
		return
	}
	label := fmt.Sprintf("%d:%d", req.EID, req.Slot)
	var args []string
	var phrase string
	switch req.Kind {
	case "short":
		phrase = "确定开始短自检 " + label
		args = []string{"-d", fmt.Sprintf("megaraid,%d", pd.DID), "-t", "short", a.sm.Dev}
	case "long":
		phrase = "确定开始长自检 " + label
		args = []string{"-d", fmt.Sprintf("megaraid,%d", pd.DID), "-t", "long", a.sm.Dev}
	case "abort":
		phrase = "确定中止自检 " + label
		args = []string{"-d", fmt.Sprintf("megaraid,%d", pd.DID), "-X", a.sm.Dev}
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "kind 只能是 short / long / abort"})
		return
	}
	if req.Confirm != phrase {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "确认短语不正确，请手输：" + phrase})
		return
	}
	if req.DryRun {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "dryRun": true,
			"message": "将执行：smartctl " + strings.Join(args, " ") + "（未执行）"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "smartctl", args...)
	out, err := cmd.CombinedOutput()
	if err != nil && !strings.Contains(string(out), "TEST") && len(out) < 40 {
		a.audit(r, "selftest-"+req.Kind, label, false, err.Error())
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "smartctl 执行失败", "output": string(out)})
		return
	}
	a.audit(r, "selftest-"+req.Kind, label, true, "SMART 自检 "+req.Kind)
	msg := "已开始" + map[string]string{"short": "短", "long": "长", "abort": ""}[req.Kind] + "自检（后台进行，长自检可能要几小时）"
	if req.Kind == "abort" {
		msg = "已中止自检"
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg, "output": string(out)})
}

// ---------------------------------------------------------------------------
// 2) 访问策略 / 引导盘（扩展 VD 策略）
// ---------------------------------------------------------------------------

// handleVDAccess 设置 VD 访问策略或引导盘。
func (a *App) handleVDAccess(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !a.requireMaintenance(w) {
		return
	}
	var req struct {
		VD      int    `json:"vd"`
		Op      string `json:"op"` // access | boot
		Value   string `json:"value"`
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
	label := fmt.Sprintf("%d/%d", vd.DG, vd.Num)
	var args []string
	var phrase string
	switch req.Op {
	case "access":
		switch req.Value {
		case "RW":
			phrase = "确定把阵列" + label + "设为读写"
		case "RO":
			phrase = "确定把阵列" + label + "设为只读"
		default:
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "value 只能是 RW 或 RO"})
			return
		}
		args = []string{fmt.Sprintf("/c0/v%d", req.VD), "set", "accesspolicy=" + req.Value}
	case "boot":
		switch req.Value {
		case "on":
			phrase = "确定把阵列" + label + "设为引导盘"
		case "off":
			phrase = "确定取消阵列" + label + "的引导"
		default:
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "value 只能是 on 或 off"})
			return
		}
		args = []string{fmt.Sprintf("/c0/v%d", req.VD), "set", "bootdrive=" + req.Value}
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "op 只能是 access 或 boot"})
		return
	}
	if req.Confirm != phrase {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "确认短语不正确，请手输：" + phrase})
		return
	}
	if req.DryRun {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "dryRun": true,
			"message": "将执行：storcli " + strings.Join(args, " ") + "（未执行）"})
		return
	}
	out, err := a.cli.RunWrite(r.Context(), args...)
	if err != nil || !strings.Contains(strings.ToLower(string(out)), "status = success") {
		a.audit(r, "vd-"+req.Op, label, false, "storcli 返回失败")
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "操作失败", "output": string(out)})
		return
	}
	a.audit(r, "vd-"+req.Op, label, true, phrase)
	a.refreshUntil(r.Context(), 8*time.Second, func(s *Snapshot) bool { return true })
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": phrase[2:] + " 已生效"})
}

// ---------------------------------------------------------------------------
// 3) 诊断包（zip）
// ---------------------------------------------------------------------------

// handleDiagnostics 打包一份诊断材料：版本、配置摘要、状态 JSON、事件、控制器原始输出、审计与运行日志。
func (a *App) handleDiagnostics(w http.ResponseWriter, r *http.Request) {
	stamp := time.Now().Format("20060102-1504")
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", "raidmon-diag-"+stamp+".zip"))
	zw := zip.NewWriter(w)
	defer zw.Close()

	add := func(name string, data []byte) {
		if len(data) == 0 {
			return
		}
		hdr := &zip.FileHeader{Name: name, Method: zip.Deflate, Modified: time.Now()}
		if f, err := zw.CreateHeader(hdr); err == nil {
			_, _ = f.Write(data)
		}
	}
	addText := func(name string, s string) { add(name, []byte(s)) }

	// 版本与配置
	if snap, err := a.readySnap(r.Context()); err == nil {
		addText("config-summary.txt", renderConfigSummary(snap, stamp))
		if b, err := json.MarshalIndent(snap, "", "  "); err == nil {
			add("status.json", b)
		}
	}
	addText("version.txt", fmt.Sprintf("raidmon %s\nbuild %s\nhost %s\ntime %s\n",
		Version, BuildStamp, hostName(), time.Now().Format("2006-01-02 15:04:05")))

	// 控制器原始输出
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	for name, args := range map[string][]string{
		"storcli-show.txt":        {"/c0", "show"},
		"storcli-show-all.txt":    {"/c0", "show", "all"},
		"storcli-events.txt":      {"/c0", "show", "events", "type=sinceshutdown"},
		"storcli-fallback.txt":    {"/c0", "fall", "show"},
		"storcli-patrolread.txt":  {"/c0", "show", "patrolread"},
		"storcli-rebuildrate.txt": {"/c0", "show", "rebuildrate"},
	} {
		if out, err := a.cli.run(ctx, args...); err == nil {
			add(name, out)
		}
	}

	// 审计与运行日志（尾部）
	addTail := func(path, name string, n int) {
		b, err := os.ReadFile(path)
		if err != nil {
			return
		}
		lines := strings.Split(string(b), "\n")
		if len(lines) > n {
			lines = lines[len(lines)-n:]
		}
		addText(name, strings.Join(lines, "\n"))
	}
	addTail(a.auditPath(), "audit-tail.jsonl", 300)
	addTail(filepath.Join(filepath.Dir(a.dataDir), "info.log"), "info-tail.log", 300)
	addTail(filepath.Join(os.TempDir(), "raidmon-crash.log"), "crash-tail.log", 100)
	a.audit(r, "diagnostics", "", true, "导出诊断包")
}
