package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// 定时任务：每日自动一致性校验、每周健康摘要
// ---------------------------------------------------------------------------

type schedState struct {
	DailyCCLast string `json:"dailyCCLast"` // "2006-01-02"
	WeeklyLast  string `json:"weeklyLast"`  // "2006-01-02"
}

func (a *App) schedStatePath() string { return filepath.Join(a.dataDir, "schedule-state.json") }

func (a *App) loadSchedState() schedState {
	var st schedState
	if b, err := os.ReadFile(a.schedStatePath()); err == nil {
		_ = json.Unmarshal(b, &st)
	}
	return st
}

func (a *App) saveSchedState(st schedState) {
	b, _ := json.Marshal(st)
	_ = os.WriteFile(a.schedStatePath(), b, 0o644)
}

// LoopSched 每 30 秒检查一次定时任务。
func (a *App) LoopSched(ctx context.Context) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.checkSched(ctx)
		}
	}
}

func (a *App) checkSched(ctx context.Context) {
	cfg := a.config()
	now := time.Now()
	hhmm := now.Format("15:04")
	day := now.Format("2006-01-02")
	st := a.loadSchedState()
	dirty := false

	// 每日一致性校验
	if cfg.Sched.DailyCC.Enabled && cfg.Sched.DailyCC.At == hhmm && st.DailyCCLast != day {
		if a.maintenanceOn() {
			logPrintf("定时任务：开始每日一致性校验")
			a.startCCAll(ctx)
		} else {
			logPrintf("定时任务：每日一致性校验被跳过（维护模式未开启）")
		}
		st.DailyCCLast = day
		dirty = true
	}

	// 每周健康摘要
	if cfg.Sched.Weekly.Enabled && cfg.Sched.Weekly.At == hhmm &&
		int(now.Weekday()) == cfg.Sched.Weekly.Weekday && st.WeeklyLast != day {
		logPrintf("定时任务：开始发送每周健康摘要")
		a.sendWeeklyReport(ctx)
		st.WeeklyLast = day
		dirty = true
	}

	if dirty {
		a.saveSchedState(st)
	}
}

// startCCAll 对所有阵列启动一致性校验。
func (a *App) startCCAll(ctx context.Context) {
	snap, err := a.current()
	if err != nil || snap == nil {
		return
	}
	for _, v := range snap.VDs {
		args := []string{fmt.Sprintf("/c0/v%d", v.Num), "start", "cc", "force"}
		if _, err := a.cli.RunWrite(ctx, args...); err != nil {
			logPrintf("定时 CC：v%d 启动失败：%v", v.Num, err)
			a.audit(nil, "sched-cc", fmt.Sprintf("%d/%d", v.DG, v.Num), false, "启动失败")
			continue
		}
		a.audit(nil, "sched-cc", fmt.Sprintf("%d/%d", v.DG, v.Num), true, "定时启动一致性校验")
	}
}

// sendWeeklyReport 推送一份健康摘要。
func (a *App) sendWeeklyReport(ctx context.Context) {
	snap, err := a.current()
	if err != nil || snap == nil {
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "【RAID 周报】%s\n", time.Now().Format("2006-01-02"))
	fmt.Fprintf(&b, "控制器：%s 固件 %s，ROC %d°C\n", snap.Controller.Model, snap.Controller.Firmware, snap.Controller.ROCTemp)
	for _, v := range snap.VDs {
		fmt.Fprintf(&b, "阵列 %d/%s：%s %s %s\n", v.DG, v.ID, v.Type, v.StateCN, v.Size)
	}
	crit, warn := 0, 0
	for _, is := range snap.Health.Issues {
		switch is.Level {
		case "crit", "fatal":
			crit++
		case "warn":
			warn++
		}
	}
	fmt.Fprintf(&b, "健康问题：严重 %d、警告 %d\n", crit, warn)
	maxTemp, maxSlot := 0, -1
	for _, p := range snap.PDs {
		if p.Temp > maxTemp {
			maxTemp, maxSlot = p.Temp, p.Slot
		}
	}
	if maxSlot >= 0 {
		fmt.Fprintf(&b, "最热硬盘：16:%d %d°C\n", maxSlot, maxTemp)
	}
	if snap.BBU.Model != "" {
		fmt.Fprintf(&b, "电池：%s %s\n", snap.BBU.Model, snap.BBU.StateCN)
	}
	fmt.Fprintf(&b, "面板：%s", a.effectivePanelURL())
	results := a.notify.SendSync(ctx, b.String())
	if len(results) == 0 {
		logPrintf("定时任务：周报未发送（没有配置告警通道）")
	}
	for _, r := range results {
		if !r.OK {
			logPrintf("定时任务：周报发送失败 %s: %s", r.Channel, r.Error)
		} else {
			logPrintf("定时任务：周报已发送 %s", r.Channel)
		}
	}
	a.audit(nil, "sched-weekly", "", len(results) > 0, "发送周报")
}
