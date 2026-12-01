// maintenance.go —— 维护模式：点灯定位、未配置盘安全移除、阵列成员下线、文件系统卸载。
//
// 这里是整个程序里唯一会"写"的地方，所以规则写得很死：
//  1. 必须先在设置里打开维护模式（默认关）；
//  2. 每个动作都要带 confirm 短语，短语由前端让用户手打，服务端再校验一遍；
//  3. 前置检查不通过就直接拒绝（阵列不冗余/正在重建/目标不是成员盘…）；
//  4. 每个动作都写审计日志 data/audit.jsonl；
//  5. storcli 写命令只允许 start/stop locate、set offline、set missing 四个。
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ---------------------------------------------------------------- 审计

type auditEntry struct {
	At     string `json:"at"`
	Action string `json:"action"`
	Target string `json:"target"`
	IP     string `json:"ip"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

func (a *App) auditPath() string { return filepath.Join(a.dataDir, "audit.jsonl") }

func (a *App) audit(r *http.Request, action, target string, ok bool, detail string) {
	e := auditEntry{
		At:     time.Now().Format("2006-01-02 15:04:05"),
		Action: action, Target: target, IP: clientIP(r), OK: ok, Detail: detail,
	}
	b, _ := json.Marshal(e)
	f, err := os.OpenFile(a.auditPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	f.Write(append(b, '\n'))
}

func clientIP(r *http.Request) string {
	if r == nil { // 定时任务等没有请求来源
		return "local"
	}
	if v := firstHeaderValue(r.Header.Get("X-Forwarded-For")); v != "" {
		return v
	}
	if v := firstHeaderValue(r.Header.Get("X-Real-IP")); v != "" {
		return v
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// handleAudit 返回最近的操作记录（只读）。
func (a *App) handleAudit(w http.ResponseWriter, r *http.Request) {
	limit := atoiDefault(r.URL.Query().Get("limit"), 100)
	if limit > 500 {
		limit = 500
	}
	b, err := os.ReadFile(a.auditPath())
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "entries": []any{}})
		return
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	out := make([]auditEntry, 0, limit)
	for i := len(lines) - 1; i >= 0 && len(out) < limit; i-- {
		var e auditEntry
		if json.Unmarshal([]byte(lines[i]), &e) == nil && e.At != "" {
			out = append(out, e)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "entries": out, "path": a.auditPath()})
}

// ---------------------------------------------------------------- 维护开关

func (a *App) maintenanceOn() bool { return a.config().Maintenance.Enabled }

func (a *App) requireMaintenance(w http.ResponseWriter) bool {
	if !a.maintenanceOn() {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"ok": false, "error": "维护模式未开启：请在「设置 → 维护模式」里打开后再操作",
		})
		return false
	}
	return true
}

// ---------------------------------------------------------------- 定位点灯

// handleLocate：PD 定位灯开/关（start/stop locate）。只影响 LED，不动阵列。
func (a *App) handleLocate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !a.requireMaintenance(w) {
		return
	}
	var req struct {
		EID  int  `json:"eid"`
		Slot int  `json:"slot"`
		On   bool `json:"on"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请求格式错误"})
		return
	}
	snap, err := a.current()
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	pd := findPD(snap.PDs, req.EID, req.Slot)
	if pd == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "找不到该磁盘"})
		return
	}
	verb := "stop"
	if req.On {
		verb = "start"
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	out, err := a.cli.RunWrite(ctx, fmt.Sprintf("/c%d", a.cli.Ctl), fmt.Sprintf("/e%d/s%d", req.EID, req.Slot), verb, "locate")
	target := fmt.Sprintf("%d:%d", req.EID, req.Slot)
	if err != nil {
		a.audit(r, "locate", target, false, err.Error())
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error(), "raw": out})
		return
	}
	detail := verb + " locate"
	a.audit(r, "locate", target, true, detail)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "定位灯已" + map[bool]string{true: "点亮（30 秒后自动熄灭）", false: "熄灭"}[req.On], "raw": out})
}

// ---------------------------------------------------------------- 未配置盘安全移除

