package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// 删除阵列（delete vd）——不可逆操作
// ---------------------------------------------------------------------------

// vdNAA 读某个 VD 的 SCSI NAA Id（不带 0x）。
func (a *App) vdNAA(ctx context.Context, vd int) string {
	out, err := a.cli.run(ctx, fmt.Sprintf("/c0/v%d", vd), "show", "all")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "SCSI NAA Id") {
			if i := strings.Index(t, "="); i > 0 {
				v := strings.TrimSpace(t[i+1:])
				v = strings.TrimPrefix(strings.ToLower(v), "0x")
				return v
			}
		}
	}
	return ""
}

// blockNAA 读 /sys/block/<name> 的 wwid（形如 naa.xxxx）。
func blockNAA(name string) string {
	for _, p := range []string{
		filepath.Join("/sys/block", name, "device", "wwid"),
		filepath.Join("/sys/block", name, "wwid"),
	} {
		if b, err := os.ReadFile(p); err == nil {
			s := strings.ToLower(strings.TrimSpace(string(b)))
			return strings.TrimPrefix(s, "naa.")
		}
	}
	return ""
}

// resolvePhysical 把 /proc/mounts 里的设备名解析到最底层的整盘（跟随 dm/md 的 slaves）。
func resolvePhysical(dev string) []string {
	name := filepath.Base(dev)
	// /dev/mapper/xxx -> 找到真实的 dm-N
	if strings.HasPrefix(dev, "/dev/mapper/") {
		if real, err := filepath.EvalSymlinks(dev); err == nil {
			name = filepath.Base(real)
		}
	}
	seen := map[string]bool{}
	var out []string
	var walk func(string, int)
	walk = func(cur string, depth int) {
		if cur == "" || seen[cur] || depth > 8 {
			return
		}
		seen[cur] = true
		// 有 slaves 就继续往下
		slaves, _ := filepath.Glob(filepath.Join("/sys/class/block", cur, "slaves", "*"))
		if len(slaves) > 0 {
			for _, s := range slaves {
				walk(filepath.Base(s), depth+1)
			}
			return
		}
		// 分区 -> 所属整盘
		real, err := filepath.EvalSymlinks(filepath.Join("/sys/class/block", cur))
		if err == nil {
			parent := filepath.Base(filepath.Dir(real))
			if parent != "block" && parent != "" {
				if _, statErr := os.Stat(filepath.Join("/sys/class/block", parent, "device")); statErr == nil {
					out = append(out, parent)
					return
				}
			}
		}
		out = append(out, cur)
	}
	walk(name, 0)
	return out
}

// vdMounts 找出该 VD 上正在挂载的挂载点（空表示没有）。
func vdMounts(naa string) []string {
	if naa == "" {
		return nil
	}
	b, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return nil
	}
	var used []string
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || !strings.HasPrefix(f[0], "/dev/") {
			continue
		}
		for _, disk := range resolvePhysical(f[0]) {
			if blockNAA(disk) == naa {
				used = append(used, f[1])
				break
			}
		}
	}
	return used
}

// vdDevice 返回该 VD 对应的块设备名（如 sda），找不到返回空。
func vdDevice(naa string) string {
	if naa == "" {
		return ""
	}
	ents, err := os.ReadDir("/sys/block")
	if err != nil {
		return ""
	}
	for _, e := range ents {
		n := e.Name()
		if !strings.HasPrefix(n, "sd") && !strings.HasPrefix(n, "nvme") {
			continue
		}
		if blockNAA(n) == naa {
			return n
		}
	}
	return ""
}

