package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// handleConfigExport 导出阵列卡配置。
//
//	format=bin  storcli /c0 get config 生成的原始二进制配置（可用 storcli /c0 set config file= 恢复）
//	format=txt  人可读的配置摘要（控制器/阵列/硬盘/电池/外部配置）
//
// 只读操作：不写阵列卡，写的是本机临时文件。
func (a *App) handleConfigExport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
	if format == "" {
		format = "bin"
	}
	stamp := time.Now().Format("20060102-1504")

	switch format {
	case "bin":
		dir, err := os.MkdirTemp("", "raidmon-cfg")
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		defer os.RemoveAll(dir)
		path := filepath.Join(dir, "config.bin")

		ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
		defer cancel()
		out, err := a.cli.run(ctx, "/c0", "get", "config", "file="+path)
		if err != nil || !strings.Contains(string(out), "Status = Success") {
			writeJSON(w, http.StatusBadGateway, map[string]any{
				"ok": false, "error": "导出配置失败", "output": string(out),
			})
			return
		}
		data, err := os.ReadFile(path)
		if err != nil || len(data) == 0 {
			writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "配置文件为空"})
			return
		}
		a.audit(r, "export-config", "bin", true, fmt.Sprintf("%d 字节", len(data)))
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", fmt.Sprintf("raidmon-config-%s.bin", stamp)))
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
		_, _ = w.Write(data)

	case "txt":
		snap, err := a.current()
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		text := renderConfigSummary(snap, stamp)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", fmt.Sprintf("raidmon-config-%s.txt", stamp)))
		_, _ = w.Write([]byte(text))

	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "format 只能是 bin 或 txt"})
	}
}

// renderConfigSummary 生成人可读的配置摘要。
func renderConfigSummary(snap *Snapshot, stamp string) string {
	var b strings.Builder
	line := func(k, v string) { fmt.Fprintf(&b, "%-14s %s\n", k, v) }

	b.WriteString("============================================================\n")
	b.WriteString("  RAID 监控 · 阵列卡配置摘要\n")
	b.WriteString("============================================================\n")
	fmt.Fprintf(&b, "导出时间：%s\n\n", stamp)

	line("主机", hostName())
	if snap.Controller.Index >= 0 {
		line("控制器", fmt.Sprintf("%s（固件 %s / BIOS %s）", snap.Controller.Model, snap.Controller.Firmware, snap.Controller.BIOS))
		line("驱动", strings.TrimSpace(snap.Controller.DriverName+" "+snap.Controller.DriverVersion))
		line("序列号", snap.Controller.Serial)
		line("ROC 温度", fmt.Sprintf("%d °C", snap.Controller.ROCTemp))
	}
	if snap.BBU.Model != "" && snap.BBU.Model != "-" {
		line("电池", fmt.Sprintf("%s · %s · %d°C · 下次学习 %s", snap.BBU.Model, snap.BBU.StateCN, snap.BBU.Temp, snap.BBU.NextLearn))
	}

	b.WriteString("\n---- 虚拟磁盘 ----\n")
	if len(snap.VDs) == 0 {
		b.WriteString("（无）\n")
	} else {
		for _, v := range snap.VDs {
			fmt.Fprintf(&b, "DG/VD %-6s %-6s %-4s %-8s %-12s 一致性=%-4s 缓存=%-5s 访问=%-3s %s\n",
				v.ID, v.Type, v.StateCN, v.Size, "", v.Consist, v.Cache, v.Access, v.Name)
		}
	}

	b.WriteString("\n---- 物理硬盘 ----\n")
	for _, p := range snap.PDs {
		grp := "未配置"
		if p.Foreign {
			grp = "外部配置(Foreign)"
		} else if p.DG >= 0 {
			grp = fmt.Sprintf("DG%d", p.DG)
		}
		fmt.Fprintf(&b, "%-8s %-8s %-10s %-12s %-8s %s  %d°C  %s\n",
			fmt.Sprintf("%d:%d", p.EID, p.Slot), p.State, p.Size, p.Model, grp, p.Interface, p.Temp, p.SN)
	}

	b.WriteString("\n---- 恢复方法 ----\n")
	b.WriteString("  · 本 .txt 只是摘要，不能恢复配置；恢复要用 bin 导出文件：\n")
	b.WriteString("      storcli /c0 set config file=raidmon-config-<时间>.bin\n")
	b.WriteString("  · 恢复会覆盖当前控制器配置，务必在确认磁盘插槽与导出时一致后执行。\n")
	return b.String()
}

// hostName 取主机名，失败返回 "-"。
func hostName() string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		return "-"
	}
	return h
}