// handleSafeRemove：未配置盘（UGood/UBad/JBOD）的"安全移除"= 点灯 + 提示可直接拔。
// 不在阵列里的盘不需要控制器操作，标记 missing 只作为可选项。
func (a *App) handleSafeRemove(w http.ResponseWriter, r *http.Request) {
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
		Confirm string `json:"confirm"`
		Mark    bool   `json:"markMissing"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请求格式错误"})
		return
	}
	target := fmt.Sprintf("%d:%d", req.EID, req.Slot)
	want := "确定移除" + target
	if req.Confirm != want {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "确认短语不正确，请手输：" + want})
		return
	}
	snap, err := a.current()
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	pd := findPD(snap.PDs, req.EID, req.Slot)
	if pd == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "找不到该磁盘"})
		return
	}
	// 只允许"没进阵列"的盘
	if pd.State == "Onln" || pd.State == "Rbld" || pd.State == "Cpybck" {
		a.audit(r, "safe-remove", target, false, "目标是阵列成员盘，拒绝")
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok": false, "error": "这块盘在阵列里（" + pd.StateCN + "），不能用「安全移除」。要踢成员盘请用「下线」。",
		})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	msgs := []string{}

	// 1) 点灯，方便确认是哪一块
	if out, err := a.cli.RunWrite(ctx, fmt.Sprintf("/c%d", a.cli.Ctl), fmt.Sprintf("/e%d/s%d", req.EID, req.Slot), "start", "locate"); err != nil {
		a.audit(r, "safe-remove", target, false, "点灯失败: "+err.Error())
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "点灯失败：" + err.Error(), "raw": out})
		return
	}
	msgs = append(msgs, "已点亮定位灯（30 秒）")

	// 2) 可选：标记为"已移除"，让控制器不再把它当在位盘
	if req.Mark {
		if out, err := a.cli.RunWrite(ctx, fmt.Sprintf("/c%d", a.cli.Ctl), fmt.Sprintf("/e%d/s%d", req.EID, req.Slot), "set", "missing"); err != nil {
			msgs = append(msgs, "标记移除失败："+err.Error()+"（可继续直接拔盘）")
			a.audit(r, "safe-remove", target, false, "set missing 失败: "+err.Error()+" "+out)
		} else {
			msgs = append(msgs, "已标记为已移除")
		}
	}
	msgs = append(msgs, "该盘不在任何阵列中，确认灯位后可直接拔出（支持热插拔）")
	a.audit(r, "safe-remove", target, true, strings.Join(msgs, "；"))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": strings.Join(msgs, "；"), "steps": msgs})
}

// ---------------------------------------------------------------- 阵列成员下线

// minDisksFor 返回各级别能容忍"再少一块"的最少盘数。
var minDisksFor = map[string]int{
	"RAID1": 2, "RAID5": 3, "RAID6": 4, "RAID10": 4, "RAID50": 6, "RAID60": 8,
}

func isRedundant(raidType string) bool {
	_, ok := minDisksFor[strings.ToUpper(raidType)]
	return ok
}

// handleOffline：把阵列成员盘下线（set offline）。高危操作，前置检查很严格。
func (a *App) handleOffline(w http.ResponseWriter, r *http.Request) {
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
		Confirm string `json:"confirm"`
		DryRun  bool   `json:"dryRun"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请求格式错误"})
		return
	}
	target := fmt.Sprintf("%d:%d", req.EID, req.Slot)
	want := "确定下线" + target
	if req.Confirm != want {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "确认短语不正确，请手输：" + want})
		return
	}

	snap, err := a.current()
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	pd := findPD(snap.PDs, req.EID, req.Slot)
	if pd == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "找不到该磁盘"})
		return
	}

	// 前置检查 1：必须是阵列成员且在线
	if pd.State != "Onln" {
		msg := "只允许下线「在线（Onln）」的成员盘；当前状态：" + pd.StateCN
		a.audit(r, "offline", target, false, msg)
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": msg})
		return
	}
	if pd.DG < 0 {
		msg := "这块盘不在任何阵列里，直接「安全移除」即可，不用下线"
		a.audit(r, "offline", target, false, msg)
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": msg})
		return
	}

	// 前置检查 2：所在 VD 必须冗余且当前健康
	var vd *VD
	for i := range snap.VDs {
		if snap.VDs[i].DG == pd.DG {
			vd = &snap.VDs[i]
			break
		}
	}
	if vd == nil {
		msg := "找不到这块盘所属的虚拟磁盘"
		a.audit(r, "offline", target, false, msg)
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": msg})
		return
	}
	if !isRedundant(vd.Type) {
		msg := fmt.Sprintf("%s 没有冗余（%s），下线任何一块都会直接丢数据，已拒绝", vd.Type, vd.Type)
		a.audit(r, "offline", target, false, msg)
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": msg})
		return
	}
	if vd.Level != "ok" {
		msg := fmt.Sprintf("阵列当前状态是 %s，已经不在健康状态，拒绝再下线", vd.StateCN)
		a.audit(r, "offline", target, false, msg)
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": msg})
		return
	}

	// 前置检查 3：同阵列里不能已经有盘在重建/掉线/缺失
	members := 0
	for _, p := range snap.PDs {
		if p.DG != pd.DG {
			continue
		}
		switch p.State {
		case "Onln":
			members++
		case "Rbld", "Cpybck", "Offln", "Msng", "Dgrd":
			msg := fmt.Sprintf("阵列里 %d:%d 当前是「%s」，正在重建或已降级，禁止再下线", p.EID, p.Slot, p.StateCN)
			a.audit(r, "offline", target, false, msg)
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": msg})
			return
		}
	}

	// 前置检查 4：下线后仍要满足该级别的最少盘数
	remain := members - 1
	if remain < minDisksFor[strings.ToUpper(vd.Type)] {
		msg := fmt.Sprintf("下线后只剩 %d 块盘，低于 %s 的最少 %d 块，已拒绝", remain, vd.Type, minDisksFor[strings.ToUpper(vd.Type)])
		a.audit(r, "offline", target, false, msg)
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": msg})
		return
	}

	// 预检模式：全部检查通过但不执行，用于界面先"演练"一遍
	if req.DryRun {
		a.audit(r, "offline-dryrun", target, true, fmt.Sprintf("%s 预检通过（未执行）", vd.ID))
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "dryRun": true,
			"message": fmt.Sprintf("预检通过：%s 是 %s 成员，下线后剩 %d 块盘（%s 最少 %d 块），未执行任何操作",
				target, vd.Type, remain, vd.Type, minDisksFor[strings.ToUpper(vd.Type)]),
			"checks": map[string]any{"vd": vd.ID, "type": vd.Type, "state": vd.StateCN, "members": members, "remain": remain},
		})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	out, werr := a.cli.RunWrite(ctx, fmt.Sprintf("/c%d", a.cli.Ctl), fmt.Sprintf("/e%d/s%d", req.EID, req.Slot), "set", "offline")
	detail := fmt.Sprintf("%s 下线：%s", vd.ID, target)
	if werr != nil {
		a.audit(r, "offline", target, false, werr.Error())
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "下线失败：" + werr.Error(), "raw": out})
		return
	}
	a.audit(r, "offline", target, true, detail)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"message":  fmt.Sprintf("已把 %s 下线，阵列降级为「少一块盘」状态；请尽快更换/回插，重建期间不要再动其他盘", target),
		"raw":      out,
		"degraded": map[string]any{"vd": vd.ID, "type": vd.Type, "membersBefore": members, "membersAfter": remain},
	})
}