// handleVDs 列出阵列及其实用信息（设备、挂载、能否删除）。
func (a *App) handleVDs(w http.ResponseWriter, r *http.Request) {
	snap, err := a.current()
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	type vdInfo struct {
		DG        int      `json:"dg"`
		VD        int      `json:"vd"`
		Level     string   `json:"level"`
		Size      string   `json:"size"`
		Name      string   `json:"name"`
		State     string   `json:"state"`
		Device    string   `json:"device"`
		Mounts    []string `json:"mounts"`
		Deletable bool     `json:"deletable"`
		Reason    string   `json:"reason"`
	}
	out := make([]vdInfo, 0, len(snap.VDs))
	for _, v := range snap.VDs {
		naa := a.vdNAA(r.Context(), v.Num)
		dev := vdDevice(naa)
		mounts := vdMounts(naa)
		info := vdInfo{
			DG: v.DG, VD: v.Num, Level: v.Type, Size: v.Size, Name: v.Name,
			State: v.StateCN, Device: dev, Mounts: mounts,
		}
		switch {
		case len(mounts) > 0:
			info.Deletable = false
			info.Reason = "该阵列上有正在使用的文件系统（" + strings.Join(mounts, "、") + "），删除会直接损坏系统/数据，已禁止"
		default:
			info.Deletable = true
		}
		out = append(out, info)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "maintenance": a.maintenanceOn(), "vds": out})
}

// handleDeleteVD 删除阵列（不可逆）。
func (a *App) handleDeleteVD(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !a.requireMaintenance(w) {
		return
	}
	var req struct {
		VD      int    `json:"vd"`
		Wipe    bool   `json:"wipe"` // true=取消阵列后把成员盘初始化（清除数据）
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
	// 先记下成员盘：删掉阵列后它们会回到未配置状态，扫不到了
	var members []PD
	for _, pd := range snap.PDs {
		if !pd.Foreign && pd.DG == target.DG {
			members = append(members, pd)
		}
	}
	// 有挂载就绝对不删
	naa := a.vdNAA(r.Context(), req.VD)
	if mounts := vdMounts(naa); len(mounts) > 0 {
		a.audit(r, "delete-vd", label, false, "拒绝：阵列上有挂载 "+strings.Join(mounts, ","))
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok":    false,
			"error": "该阵列上有正在使用的文件系统（" + strings.Join(mounts, "、") + "），已禁止删除",
		})
		return
	}
	phrase := "确定取消阵列 " + label
	if req.Wipe {
		phrase = "确定取消阵列并清除数据 " + label
	}
	if req.Confirm != phrase {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok": false, "error": "确认短语不正确，请手输：" + phrase,
			"vd": map[string]any{"dg": target.DG, "vd": target.Num, "level": target.Type, "size": target.Size},
		})
		return
	}
	if req.DryRun {
		a.audit(r, "delete-vd-dryrun", label, true, "预检（未执行）")
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "dryRun": true,
			"message": deletePlanMessage(label, target, members, req.Wipe),
		})
		return
	}
	before := len(snap.VDs)
	out, err := a.cli.RunWrite(r.Context(), fmt.Sprintf("/c0/v%d", req.VD), "delete")
	if err != nil {
		a.audit(r, "delete-vd", label, false, err.Error())
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "删除失败：" + err.Error(), "output": string(out)})
		return
	}
	a.refreshUntil(r.Context(), 15*time.Second, func(s *Snapshot) bool { return len(s.VDs) < before })
	if s, _ := a.current(); s != nil && len(s.VDs) >= before {
		a.audit(r, "delete-vd", label, false, "删除后阵列数未减少")
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "控制器未删除该阵列", "output": string(out)})
		return
	}
	a.audit(r, "delete-vd", label, true, "已删除阵列")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"message": fmt.Sprintf("已删除阵列 %s；磁盘回到未配置状态，可重新组建", label),
	})
}

// deletePlanMessage 生成删除预检说明。
func deletePlanMessage(label string, vd *VD, members []PD, wipe bool) string {
	ms := fmt.Sprintf("将取消阵列 %s（%s %s，成员 %d 块）", label, vd.Type, vd.Size, len(members))
	if wipe {
		return ms + "，并对这些成员盘启动初始化（清零，耗时数小时）（未执行）"
	}
	return ms + "；盘上原始数据仍在，只是阵列结构没了（未执行）"
}
