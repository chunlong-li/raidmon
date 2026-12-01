// settings.go —— 设置页 API（告警通道 / 更新源）与在线更新接口。
package main

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

func readBody(r *http.Request, limit int64) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r.Body, limit))
}

func logPrintf(format string, a ...any) { log.Printf(format, a...) }

func itoa2(n int) string { return strconv.Itoa(n) }

// ---------------------------------------------------------------- 配置访问

// notifierPtr 取当前告警器（设置保存时会整体替换，需加锁）。
func (a *App) notifierPtr() *Notifier {
	a.cfgMu.RLock()
	defer a.cfgMu.RUnlock()
	return a.notify
}

func (a *App) updateCfg() UpdateConfig {
	a.cfgMu.RLock()
	defer a.cfgMu.RUnlock()
	return a.cfg.Update
}

func (a *App) config() AppConfig {
	a.cfgMu.RLock()
	defer a.cfgMu.RUnlock()
	return a.cfg
}

// applyConfig 保存并热生效：重建告警器（重新建基线，避免旧告警刷屏）。
func (a *App) applyConfig(cfg AppConfig) error {
	if err := SaveConfig(a.cfgPath, cfg); err != nil {
		return err
	}
	ntf := NewNotifier(cfg.Notify)
	a.cfgMu.Lock()
	a.cfg, a.notify = cfg, ntf
	a.cfgMu.Unlock()
	return nil
}

func resolveDataDir(flagVal string) string {
	if flagVal != "" {
		return flagVal
	}
	if v := os.Getenv("RAIDMON_DATA_DIR"); v != "" {
		return v
	}
	// 容器里约定挂载到 /data；不可写就退回到程序目录旁的 data/
	if st, err := os.Stat("/data"); err == nil && st.IsDir() {
		if f, err := os.CreateTemp("/data", ".wtest"); err == nil {
			f.Close()
			os.Remove(f.Name())
			return "/data"
		}
	}
	base := "."
	if exe, err := os.Executable(); err == nil {
		base = filepath.Dir(exe)
	}
	return filepath.Join(base, "data")
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

// ---------------------------------------------------------------- 设置接口

func (a *App) handleSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		cfg := a.config()
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true,
			"data": map[string]any{
				"notify":            cfg.Notify.masked(),
				"update":            cfg.Update,
				"maintenance":       cfg.Maintenance,
				"poll":              cfg.Poll,
				"auth":              map[string]any{"enabled": cfg.Auth.Enabled && cfg.Auth.User != "", "user": cfg.Auth.User},
				"sched":             cfg.Sched,
				"maintenanceOn":     a.maintenanceOn(),
				"configPath":        a.cfgPath,
				"version":           Version,
				"panelUrlEffective": a.effectivePanelURL(),
				"panelUrlSource":    a.panelURLSource(),
			},
		})
	case http.MethodPost:
		var in struct {
			AppConfig
			AuthPassword string `json:"authPassword"`
		}
		body, err := readBody(r, 1<<20)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		if err := json.Unmarshal(body, &in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请求格式错误：" + err.Error()})
			return
		}
		old := a.config()
		mergeMasked(&old, &in.AppConfig)
		// 登录：密码留空表示沿用旧哈希；启用时必须有用户名和密码（或已有哈希）
		in.Auth.User = strings.TrimSpace(in.Auth.User)
		if in.Auth.Enabled {
			if in.AuthPassword != "" {
				in.Auth.Salt = newSalt()
				in.Auth.Hash = hashPassword(in.Auth.Salt, in.AuthPassword)
			} else if in.Auth.Hash == "" {
				in.Auth.Salt = old.Auth.Salt
				in.Auth.Hash = old.Auth.Hash
			}
			if in.Auth.User == "" || in.Auth.Hash == "" {
				writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "启用登录需要填写用户名和密码"})
				return
			}
		} else {
			in.Auth.Salt = old.Auth.Salt
			in.Auth.Hash = old.Auth.Hash
		}
		in.Auth.Salt = firstNonEmpty(in.Auth.Salt, old.Auth.Salt)
		in.Auth.Hash = firstNonEmpty(in.Auth.Hash, old.Auth.Hash)
		if err := in.validate(); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		if err := a.applyConfig(in.AppConfig); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "保存失败：" + err.Error()})
			return
		}
		logf := func(msg string) { logPrintf("设置已更新：%s", msg) }
		if in.Update.URL != "" {
			logf("更新源 " + in.Update.URL + "（" + in.Update.Channel + "）")
		}
		if len(in.Notify.channels()) > 0 {
			logf("告警通道 " + strings.Join(in.Notify.channels(), "/"))
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true,
			"data": map[string]any{
				"notify":      in.Notify.masked(),
				"update":      in.Update,
				"maintenance": in.Maintenance,
				"poll":        in.Poll,
				"auth":        map[string]any{"enabled": in.Auth.Enabled, "user": in.Auth.User},
				"sched":       in.Sched,
			},
		})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleSettingsTest 立刻按当前配置发一条测试消息，逐通道返回结果。