// ---------------------------------------------------------------- 文件系统卸载

type mountInfo struct {
	Device    string `json:"device"`
	Mount     string `json:"mount"`
	FSType    string `json:"fstype"`
	Protected string `json:"protectedReason,omitempty"`
}

// protectedMounts 这些挂载点/设备一律不许在这里卸载。
var protectedMountPoints = []string{
	"/", "/boot", "/boot/efi", "/usr", "/var", "/opt", "/etc", "/home", "/root",
	"/vol1", "/vol2", "/tmp", "/dev", "/proc", "/sys", "/run",
}

func isProtectedMount(m mountInfo) string {
	for _, p := range protectedMountPoints {
		if m.Mount == p {
			return "系统/业务卷，禁止卸载"
		}
	}
	for _, p := range []string{"/vol1/", "/vol2/"} {
		if strings.HasPrefix(m.Mount, p) {
			return "fnOS 存储卷内路径，禁止卸载"
		}
	}
	dev := m.Device
	if strings.HasPrefix(dev, "/dev/mapper/trim_") || strings.HasPrefix(dev, "/dev/md") {
		return "系统阵列卷，禁止卸载"
	}
	switch m.FSType {
	case "proc", "sysfs", "devtmpfs", "tmpfs", "cgroup", "cgroup2", "overlay", "securityfs", "debugfs", "tracefs", "pstore", "bpf", "configfs", "fusectl", "mqueue", "hugetlbfs", "binfmt_misc", "autofs", "rpc_pipefs", "nsfs":
		return "虚拟文件系统，不是硬盘"
	}
	if !strings.HasPrefix(dev, "/dev/") {
		return "不是块设备挂载（" + dev + "）"
	}
	return ""
}

// hostMountsPath 优先读宿主机的挂载表（compose 里把 /proc/mounts 只读挂进来）。
func hostMountsPath() (string, bool) {
	if _, err := os.Stat("/host/proc/mounts"); err == nil {
		return "/host/proc/mounts", true
	}
	return "/proc/mounts", false
}

// inContainer 判断是否跑在容器里（决定能否真的执行 umount）。
func inContainer() bool {
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return true
	}
	if p, _ := os.ReadFile("/proc/1/cgroup"); strings.Contains(string(p), "docker") || strings.Contains(string(p), "containerd") {
		return true
	}
	return false
}

// readMounts 解析挂载表（容器里读宿主的那份），标出不能卸载的项。
func readMounts() ([]mountInfo, error) {
	path, _ := hostMountsPath()
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []mountInfo
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		m := mountInfo{Device: f[0], Mount: f[1], FSType: f[2]}
		m.Protected = isProtectedMount(m)
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Mount < out[j].Mount })
	return out, nil
}

func (a *App) handleMounts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ms, err := readMounts()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	// 只返回真实块设备的挂载，界面干净些
	var out []mountInfo
	for _, m := range ms {
		if strings.HasPrefix(m.Device, "/dev/") {
			out = append(out, m)
		}
	}
	src, _ := hostMountsPath()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "mounts": out,
		"source": src, "inContainer": inContainer(),
	})
}

