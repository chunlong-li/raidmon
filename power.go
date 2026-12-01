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
// 电源 / 电池：上电错峰、关机停转、电池学习
// ---------------------------------------------------------------------------

type powerInfo struct {
	SpinupCount  int    `json:"spinupCount"`
	SpinupDelay  int    `json:"spinupDelay"`
	SpinDownMode string `json:"spinDownMode"`
	SpinDownMin  int    `json:"spinDownMinutes"`
	BBUModel     string `json:"bbuModel"`
	BBUState     string `json:"bbuState"`
	BBURetention string `json:"bbuRetention"`
	BBUTemp      int    `json:"bbuTemp"`
	BBUNextLearn string `json:"bbuNextLearn"`
	BBUPresent   bool   `json:"bbuPresent"`
}

func (a *App) powerOf(ctx context.Context) (powerInfo, bool) {
	out, err := a.cli.run(ctx, "/c0", "show", "all")
	if err != nil {
		return powerInfo{}, false
	}
	p := powerInfo{}
	for _, line := range strings.Split(string(out), "\n") {
		t := strings.TrimSpace(line)
		k, v, ok := strings.Cut(t, "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		switch k {
		case "Max Drives to Spinup at One Time":
			p.SpinupCount = num(v)
		case "Delay Among Spinup Groups (sec)":
			p.SpinupDelay = num(v)
		case "Spin Down Mode":
			p.SpinDownMode = v
		case "Default spin down time (mins)":
			p.SpinDownMin = num(v)
		}
	}
	return p, true
}

// handlePower 返回电源/电池设置与电池状态。
func (a *App) handlePower(w http.ResponseWriter, r *http.Request) {
	snap, err := a.readySnap(r.Context())
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	p, ok := a.powerOf(r.Context())
	if !ok {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "读不到控制器电源属性"})
		return
	}
	if snap.BBU.Model != "" && snap.BBU.Model != "-" {
		p.BBUPresent = true
		p.BBUModel = snap.BBU.Model
		p.BBUState = snap.BBU.StateCN
		p.BBURetention = snap.BBU.Retention
		p.BBUTemp = snap.BBU.Temp
		p.BBUNextLearn = snap.BBU.NextLearn
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "maintenance": a.maintenanceOn(), "power": p})
}

// handlePowerSet 修改电源设置 / 触发电池学习。
func (a *App) handlePowerSet(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !a.requireMaintenance(w) {
		return
	}
	var req struct {
		Op      string `json:"op"` // set-spinup | set-pddown | bbu-learn
		Count   int    `json:"count"`
		Delay   int    `json:"delay"`
		SATA    string `json:"sata"`
		SAS     string `json:"sas"`
		Confirm string `json:"confirm"`
		DryRun  bool   `json:"dryRun"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请求格式错误"})
		return
	}
	var phrase string
	var cmds [][]string
	switch req.Op {
	case "set-spinup":
		if req.Count < 1 || req.Count > 32 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "同时上电盘数只能是 1–32"})
			return
		}
		if req.Delay < 0 || req.Delay > 600 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "上电延迟只能是 0–600 秒"})
			return
		}
		phrase = fmt.Sprintf("确定把上电错峰设为%d块/%d秒", req.Count, req.Delay)
		cmds = [][]string{
			{"/c0", "set", fmt.Sprintf("spinupdrivecount=%d", req.Count)},
			{"/c0", "set", fmt.Sprintf("spinupdelay=%d", req.Delay)},
		}
	case "set-pddown":
		okVal := func(v string) bool { return v == "on" || v == "off" }
		if !okVal(req.SATA) || !okVal(req.SAS) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "sata/sas 只能是 on 或 off"})
			return
		}
		phrase = "确定设置关机停转"
		cmds = [][]string{{"/c0", "set", "pdspindownatshutdown", "satahdd=" + req.SATA, "sashdd=" + req.SAS}}
	case "bbu-learn":
		phrase = "确定开始电池学习"
		cmds = [][]string{{"/c0/bbu", "start", "learn"}}
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "未知操作"})
		return
	}
	if req.Confirm != phrase {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "确认短语不正确，请手输：" + phrase})
		return
	}
	if req.DryRun {
		var ss []string
		for _, c := range cmds {
			ss = append(ss, "storcli "+strings.Join(c, " "))
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "dryRun": true,
			"message": "将执行：\n" + strings.Join(ss, "\n") + "\n（未执行）"})
		return
	}
	for _, c := range cmds {
		out, err := a.cli.RunWrite(r.Context(), c...)
		if err != nil || !strings.Contains(strings.ToLower(string(out)), "status = success") {
			a.audit(r, "power-"+req.Op, "", false, "storcli 返回失败："+strings.Join(c, " "))
			writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "执行失败", "output": string(out)})
			return
		}
	}
	a.audit(r, "power-"+req.Op, "", true, phrase)
	a.refreshUntil(r.Context(), 8*time.Second, func(s *Snapshot) bool { return true })
	msg := map[string]string{
		"set-spinup": "上电错峰已更新",
		"set-pddown": "关机停转设置已更新",
		"bbu-learn":  "已开始电池学习（会充电/放电一次，期间写缓存策略可能临时变为写穿，属正常）",
	}[req.Op]
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg})
}
