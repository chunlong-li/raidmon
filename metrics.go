package main

import (
	"fmt"
	"net/http"
	"strings"
)

// ---------------------------------------------------------------------------
// Prometheus 指标导出（/metrics，无需登录，方便抓取）
// ---------------------------------------------------------------------------

func fmtFloat(v float64) string {
	return strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.3f", v), "0"), ".")
}
func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// handleMetrics 输出 Prometheus 文本格式指标。
func (a *App) handleMetrics(w http.ResponseWriter, r *http.Request) {
	snap, err := a.current()
	if err != nil || snap == nil {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		fmt.Fprintln(w, "# raidmon 还没有采集到数据")
		fmt.Fprintln(w, "raidmon_up 0")
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	var b strings.Builder

	line := func(name, help, typ string) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, typ)
	}
	val := func(name string, v float64, labels string) {
		if labels != "" {
			fmt.Fprintf(&b, "%s{%s} %s\n", name, labels, fmtFloat(v))
		} else {
			fmt.Fprintf(&b, "%s %s\n", name, fmtFloat(v))
		}
	}

	line("raidmon_up", "raidmon 是否正常采集", "gauge")
	val("raidmon_up", 1, "")

	line("raidmon_last_collect_timestamp_seconds", "最近一次采集的时间戳", "gauge")
	val("raidmon_last_collect_timestamp_seconds", float64(snap.Generated.Unix()), "")

	line("raidmon_controller_roc_temp_celsius", "控制器 ROC 温度", "gauge")
	val("raidmon_controller_roc_temp_celsius", float64(snap.Controller.ROCTemp), "")

	line("raidmon_disk_temperature_celsius", "硬盘温度", "gauge")
	line("raidmon_disk_media_errors_total", "介质错误数", "gauge")
	line("raidmon_disk_other_errors_total", "其他错误数", "gauge")
	line("raidmon_disk_predictive_failures_total", "预测故障计数", "gauge")
	line("raidmon_disk_smart_udma_crc_total", "SATA CRC 错误累计", "gauge")
	line("raidmon_disk_smart_reallocated", "已重映射扇区", "gauge")
	line("raidmon_disk_smart_power_on_hours", "通电小时数", "gauge")
	line("raidmon_disk_online", "硬盘是否在线", "gauge")
	for _, p := range snap.PDs {
		lbl := fmt.Sprintf(`eid="%d",slot="%d"`, p.EID, p.Slot)
		val("raidmon_disk_temperature_celsius", float64(p.Temp), lbl)
		val("raidmon_disk_media_errors_total", float64(p.MediaErr), lbl)
		val("raidmon_disk_other_errors_total", float64(p.OtherErr), lbl)
		val("raidmon_disk_predictive_failures_total", float64(p.PredictFail), lbl)
		val("raidmon_disk_online", b2f(p.State == "Onln"), lbl)
		if p.UDMACRC != nil {
			val("raidmon_disk_smart_udma_crc_total", float64(*p.UDMACRC), lbl)
		}
		if p.Reallocated != nil {
			val("raidmon_disk_smart_reallocated", float64(*p.Reallocated), lbl)
		}
		if p.PowerOnHours != nil {
			val("raidmon_disk_smart_power_on_hours", float64(*p.PowerOnHours), lbl)
		}
	}

	line("raidmon_vd_optimal", "阵列是否正常（1=Optimal）", "gauge")
	line("raidmon_vd_size_bytes", "阵列容量（字节）", "gauge")
	for _, v := range snap.VDs {
		lbl := fmt.Sprintf(`dg="%d",vd="%s",level="%s"`, v.DG, v.ID, v.Type)
		val("raidmon_vd_optimal", b2f(v.State == "Optl"), lbl)
	}

	line("raidmon_bbu_optimal", "电池是否正常", "gauge")
	val("raidmon_bbu_optimal", b2f(snap.BBU.State == "Optimal"), "")

	line("raidmon_bbu_temperature_celsius", "电池温度", "gauge")
	val("raidmon_bbu_temperature_celsius", float64(snap.BBU.Temp), "")

	line("raidmon_health_issues", "当前健康问题数量（按级别）", "gauge")
	crit, warn := 0, 0
	for _, is := range snap.Health.Issues {
		switch is.Level {
		case "crit", "fatal":
			crit++
		case "warn":
			warn++
		}
	}
	val("raidmon_health_issues", float64(crit), `level="crit"`)
	val("raidmon_health_issues", float64(warn), `level="warn"`)

	_, _ = w.Write([]byte(b.String()))
}