// handleUmount：卸载一个非系统挂载点。
func (a *App) handleUmount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !a.requireMaintenance(w) {
		return
	}
	var req struct {
		Mount   string `json:"mount"`
		Confirm string `json:"confirm"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请求格式错误"})
		return
	}
	if req.Mount == "" || !strings.HasPrefix(req.Mount, "/") {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "挂载点不合法"})
		return
	}
	want := "确定卸载" + req.Mount
	if req.Confirm != want {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "确认短语不正确，请手输：" + want})
		return
	}
	ms, err := readMounts()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	var target *mountInfo
	for i := range ms {
		if ms[i].Mount == req.Mount {
			target = &ms[i]
			break
		}
	}
	if target == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "没有这个挂载点（可能已经卸载）"})
		return
	}
	if target.Protected != "" {
		a.audit(r, "umount", req.Mount, false, target.Protected)
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "已拒绝：" + target.Protected})
		return
	}

	// 容器里没有宿主的 mount namespace：不能直接 umount，给出宿主命令让用户执行
	if inContainer() {
		cmdline := "umount " + req.Mount
		a.audit(r, "umount", req.Mount, false, "容器内不执行，已给出宿主命令")
		writeJSON(w, http.StatusConflict, map[string]any{
			"ok":      false,
			"error":   "本程序跑在容器里，无法卸载宿主机的文件系统。请在宿主机执行下面的命令：",
			"command": cmdline,
			"hint":    "宿主机终端（SSH 或 fnOS 终端）里执行；卸载前确认没有服务在用这个卷",
		})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "umount", req.Mount)
	out, cerr := cmd.CombinedOutput()
	txt := strings.TrimSpace(string(out))
	if cerr != nil {
		if txt == "" {
			txt = cerr.Error()
		}
		a.audit(r, "umount", req.Mount, false, txt)
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "卸载失败：" + txt})
		return
	}
	a.audit(r, "umount", req.Mount, true, target.Device)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "已卸载 " + req.Mount + "（设备 " + target.Device + "）"})
}

// ---------------------------------------------------------------- 小工具

func findPD(pds []PD, eid, slot int) *PD {
	for i := range pds {
		if pds[i].EID == eid && pds[i].Slot == slot {
			return &pds[i]
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// 组建阵列（add vd）
// ---------------------------------------------------------------------------

// slotRef 一块盘的定位（enclosure + slot）。
type slotRef struct {
	EID  int `json:"eid"`
	Slot int `json:"slot"`
}

func (s slotRef) String() string { return fmt.Sprintf("%d:%d", s.EID, s.Slot) }

// createVDReq 建阵列请求。
type createVDReq struct {
	Level        string    `json:"level"`        // 0/1/5/6/10
	Drives       []slotRef `json:"drives"`       // 选中的未配置盘
	StripKB      int       `json:"stripKb"`      // 64/128/256/512/1024，0=默认 256
	WritePolicy  string    `json:"writePolicy"`  // wb（默认）|wt
	ReadPolicy   string    `json:"readPolicy"`   // ra（默认）|nora
	Name         string    `json:"name"`         // 可选，≤15 字符
	ClearForeign bool      `json:"clearForeign"` // 勾选：先清除外部配置，再用这些盘建新阵列（默认关）
	Confirm      string    `json:"confirm"`
	DryRun       bool      `json:"dryRun"`
}

// vdMinDisks 各 RAID 级别最少盘数。
var vdMinDisks = map[int]int{0: 2, 1: 2, 5: 3, 6: 4, 10: 4}

// normLevel 把 "5" / "r5" / "raid5" 统一成 5。
func normLevel(s string) (int, bool) {
	t := strings.ToLower(strings.TrimSpace(s))
	t = strings.TrimPrefix(t, "raid")
	t = strings.TrimPrefix(t, "r")
	n, err := strconv.Atoi(t)
	if err != nil {
		return 0, false
	}
	if _, ok := vdMinDisks[n]; !ok {
		return 0, false
	}
	return n, true
}

// sizeToBytes 解析 storcli 的 "3.637 TB" / "558.911 GB" / "512 B"。
func sizeToBytes(s string) int64 {
	f := strings.Fields(strings.ToUpper(strings.TrimSpace(s)))
	if len(f) == 0 {
		return 0
	}
	v, err := strconv.ParseFloat(f[0], 64)
	if err != nil || v <= 0 {
		return 0
	}
	unit := ""
	if len(f) > 1 {
		unit = f[1]
	}
	mult := float64(1)
	switch {
	case strings.HasPrefix(unit, "TB"):
		mult = 1 << 40
	case strings.HasPrefix(unit, "GB"):
		mult = 1 << 30
	case strings.HasPrefix(unit, "MB"):
		mult = 1 << 20
	case strings.HasPrefix(unit, "KB"):
		mult = 1 << 10
	}
	return int64(v * mult)
}

// vdCapacity 按级别算可用容量（字节）。
func vdCapacity(level int, minBytes int64, n int) int64 {
	switch level {
	case 0:
		return minBytes * int64(n)
	case 1:
		return minBytes * int64(n/2)
	case 5:
		if n < 2 {
			return 0
		}
		return minBytes * int64(n-1)
	case 6:
		if n < 3 {
			return 0
		}
		return minBytes * int64(n-2)
	case 10:
		return minBytes * int64(n/2)
	}
	return 0
}

// readySnap 取快照；如果刚启动还没采集到有效数据（控制器/盘都空），同步补一次。
func (a *App) readySnap(ctx context.Context) (*Snapshot, error) {
	snap, err := a.current()
	if err == nil && snap != nil && (snap.Controller.Model != "" || len(snap.PDs) > 0 || len(snap.VDs) > 0) {
		return snap, nil
	}
	a.refresh(ctx)
	return a.current()
}

// refreshUntil 反复采集直到条件满足（建阵列/导入/清除后，控制器要一两秒才反映）。
func (a *App) refreshUntil(ctx context.Context, timeout time.Duration, cond func(*Snapshot) bool) {
	deadline := time.Now().Add(timeout)
	for {
		a.refresh(ctx)
		snap, err := a.current()
		if err == nil && cond(snap) {
			return
		}
		if time.Now().After(deadline) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(1500 * time.Millisecond):
		}
	}
}

// handleCandidates 返回可用于建阵列的盘（未配置可用 UGood）与当前阵列数。
func (a *App) handleCandidates(w http.ResponseWriter, r *http.Request) {
	snap, err := a.current()
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	type cand struct {
		EID       int    `json:"eid"`
		Slot      int    `json:"slot"`
		Size      string `json:"size"`
		SizeBytes int64  `json:"sizeBytes"`
		Model     string `json:"model"`
		SN        string `json:"sn"`
		Interface string `json:"interface"`
		Media     string `json:"media"`
		State     string `json:"state"`
		StateCN   string `json:"stateCn"`
		Temp      int    `json:"temp"`
	}
	var out []cand
	var blocked []map[string]any
	for _, p := range snap.PDs {
		if p.Foreign {
			blocked = append(blocked, map[string]any{
				"eid": p.EID, "slot": p.Slot, "size": p.Size, "model": p.Model,
				"reason": "外部配置（Foreign）：盘上留着别的阵列的元数据，需先处理外部配置才能用",
			})
			continue
		}
		if p.State != "UGood" || p.DG >= 0 {
			continue
		}
		out = append(out, cand{
			EID: p.EID, Slot: p.Slot, Size: p.Size, SizeBytes: sizeToBytes(p.Size),
			Model: p.Model, SN: p.SN, Interface: p.Interface, Media: p.Media,
			State: p.State, StateCN: p.StateCN, Temp: p.Temp,
		})
	}
	levels := []int{0, 1, 5, 6, 10}
	avail := map[string]bool{}
	for _, lv := range levels {
		avail[strconv.Itoa(lv)] = len(out) >= vdMinDisks[lv]
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "maintenance": a.maintenanceOn(),
		"disks": out, "blocked": blocked, "vdCount": len(snap.VDs), "levels": avail,
	})
}

// handleCreateVD 组建阵列：前置检查 → 手输短语 → 执行 → 审计。
func (a *App) handleCreateVD(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !a.requireMaintenance(w) {
		return
	}
	var req createVDReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请求格式错误"})
		return
	}
	level, ok := normLevel(req.Level)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "不支持的 RAID 级别（0/1/5/6/10）"})
		return
	}
	if len(req.Drives) < vdMinDisks[level] {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok":    false,
			"error": fmt.Sprintf("RAID%d 至少需要 %d 块盘，当前选了 %d 块", level, vdMinDisks[level], len(req.Drives)),
		})
		return
	}
	if level == 10 && len(req.Drives)%2 != 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "RAID10 需要偶数块盘"})
		return
	}
	if req.Name != "" && !regexp.MustCompile(`^[A-Za-z0-9_-]{1,15}$`).MatchString(req.Name) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "阵列名只能是 1–15 位字母/数字/下划线/减号"})
		return
	}
	strip := req.StripKB
	if strip == 0 {
		strip = 256
	}
	switch strip {
	case 64, 128, 256, 512, 1024:
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "条带大小只能是 64/128/256/512/1024 KB"})
		return
	}
	wp := strings.ToLower(req.WritePolicy)
	if wp == "" {
		wp = "wb"
	}
	if wp != "wb" && wp != "wt" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "写策略只能是 wb（写回）或 wt（写穿）"})
		return
	}
	rp := strings.ToLower(req.ReadPolicy)
	if rp == "" {
		rp = "nora"
	}
	if rp != "ra" && rp != "nora" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "读策略只能是 ra（预读）或 nora（不预读）"})
		return
	}

	snap, err := a.current()
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	// 逐块校验：必须存在、未配置可用、且不在任何阵列里
	seen := map[string]bool{}
	hasForeign := false
	var picked []PD
	minBytes := int64(0)
	maxBytes := int64(0)
	for _, d := range req.Drives {
		key := d.String()
		if seen[key] {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "盘重复：" + key})
			return
		}
		seen[key] = true
		var pd *PD
		for i := range snap.PDs {
			if snap.PDs[i].EID == d.EID && snap.PDs[i].Slot == d.Slot {
				pd = &snap.PDs[i]
				break
			}
		}
		if pd == nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "找不到这块盘：" + key})
			return
		}
		if pd.Foreign || strings.Contains(pd.State, "Frgn") || pd.State == "Frgn" {
			if !req.ClearForeign {
				writeJSON(w, http.StatusBadRequest, map[string]any{
					"ok":    false,
					"error": fmt.Sprintf("%s 上有外部配置（Foreign）。要么先「导入旧阵列」复用，要么勾选「清除外部配置后组建新阵列」再试", key),
				})
				return
			}
			hasForeign = true
		}
		if pd.State != "UGood" || (pd.DG >= 0 && !pd.Foreign) {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"ok":    false,
				"error": fmt.Sprintf("%s 当前状态是「%s」，只能用未配置可用的盘", key, pd.StateCN),
			})
			return
		}
		b := sizeToBytes(pd.Size)
		if b == 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "读不到 " + key + " 的容量"})
			return
		}
		if minBytes == 0 || b < minBytes {
			minBytes = b
		}
		if b > maxBytes {
			maxBytes = b
		}
		picked = append(picked, *pd)
	}
	// 容量差异 > 1% 时告警（仍允许，但按最小盘算容量）
	warnings := []string{}
	if minBytes > 0 && maxBytes > minBytes*101/100 {
		warnings = append(warnings, fmt.Sprintf("选中的盘容量不一致（%s ~ %s），阵列容量按最小盘计算，大盘的余量会浪费",
			byteSizeCN(minBytes), byteSizeCN(maxBytes)))
	}
	for _, p := range picked {
		if p.Interface == "SAS" {
			continue
		}
	}
	capacity := vdCapacity(level, minBytes, len(picked))
	names := make([]string, 0, len(req.Drives))
	for _, d := range req.Drives {
		names = append(names, d.String())
	}
	phrase := fmt.Sprintf("确定创建RAID%d %s", level, strings.Join(names, ","))
	if req.ClearForeign {
		phrase = fmt.Sprintf("确定清除旧配置并创建RAID%d %s", level, strings.Join(names, ","))
	}

	args := []string{"/c" + strconv.Itoa(0), "add", "vd", "r" + strconv.Itoa(level)}
	args = append(args, "drives="+strings.Join(names, ","))
	args = append(args, "strip="+strconv.Itoa(strip), wp, rp)
	if req.Name != "" {
		args = append(args, "name="+req.Name)
	}

	if hasForeign {
		warnings = append(warnings, "已勾选清除外部配置：会先执行 storcli /c0 /fall delete，作用于控制器上**所有**外部配置（含未选中的盘），旧阵列将无法找回")
	}
	plan := map[string]any{
		"clearForeign": hasForeign,
		"level":        level, "drives": names, "stripKb": strip,
		"writePolicy": wp, "readPolicy": rp, "name": req.Name,
		"capacity": capacity, "capacityCn": byteSizeCN(capacity),
		"command":  "storcli " + strings.Join(args, " "),
		"warnings": warnings, "confirm": phrase,
	}

	if req.Confirm != phrase {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok": false, "error": "确认短语不正确，请手输：" + phrase, "plan": plan,
		})
		return
	}
	if req.DryRun {
		a.audit(r, "create-vd-dryrun", fmt.Sprintf("raid%d %s", level, strings.Join(names, ",")), true, "预检通过（未执行）")
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "dryRun": true, "plan": plan,
			"message": fmt.Sprintf("预检通过：RAID%d，%d 块盘，可用容量约 %s（未执行任何操作）", level, len(picked), byteSizeCN(capacity)),
		})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 180*time.Second)
	defer cancel()

	if hasForeign {
		outDel, errDel := a.cli.RunWrite(ctx, "/c0", "/fall", "delete")
		if errDel != nil || !strings.Contains(string(outDel), "Status = Success") {
			a.audit(r, "clear-foreign", "all", false, "建阵列前清除外部配置失败")
			writeJSON(w, http.StatusBadGateway, map[string]any{
				"ok": false, "error": "清除外部配置失败，未建阵列", "output": string(outDel),
			})
			return
		}
		a.audit(r, "clear-foreign", "all", true, "建阵列前清除外部配置")
		time.Sleep(2 * time.Second)
	}

	out, err := a.cli.RunWrite(ctx, args...)
	if err != nil {
		a.audit(r, "create-vd", fmt.Sprintf("raid%d %s", level, strings.Join(names, ",")), false, err.Error())
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "建阵列失败：" + err.Error(), "output": string(out)})
		return
	}
	if !strings.Contains(string(out), "Status = Success") {
		a.audit(r, "create-vd", fmt.Sprintf("raid%d %s", level, strings.Join(names, ",")), false, "storcli 返回非 Success")
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "storcli 返回失败", "output": string(out)})
		return
	}
	a.audit(r, "create-vd", fmt.Sprintf("raid%d %s", level, strings.Join(names, ",")), true,
		fmt.Sprintf("strip=%d %s %s", strip, wp, rp))
	vdBefore := len(snap.VDs)
	a.refreshUntil(r.Context(), 12*time.Second, func(s *Snapshot) bool { return len(s.VDs) > vdBefore })
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "plan": plan,
		"message": fmt.Sprintf("已创建 RAID%d（%d 块盘，约 %s）；阵列正在后台初始化，容量要等初始化完成后才完全可用",
			level, len(picked), byteSizeCN(capacity)),
		"output": string(out),
	})
}

// byteSizeCN 把字节数格式化成 "10.9 TB"。
func byteSizeCN(b int64) string {
	if b <= 0 {
		return "-"
	}
	units := []string{"B", "KB", "MB", "GB", "TB", "PB"}
	f := float64(b)
	i := 0
	for f >= 1024 && i < len(units)-1 {
		f /= 1024
		i++
	}
	return fmt.Sprintf("%.2f %s", f, units[i])
}

// ---------------------------------------------------------------------------
// 外部配置（Foreign Configuration）：能导入就复用旧阵列，组合不符才提示清除
// ---------------------------------------------------------------------------

// handleForeign 列出外部配置的盘与可导入的阵列组数。
func (a *App) handleForeign(w http.ResponseWriter, r *http.Request) {
	snap, err := a.current()
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	type fdisk struct {
		EID   int    `json:"eid"`
		Slot  int    `json:"slot"`
		Model string `json:"model"`
		Size  string `json:"size"`
		State string `json:"state"`
	}
	var disks []fdisk
	for _, p := range snap.PDs {
		if p.Foreign {
			disks = append(disks, fdisk{p.EID, p.Slot, p.Model, p.Size, p.State})
		}
	}
	// 可导入的阵列组数（0 表示盘上的外部配置不完整，缺盘）
	groups, locked := 0, 0
	if len(disks) > 0 {
		if rd, err2 := a.cli.runJSON(r.Context(), "/c0", "/fall", "show", "J"); err2 == nil {
			if v, ok := rd["Total foreign Drive Groups"]; ok {
				groups = num(v)
			}
			if v, ok := rd["Total Locked Foreign PDs"]; ok {
				locked = num(v)
			}
		}
	}
	// 型号是否混装：混装往往说明这些盘不属于同一个阵列
	models := map[string]bool{}
	for _, p := range snap.PDs {
		if p.Foreign && p.Model != "" {
			models[strings.TrimSpace(p.Model)] = true
		}
	}
	mixed := len(models) > 1
	var modelList []string
	for m := range models {
		modelList = append(modelList, m)
	}
	sort.Strings(modelList)

	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "maintenance": a.maintenanceOn(),
		"disks": disks, "groups": groups, "locked": locked,
		"mixedModels": mixed, "models": modelList,
		"importable": groups > 0,
		"hint": func() string {
			if len(disks) == 0 {
				return "没有检测到外部配置"
			}
			if groups > 0 {
				return "检测到可导入的外部阵列，建议直接导入（复用旧阵列），不要清除"
			}
			if mixed {
				return "卡报告 0 个可导入阵列，且这些外部配置盘型号不一致（" + strings.Join(modelList, " / ") +
					"）——很可能不属于同一个阵列：请把原阵列的成员盘凑齐（同型号那几块），不属于该阵列的盘单独处理"
			}
			return "卡当前报告 0 个可导入的阵列：通常表示原阵列的成员盘没插全（Incomplete foreign configuration）。把该阵列全部成员盘插上后再点「导入旧阵列」；导入本身不破坏数据"
		}(),
	})
}

// handleImportForeign 导入外部配置（复用盘上的旧阵列）。
func (a *App) handleImportForeign(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !a.requireMaintenance(w) {
		return
	}
	var req struct {
		Confirm     string `json:"confirm"`
		SecurityKey string `json:"securityKey"`
		DryRun      bool   `json:"dryRun"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请求格式错误"})
		return
	}
	phrase := "确定导入旧阵列"
	if req.Confirm != phrase {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "确认短语不正确，请手输：" + phrase})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 120*time.Second)
	defer cancel()
	if req.DryRun {
		out, err := a.cli.RunWrite(ctx, "/c0", "/fall", "import", "preview")
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error(), "output": string(out)})
			return
		}
		a.audit(r, "import-foreign-dryrun", "all", true, "预览（未执行）")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "dryRun": true, "output": string(out), "message": "导入预览完成（未执行）"})
		return
	}
	// 没有外部配置就直接说清楚，不去打扰控制器
	foreignCount := 0
	if snap, err := a.readySnap(r.Context()); err == nil {
		for _, pd := range snap.PDs {
			if pd.Foreign {
				foreignCount++
			}
		}
	}
	if foreignCount == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "当前没有外部配置，不需要导入"})
		return
	}
	args := []string{"/c0", "/fall", "import"}
	if k := strings.TrimSpace(req.SecurityKey); k != "" {
		args = append(args, "securityKey="+k)
	}
	out, err := a.cli.RunWrite(ctx, args...)
	if err != nil || !strings.Contains(string(out), "Status = Success") {
		reason := "导入外部配置失败"
		txt := string(out)
		switch {
		case strings.Contains(txt, "Incomplete foreign configuration"):
			reason = "外部配置不完整：原阵列的成员盘还没插全，卡无法拼出完整阵列。把该阵列的全部成员盘都插到这张卡上再导入"
		case strings.Contains(txt, "does not support"):
			reason = "这张卡不支持导入该外部配置（元数据来自其他型号/厂商的控制器）"
		case strings.Contains(txt, "foreign configuration") && strings.Contains(txt, "not"):
			reason = "没有可导入的外部配置"
		}
		a.audit(r, "import-foreign", "all", false, "导入失败："+reason)
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": reason, "output": txt})
		return
	}
	a.refreshUntil(r.Context(), 12*time.Second, func(s *Snapshot) bool {
		for _, pd := range s.PDs {
			if pd.Foreign {
				return false
			}
		}
		return true
	})
	snap, _ := a.current()
	left := 0
	if snap != nil {
		for _, pd := range snap.PDs {
			if pd.Foreign {
				left++
			}
		}
	}
	if left > 0 {
		a.audit(r, "import-foreign", "all", false, fmt.Sprintf("导入未生效，仍有 %d 块外部配置盘", left))
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": false, "imported": false,
			"error":  fmt.Sprintf("卡没有导入任何阵列：仍有 %d 块盘处于外部配置状态（成员盘不齐，或元数据不是这张卡的格式）", left),
			"output": string(out),
		})
		return
	}
	a.audit(r, "import-foreign", "all", true, "已导入外部阵列")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "imported": true, "message": "已导入外部配置，旧阵列已恢复（复用，未重建）", "output": string(out)})
}

