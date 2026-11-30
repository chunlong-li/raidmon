// snapshot.go —— 快照结构、健康判定与文本报告。
package main

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

type Snapshot struct {
	Version      string      `json:"version"`
	Generated    time.Time   `json:"generated"`
	Controller   Controller  `json:"controller"`
	VDs          []VD        `json:"vds"`
	PDs          []PD        `json:"pds"`
	BBU          BBU         `json:"bbu"`
	Enclosures   []Enclosure `json:"enclosures"`
	EventsRecent []Event     `json:"eventsRecent"`
	EventInfo    EventInfo   `json:"eventInfo"`
	Health       Health      `json:"health"`
	Errors       []string    `json:"errors,omitempty"`
	SmartAt      *time.Time  `json:"smartAt,omitempty"`
}

// evaluateHealth 汇总所有告警点；级别 crit > warn > ok。
func evaluateHealth(s *Snapshot) Health {
	h := Health{Level: "ok"}
	add := func(level, code, where, text string) {
		h.Issues = append(h.Issues, Issue{Level: level, Code: code, Text: text, Where: where})
		if rank(level) > rank(h.Level) {
			h.Level = level
		}
	}

	c := s.Controller
	if c.Status != "" && !strings.EqualFold(c.Status, "Optimal") {
		add("crit", "ctl_status", "控制器", "控制器状态 "+c.Status)
	}
	if c.ROCTemp >= 90 {
		add("crit", "ctl_temp", "控制器", fmt.Sprintf("ROC 温度 %d°C，已达危险区间（建议 < 85°C）", c.ROCTemp))
	} else if c.ROCTemp >= 80 {
		add("warn", "ctl_temp", "控制器", fmt.Sprintf("ROC 温度 %d°C 偏高（正常 55–75°C），注意机箱散热", c.ROCTemp))
	}
	if c.MemUncorrectable > 0 {
		add("crit", "ctl_mem_uncc", "控制器", fmt.Sprintf("控制器缓存不可纠正错误 %d 次", c.MemUncorrectable))
	}
	if c.MemCorrectable > 0 {
		add("warn", "ctl_mem_cc", "控制器", fmt.Sprintf("控制器缓存可纠正错误 %d 次", c.MemCorrectable))
	}

	for _, v := range s.VDs {
		switch v.Level {
		case "crit":
			add("crit", "vd_state", "VD "+v.ID, fmt.Sprintf("%s 状态 %s（%s）", v.Type, v.StateCN, v.State))
		case "warn":
			add("warn", "vd_state", "VD "+v.ID, fmt.Sprintf("%s 状态 %s（%s）", v.Type, v.StateCN, v.State))
		}
	}

	for _, p := range s.PDs {
		where := fmt.Sprintf("硬盘 %d:%d", p.EID, p.Slot)
		if p.Level == "crit" {
			add("crit", "pd_state", where, fmt.Sprintf("状态 %s（%s）", p.StateCN, p.State))
		}
		if p.MediaErr > 0 {
			add("warn", "pd_media_err", where, fmt.Sprintf("介质错误计数 %d", p.MediaErr))
		}
		if p.PredictFail > 0 || p.SMARTAlert {
			add("crit", "pd_predict", where, fmt.Sprintf("SMART 预测故障（计数 %d，告警 %v）", p.PredictFail, p.SMARTAlert))
		}
		if p.Reallocated != nil && *p.Reallocated > 0 {
			add("warn", "pd_realloc", where, fmt.Sprintf("已重映射扇区 %d", *p.Reallocated))
		}
		if p.Pending != nil && *p.Pending > 0 {
			add("warn", "pd_pending", where, fmt.Sprintf("待映射扇区 %d", *p.Pending))
		}
		// SAS 盘没有 SATA 的 UDMA CRC，对应的是 PHY 链路错误与 SCSI 错误计数
		if p.PHYInvalid != nil && *p.PHYInvalid > 0 {
			add("warn", "pd_sas_phy", where, fmt.Sprintf("SAS PHY 无效 DWORD %d 次（线缆/背板/接触）", *p.PHYInvalid))
		}
		if p.PHYLossSync != nil && *p.PHYLossSync > 0 {
			add("warn", "pd_sas_phy", where, fmt.Sprintf("SAS PHY 失步 %d 次", *p.PHYLossSync))
		}
		if p.PHYReset != nil && *p.PHYReset > 0 {
			add("warn", "pd_sas_phy", where, fmt.Sprintf("SAS PHY 复位 %d 次", *p.PHYReset))
		}
		if p.SCSIUncorr != nil && *p.SCSIUncorr > 0 {
			add("warn", "pd_scsi_err", where, fmt.Sprintf("SCSI 不可纠正错误 %d 次", *p.SCSIUncorr))
		}
		if p.UDMACRC != nil && *p.UDMACRC > 0 {
			add("warn", "pd_crc", where, fmt.Sprintf("SATA 链路 CRC 错误 %d 次（多为线缆/背板接触不良）", *p.UDMACRC))
		}
		if p.Temp >= 60 {
			add("crit", "pd_temp", where, fmt.Sprintf("温度 %d°C 过高", p.Temp))
		} else if p.Temp >= 55 {
			add("warn", "pd_temp", where, fmt.Sprintf("温度 %d°C 偏高", p.Temp))
		}
	}

	if !s.BBU.Empty() {
		switch s.BBU.Level {
		case "crit":
			add("crit", "bbu_state", "电池", fmt.Sprintf("状态 %s（%s）", s.BBU.StateCN, s.BBU.State))
		case "warn":
			add("warn", "bbu_state", "电池", fmt.Sprintf("状态 %s（%s）", s.BBU.StateCN, s.BBU.State))
		}
		if hours, ok := retentionHours(s.BBU.Retention); ok && hours < 24 {
			add("warn", "bbu_retention", "电池", fmt.Sprintf("掉电保护时间仅 %d 小时（< 24h）", hours))
		}
		if s.BBU.Temp >= 55 {
			add("warn", "bbu_temp", "电池", fmt.Sprintf("电池温度 %d°C 偏高", s.BBU.Temp))
		}
	} else if s.Controller.Status != "" {
		add("info", "bbu_absent", "电池", "未检测到电池/电容（无掉电写缓存保护）")
	}

	// 最近事件里的严重项
	fatal, crit := 0, 0
	for _, e := range s.EventsRecent {
		switch e.Level {
		case "fatal":
			fatal++
		case "crit":
			crit++
		}
	}
	if fatal > 0 {
		add("warn", "event_fatal", "事件日志", fmt.Sprintf("自上次关机以来有 %d 条严重(fatal)事件", fatal))
	}
	if crit > 0 {
		add("info", "event_crit", "事件日志", fmt.Sprintf("自上次关机以来有 %d 条错误类事件", crit))
	}

	switch h.Level {
	case "ok":
		h.Summary = "阵列与硬盘状态正常"
	case "warn":
		h.Summary = "存在告警，建议关注"
	case "crit":
		h.Summary = "存在故障，需要立即处理"
	}
	return h
}