func (a *App) handleSettingsTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ntf := a.notifierPtr()
	cfg := ntf.Config()
	if !cfg.enabled() {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "还没有配置任何推送通道"})
		return
	}
	snap, err := a.current()
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	msg := "【RAID 测试】raidmon 告警通道测试\n控制器：" + snap.Controller.Model +
		"\n状态：" + levelTextCN(snap.Health.Level) + " · " + snap.Health.Summary +
		"\n硬盘：" + itoa2(len(snap.PDs)) + " 块 · 控制器温度 " + itoa2(snap.Controller.ROCTemp) + "°C"
	if u := a.effectivePanelURL(); u != "" {
		msg += "\n面板：" + u
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	results := ntf.SendSync(ctx, msg)
	allOK := true
	for _, res := range results {
		if !res.OK {
			allOK = false
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": allOK, "results": results, "message": msg})
}

func (a *App) handleNotifyTest(w http.ResponseWriter, r *http.Request) {
	a.handleSettingsTest(w, r)
}

func (a *App) handleVersion(w http.ResponseWriter, r *http.Request) {
	cfg := a.updateCfg()
	writeJSON(w, http.StatusOK, map[string]any{
		"version":     Version,
		"build":       BuildStamp,
		"os":          runtime.GOOS,
		"arch":        runtime.GOARCH,
		"dataDir":     a.dataDir,
		"configPath":  a.cfgPath,
		"updateUrl":   cfg.URL,
		"channel":     cfg.Channel,
		"runtimeBin":  a.updater.RuntimeBinary(),
		"lastUpdate":  a.updater.LastUpdate(),
		"maintenance": a.maintenanceOn(),
	})
}

func (a *App) handleUpdateCheck(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	res := a.updater.Check(ctx)
	code := http.StatusOK
	if res.Error != "" {
		code = http.StatusBadGateway
	}
	writeJSON(w, code, map[string]any{"ok": res.Error == "", "data": res, "error": res.Error})
}

// handleUpdateApply 下载并替换运行时二进制，随后退出进程由重启策略拉起新版本。
func (a *App) handleUpdateApply(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	v, newBin, err := a.updater.Apply(ctx)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	msg := "已更新到 " + v + "，进程即将重启（约 3 秒），稍后自动刷新"
	if runtime.GOOS == "windows" {
		msg = "已更新到 " + v + "，更新器正在替换程序并重启（约 5 秒），稍后自动刷新"
	}
	// 先回响应再退出，否则前端拿不到结果
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": v, "message": msg})
	go func() {
		time.Sleep(1200 * time.Millisecond)
		if runtime.GOOS == "windows" {
			// 交给更新器：等本进程退出 → 替换被占用的 exe → 拉起新版本
			exe, eerr := os.Executable()
			if eerr == nil {
				args, _ := json.Marshal(os.Args[1:])
				cmd := exec.Command(newBin, "-update-helper", "-from", newBin, "-to", exe)
				cmd.Env = append(os.Environ(), "RAIDMON_RESTART_ARGS="+string(args))
				cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
				if serr := cmd.Start(); serr != nil {
					logPrintf("拉起更新器失败：%v（新版本已下载到 %s，可手动替换）", serr, newBin)
					os.Exit(1)
				}
				logPrintf("已交给更新器（pid=%d）替换 %s，主进程退出（新版本 %s）", cmd.Process.Pid, exe, v)
				os.Exit(0)
			}
			logPrintf("取自身路径失败，无法自动更新：%v", eerr)
			os.Exit(1)
		}
		logPrintf("更新完成，退出进程等待重启（新版本 %s）", v)
		os.Exit(0)
	}()
}

// firstNonEmpty 返回第一个非空字符串。
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