// handleClearForeign 清除外部配置（只在"组合不一样、确定不要旧阵列"时使用）。
func (a *App) handleClearForeign(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !a.requireMaintenance(w) {
		return
	}
	var req struct {
		Confirm string `json:"confirm"`
		DryRun  bool   `json:"dryRun"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请求格式错误"})
		return
	}
	phrase := "确定清除旧配置"
	if req.Confirm != phrase {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "确认短语不正确，请手输：" + phrase})
		return
	}
	snap, err := a.current()
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	var disks []string
	for _, p := range snap.PDs {
		if p.Foreign {
			disks = append(disks, fmt.Sprintf("%d:%d", p.EID, p.Slot))
		}
	}
	if len(disks) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "当前没有外部配置"})
		return
	}
	if req.DryRun {
		a.audit(r, "clear-foreign-dryrun", strings.Join(disks, ","), true, "预检（未执行）")
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "dryRun": true, "disks": disks,
			"message": "将清除这些盘上的旧阵列元数据：" + strings.Join(disks, ",") + "（不会动现有阵列，也不会擦数据；未执行）",
		})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 120*time.Second)
	defer cancel()
	out, err := a.cli.RunWrite(ctx, "/c0", "/fall", "delete")
	if err != nil || !strings.Contains(string(out), "Status = Success") {
		a.audit(r, "clear-foreign", strings.Join(disks, ","), false, "清除失败")
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "清除外部配置失败", "output": string(out)})
		return
	}
	a.audit(r, "clear-foreign", strings.Join(disks, ","), true, "已清除外部配置")
	a.refreshUntil(r.Context(), 12*time.Second, func(s *Snapshot) bool {
		for _, pd := range s.PDs {
			if pd.Foreign {
				return false
			}
		}
		return true
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "message": "已清除外部配置：" + strings.Join(disks, ",") + "；这些盘现在可用于建新阵列",
		"output": string(out),
	})
}

// ---------------------------------------------------------------------------
// 一致性校验（Consistency Check）
// ---------------------------------------------------------------------------

// ccStatus 单个 VD 的一致性校验状态。
type ccStatus struct {
	DG       int    `json:"dg"`
	VD       int    `json:"vd"`
	Level    string `json:"level"`
	State    string `json:"state"`
	Status   string `json:"status"`   // Not in progress / In progress ...
	StatusCN string `json:"statusCn"` // 中文
	Progress string `json:"progress"` // "12" 或 "-"
	ETA      string `json:"eta"`
}

// etaCN 把 "1 Hours 20 Minutes" 这类剩余时间翻成中文。
func etaCN(s string) string {
	if s == "" || s == "-" {
		return s
	}
	r := strings.NewReplacer("Seconds", "秒", "Minutes", "分钟", "Hours", "小时", "Days", "天")
	return r.Replace(s)
}

// ccStatusCN 把 storcli 的操作状态翻成中文。
func ccStatusCN(s string) string {
	switch {
	case s == "":
		return "未知"
	case strings.Contains(s, "Not in progress"):
		return "未在运行"
	case strings.Contains(s, "In progress"):
		return "进行中"
	case strings.Contains(s, "Completed"):
		return "已完成"
	case strings.Contains(s, "Stopped"):
		return "已停止"
	case strings.Contains(s, "Failed"):
		return "失败"
	case strings.Contains(s, "Aborted"):
		return "已中止"
	}
	return s
}

// vdOpStatus 读某个 VD 的操作状态（CC/巡检/初始化等）。
func (a *App) vdOpStatus(ctx context.Context, vd int) (status, progress, eta string) {
	rd, err := a.cli.runJSON(ctx, fmt.Sprintf("/c0/v%d", vd), "show", "cc", "J")
	if err != nil {
		return "", "", ""
	}
	list, _ := rd["VD Operation Status"].([]any)
	for _, it := range list {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		return str(m["Status"]), str(m["Progress%"]), str(m["Estimated Time Left"])
	}
	return "", "", ""
}

// waitCCRunning 轮询直到该 VD 的校验进入/退出"进行中"。
func (a *App) waitCCRunning(ctx context.Context, vd int, want bool, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		st, _, _ := a.vdOpStatus(ctx, vd)
		running := strings.Contains(st, "In progress")
		if running == want {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(1500 * time.Millisecond):
		}
	}
}

// handleCCStatus 列出各 VD 的一致性校验状态。
func (a *App) handleCCStatus(w http.ResponseWriter, r *http.Request) {
	snap, err := a.current()
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	out := make([]ccStatus, 0, len(snap.VDs))
	for _, v := range snap.VDs {
		st, pr, eta := a.vdOpStatus(r.Context(), v.Num)
		out = append(out, ccStatus{
			DG: v.DG, VD: v.Num, Level: v.Type, State: v.StateCN,
			Status: st, StatusCN: ccStatusCN(st), Progress: pr, ETA: etaCN(eta),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "maintenance": a.maintenanceOn(), "vds": out,
	})
}

// handleCC 启动/停止一致性校验。
func (a *App) handleCC(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !a.requireMaintenance(w) {
		return
	}
	var req struct {
		VD      int    `json:"vd"`
		Op      string `json:"op"` // start | stop
		Force   bool   `json:"force"`
		Confirm string `json:"confirm"`
		DryRun  bool   `json:"dryRun"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请求格式错误"})
		return
	}
	snap, err := a.current()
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
	var verb, phrase string
	switch req.Op {
	case "start":
		verb = "start"
		phrase = "确定开始一致性校验 " + label
	case "stop":
		verb = "stop"
		phrase = "确定停止一致性校验 " + label
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "op 只能是 start 或 stop"})
		return
	}
	if req.Confirm != phrase {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "确认短语不正确，请手输：" + phrase})
		return
	}
	args := []string{fmt.Sprintf("/c0/v%d", req.VD), verb, "cc"}
	if req.Op == "start" {
		// 未初始化的阵列只有带 force 才会真正启动校验，带上是安全的
		args = append(args, "force")
	}
	if req.DryRun {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "dryRun": true,
			"message": "将执行：storcli " + strings.Join(args, " ") + "（未执行）",
		})
		return
	}
	out, err := a.cli.RunWrite(r.Context(), args...)
	if err != nil {
		a.audit(r, "cc-"+req.Op, label, false, "storcli 执行失败："+err.Error())
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "执行失败：" + err.Error(), "output": string(out)})
		return
	}
	// 不靠输出文本判断（不同固件返回 "Description = None"），直接看状态是否变化
	want := req.Op == "start"
	if !a.waitCCRunning(r.Context(), req.VD, want, 15*time.Second) {
		a.audit(r, "cc-"+req.Op, label, false, "状态未变化")
		msg := "校验没有启动（状态未变化）"
		if req.Op == "stop" {
			msg = "校验没有停下来（状态未变化）"
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": msg, "output": string(out)})
		return
	}
	a.audit(r, "cc-"+req.Op, label, true, "一致性校验 "+req.Op)
	a.refreshUntil(r.Context(), 8*time.Second, func(s *Snapshot) bool { return true })
	msg := "已启动一致性校验（后台运行，可在面板看进度）"
	if req.Op == "stop" {
		msg = "已停止一致性校验"
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg, "output": string(out)})
}