func rank(l string) int {
	switch l {
	case "crit", "fatal":
		return 3
	case "warn":
		return 2
	case "info":
		return 1
	}
	return 0
}

func (b BBU) Empty() bool { return b.Model == "" && b.State == "" }

// retentionHours 解析 "48 hours +" / "24 hours" 这类掉电保持时间。
func retentionHours(s string) (int, bool) {
	fields := strings.Fields(strings.ToLower(s))
	if len(fields) == 0 {
		return 0, false
	}
	n, err := strconv.Atoi(fields[0])
	if err != nil {
		return 0, false
	}
	if len(fields) > 1 && strings.HasPrefix(fields[1], "day") {
		n *= 24
	}
	return n, true
}

// ---------------------------------------------------------------- 文本报告

// TextReport 生成给人看的纯文本报告（CLI -once 使用，也用于 /api/export?type=report）。
func (s *Snapshot) TextReport() string {
	var b strings.Builder
	w := func(f string, a ...any) { fmt.Fprintf(&b, f+"\n", a...) }

	w("RAID 状态报告  (raidmon %s)", s.Version)
	w("生成时间: %s", s.Generated.Format("2006-01-02 15:04:05"))
	w("")
	c := s.Controller
	w("== 控制器 ==")
	w("  型号      : %s", c.Model)
	w("  序列号    : %s  SAS: %s", c.Serial, c.SASAddress)
	w("  固件      : %s (包 %s)", c.Firmware, c.FirmwareBuild)
	w("  驱动      : %s %s", c.DriverName, c.DriverVersion)
	w("  状态      : %s   ROC 温度: %d°C   缓存: %d MB", c.Status, c.ROCTemp, c.CacheMB)
	if len(c.Policies) > 0 {
		var ps []string
		for _, k := range []string{"Rebuild Rate", "PR Rate", "BGI Rate", "Check Consistency Rate", "Auto Rebuild", "Flush Time(Default)"} {
			if v, ok := c.Policies[k]; ok {
				ps = append(ps, k+"="+v)
			}
		}
		if len(ps) > 0 {
			w("  策略      : %s", strings.Join(ps, "  "))
		}
	}
	w("")
	if len(s.VDs) > 0 {
		w("== 虚拟磁盘 ==")
		w("  %s %s %s %s %s %s %s", pad("DG/VD", 7), pad("类型", 8), pad("状态", 6),
			pad("容量", 11), pad("缓存策略", 10), pad("一致性", 8), "名称")
		for _, v := range s.VDs {
			w("  %s %s %s %s %s %s %s", pad(v.ID, 7), pad(v.Type, 8), pad(v.StateCN, 6),
				pad(v.Size, 11), pad(cacheText(v.Cache), 10), pad(v.Consist, 8), v.Name)
		}
		w("")
	}
	if len(s.PDs) > 0 {
		w("== 物理硬盘 (%d 块) ==", len(s.PDs))
		w("  %s %s %s %s %s %s %s %s %s %s %s", pad("槽位", 6), pad("状态", 8), pad("容量", 10),
			pad("型号", 24), pad("序列号", 10), padr("温度", 5), padr("介质错", 7), padr("其他错", 7),
			padr("预测故", 7), padr("通电(h)", 9), padr("重映射", 7))
		for _, p := range s.PDs {
			w("  %s %s %s %s %s %s %s %s %s %s %s", pad(fmt.Sprintf("%d:%d", p.EID, p.Slot), 6),
				pad(p.StateCN, 8), pad(p.Size, 10), pad(trunc(p.Model, 24), 24), pad(p.SN, 10),
				padr(fmt.Sprintf("%d°C", p.Temp), 5), padr(strconv.Itoa(p.MediaErr), 7),
				padr(strconv.Itoa(p.OtherErr), 7), padr(strconv.Itoa(p.PredictFail), 7),
				padr(optInt(p.PowerOnHours), 9), padr(optInt(p.Reallocated), 7))
		}
		w("")
	}
	if !s.BBU.Empty() {
		b := s.BBU
		w("== 电池/电容 ==")
		w("  %s  %s(%s)  保持 %s  温度 %d°C  下次学习 %s", b.Model, b.StateCN, b.State, b.Retention, b.Temp, b.NextLearn)
		w("")
	}
	w("== 健康判定: %s ==", levelTextCN(s.Health.Level))
	w("  %s", s.Health.Summary)
	for _, is := range s.Health.Issues {
		if is.Level == "info" {
			continue
		}
		w("  [%s] %s: %s", levelTextCN(is.Level), is.Where, is.Text)
	}
	if len(s.Errors) > 0 {
		w("")
		w("== 采集告警 ==")
		for _, e := range s.Errors {
			w("  ! %s", e)
		}
	}
	return b.String()
}

func cacheText(c string) string {
	// RWBD 这类字符串是读/写/IO/磁盘缓存策略的缩写，原样展示更准确
	if c == "" {
		return "-"
	}
	return c
}

// dw 估算终端显示宽度：CJK 及全角字符按 2 列。
func dw(s string) int {
	n := 0
	for _, r := range s {
		if r >= 0x1100 && (r <= 0x115f || r == 0x2329 || r == 0x232a ||
			(r >= 0x2e80 && r <= 0xa4cf) || (r >= 0xac00 && r <= 0xd7a3) ||
			(r >= 0xf900 && r <= 0xfaff) || (r >= 0xfe30 && r <= 0xfe6f) ||
			(r >= 0xff00 && r <= 0xff60) || (r >= 0xffe0 && r <= 0xffe6)) {
			n += 2
		} else {
			n++
		}
	}
	return n
}

func pad(s string, width int) string {
	if d := dw(s); d < width {
		return s + strings.Repeat(" ", width-d)
	}
	return s
}

func padr(s string, width int) string {
	if d := dw(s); d < width {
		return strings.Repeat(" ", width-d) + s
	}
	return s
}

func trunc(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func optInt(p *int) string {
	if p == nil {
		return "-"
	}
	return strconv.Itoa(*p)
}

func levelTextCN(l string) string {
	switch l {
	case "ok":
		return "正常"
	case "warn":
		return "告警"
	case "crit":
		return "故障"
	case "fatal":
		return "严重"
	case "info":
		return "提示"
	}
	return l
}
