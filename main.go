// raidmon —— LSI/Broadcom MegaRAID 阵列卡只读监控（硬盘信息 / 阵列 / 电池 / 事件日志）
//
// 全程只读：仅执行 storcli 的 show 类查询与 smartctl 查询，不写任何配置。
package main

import (
	"context"
	"embed"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

var Version = "1.0.8"

// BuildStamp 由开发部署脚本注入（-X main.BuildStamp=...），用来确认"跑的是不是最新代码"
var BuildStamp = ""

//go:embed web/index.html web/sponsor/*.png
var webFS embed.FS

func main() {
	var (
		listen     = flag.String("listen", ":8899", "HTTP 监听地址")
		storcli    = flag.String("storcli", "", "storcli64 路径（默认自动查找）")
		ctl        = flag.Int("ctl", 0, "控制器编号（storcli /cN）")
		cacheTTL   = flag.Duration("cache", 20*time.Second, "状态缓存/后台刷新间隔")
		smartOn    = flag.Bool("smart", true, "是否用 smartctl 补充 SMART 信息（需要 root）")
		smartDev   = flag.String("smart-dev", "", "MegaRAID 虚拟盘设备，默认自动探测")
		smartInt   = flag.Duration("smart-interval", 10*time.Minute, "SMART 刷新间隔")
		auth       = flag.String("auth", "", "HTTP Basic 认证，格式 user:pass（可选）")
		dataDir    = flag.String("data-dir", "", "数据目录（配置/更新缓存），默认自动探测 /data 或程序目录下 data")
		cfgFlag    = flag.String("config", "", "配置文件路径，默认 <数据目录>/config.json")
		notifyPath = flag.String("notify", "", "兼容旧参数：告警配置 JSON（等同 -config）")
		panelURL   = flag.String("panel-url", "", "告警消息附带的面板地址")
		once       = flag.Bool("once", false, "采集一次并打印文本报告后退出")
		asJSON     = flag.Bool("json", false, "输出 JSON 快照后退出（配合 -once 可省略）")
		evCount    = flag.Int("events", 0, "文本报告附带的最近事件条数（默认 0）")
		verFlag    = flag.Bool("version", false, "打印版本")
		updHelper  = flag.Bool("update-helper", false, "内部：Windows 更新器模式")
		fromPath   = flag.String("from", "", "内部：新版本程序路径（更新器）")
		toPath     = flag.String("to", "", "内部：安装位置程序路径（更新器）")
	)
	flag.Parse()

	if *verFlag {
		fmt.Println("raidmon", Version)
		return
	}
	log.SetFlags(log.LstdFlags)
	log.SetPrefix("[raidmon] ")

	// Windows 更新器模式：替换 exe 并拉起新版本，不启动服务
	if *updHelper {
		var restart []string
		if v := os.Getenv("RAIDMON_RESTART_ARGS"); v != "" {
			_ = json.Unmarshal([]byte(v), &restart)
		}
		if err := runUpdateHelper(helperArgs{From: *fromPath, To: *toPath, Restart: restart}); err != nil {
			log.Printf("更新器失败：%v", err)
			os.Exit(1)
		}
		return
	}
	cleanupOldExe()

	bin := findStorcli(*storcli)
	if bin == "" {
		log.Fatal("找不到 storcli64，请用 -storcli 指定，或把 storcli64 放到程序同目录")
	}
	if err := checkRoot(); err != nil {
		log.Printf("警告: %v（storcli 通常需要 root 权限）", err)
	}

	cli := NewStorCLI(bin, *ctl)
	sm := NewSmartCache(*smartOn, *smartDev, *smartInt)
	col := &Collector{CLI: cli, SM: sm, Log: log.Printf}

	dataRoot := resolveDataDir(*dataDir)
	cfgPath := *cfgFlag
	if cfgPath == "" {
		cfgPath = *notifyPath
	}
	if cfgPath == "" {
		cfgPath = filepath.Join(dataRoot, "config.json")
	}
	cfg := LoadConfig(cfgPath)
	if *panelURL != "" {
		cfg.Notify.PanelURL = *panelURL
	}
	// 面板地址留空就自动：这里只打日志，不写回 cfg（否则设置页一保存就被固化）
	if cfg.Notify.PanelURL == "" {
		if auto := autoPanelURL(*listen); auto != "" {
			log.Printf("面板地址未配置，自动使用 %s（访问面板后会优先用你访问的地址）", auto)
		}
	}
	for _, cand := range []string{"/etc/raidmon/notify.json"} {
		if cfgPath == filepath.Join(dataRoot, "config.json") {
			if _, err := os.Stat(cand); err == nil && !fileExists(cfgPath) {
				legacy := LoadConfig(cand)
				cfg.Notify = legacy.Notify
			}
		}
	}

	ntf := NewNotifier(cfg.Notify)
	if cfg.Notify.enabled() {
		log.Printf("告警推送已启用：%s", strings.Join(cfg.Notify.channels(), ", "))
	} else {
		log.Printf("告警推送未配置（面板「设置」里可填 webhook / Server酱 / 邮件）")
	}
	if cfg.Update.URL != "" {
		log.Printf("在线更新源：%s（%s）", cfg.Update.URL, cfg.Update.Channel)
	} else {
		log.Printf("在线更新未配置（面板「设置」里填 latest.json 地址）")
	}

	app := &App{
		cli: cli, col: col, sm: sm, ttl: *cacheTTL, auth: *auth,
		notify: ntf, dataDir: dataRoot, cfgPath: cfgPath, cfg: cfg, listen: *listen,
	}
	app.updater = NewUpdater(Version, dataRoot, app.updateCfg)
	app.notify.SetPanelResolver(app.effectivePanelURL)

	if *once || *asJSON {
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
		defer cancel()
		snap, err := col.Collect(ctx)
		if err != nil {
			log.Fatalf("采集失败: %v", err)
		}
		if sm.Enabled {
			sm.Refresh(ctx, snap.PDs)
			sm.Merge(snap.PDs)
			snap.Health = evaluateHealth(snap)
		}
		if *asJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			enc.Encode(snap)
			return
		}
		fmt.Print(snap.TextReport())
		if *evCount > 0 && len(snap.EventsRecent) > 0 {
			n := *evCount
			evs := snap.EventsRecent
			if n > len(evs) {
				n = len(evs)
			}
			fmt.Printf("\n== 最近事件（自上次关机以来，共 %d 条，显示最新 %d 条）==\n", len(evs), n)
			for _, e := range evs[len(evs)-n:] {
				fmt.Printf("  %s  %-4s  %s\n", e.Time, e.LevelCN, e.Desc)
			}
		}
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	app.refresh(ctx) // 启动即采一次，尽早暴露错误
	go app.loop(ctx)
	go sm.Loop(ctx, app.currentPDs)
	go app.updateWatcher(ctx)

	mux := http.NewServeMux()
	mux.HandleFunc("/", app.handleIndex)
	mux.HandleFunc("/api/status", app.handleStatus)
	mux.HandleFunc("/api/events", app.handleEvents)
	mux.HandleFunc("/api/export", app.handleExport)
	mux.HandleFunc("/api/refresh", app.handleRefresh)
	mux.HandleFunc("/api/notify/test", app.handleNotifyTest)
	mux.HandleFunc("/api/settings", app.handleSettings)
	mux.HandleFunc("/api/settings/test", app.handleSettingsTest)
	mux.HandleFunc("/api/version", app.handleVersion)
	mux.HandleFunc("/api/update/check", app.handleUpdateCheck)
	mux.HandleFunc("/api/update/apply", app.handleUpdateApply)
	// 维护模式（写操作，默认关闭）
	mux.HandleFunc("/api/maintenance/locate", app.handleLocate)
	mux.HandleFunc("/api/maintenance/remove", app.handleSafeRemove)
	mux.HandleFunc("/api/maintenance/offline", app.handleOffline)
	mux.HandleFunc("/api/maintenance/mounts", app.handleMounts)
	mux.HandleFunc("/api/maintenance/umount", app.handleUmount)
	mux.HandleFunc("/api/maintenance/candidates", app.handleCandidates)
	mux.HandleFunc("/api/maintenance/create-vd", app.handleCreateVD)
	mux.HandleFunc("/api/maintenance/foreign", app.handleForeign)
	mux.HandleFunc("/api/config/export", app.handleConfigExport)
	mux.HandleFunc("/api/maintenance/cc", app.handleCC)
	mux.HandleFunc("/api/maintenance/selftest", app.handleSelfTest)
	mux.HandleFunc("/api/maintenance/vd-access", app.handleVDAccess)
	mux.HandleFunc("/api/diagnostics", app.handleDiagnostics)
	mux.HandleFunc("/api/maintenance/power", app.handlePower)
	mux.HandleFunc("/api/maintenance/power-set", app.handlePowerSet)
	mux.HandleFunc("/api/maintenance/replace", app.handleReplaceInfo)
	mux.HandleFunc("/api/maintenance/replace-do", app.handleReplace)
	mux.HandleFunc("/api/maintenance/expand", app.handleExpandInfo)
	mux.HandleFunc("/api/maintenance/expand-do", app.handleExpand)
	mux.HandleFunc("/api/maintenance/vd-policy", app.handleVDPolicy)
	mux.HandleFunc("/api/maintenance/vd-policy-set", app.handleVDSetPolicy)
	mux.HandleFunc("/api/maintenance/tasks", app.handleTasks)
	mux.HandleFunc("/api/maintenance/task", app.handleTask)
	mux.HandleFunc("/api/maintenance/spares", app.handleSpares)
	mux.HandleFunc("/api/maintenance/spare", app.handleSpare)
	mux.HandleFunc("/api/maintenance/cc-status", app.handleCCStatus)
	mux.HandleFunc("/api/sponsor/state", app.handleSponsorState)
	mux.HandleFunc("/api/sponsor/seen", app.handleSponsorSeen)
	mux.HandleFunc("/api/maintenance/vds", app.handleVDs)
	mux.HandleFunc("/api/maintenance/delete-vd", app.handleDeleteVD)
	mux.HandleFunc("/api/maintenance/import-foreign", app.handleImportForeign)
	mux.HandleFunc("/api/maintenance/clear-foreign", app.handleClearForeign)
	mux.HandleFunc("/api/audit", app.handleAudit)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintln(w, "ok")
	})

	srv := &http.Server{
		Addr:              *listen,
		Handler:           app.withAuth(mux),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		log.Printf("raidmon %s 启动：监听 %s  storcli=%s  smart=%v",
			Version, *listen, bin, sm.Enabled)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("HTTP 服务退出: %v", err)
		}
	}()
	<-ctx.Done()
	log.Print("收到退出信号，正在关闭…")
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(sctx)
}

// ---------------------------------------------------------------- 应用

type App struct {
	cli    *StorCLI
	col    *Collector
	sm     *SmartCache
	ttl    time.Duration
	auth   string
	notify *Notifier

	viewerAt atomic.Int64 // 最近一次有浏览器在读 /api/status 的时间（unix nano）

	cfgMu   sync.RWMutex
	cfg     AppConfig
	cfgPath string
	dataDir string
	listen  string
	updater *Updater

	// 最近一次从浏览器访问用到的地址（含反代域名），用于告警消息里的链接
	accessMu   sync.RWMutex
	lastAccess string

	// 后台检查更新的结果（给面板显示「有新版本」）
	updMu      sync.RWMutex
	updAvail   bool
	updLatest  string
	updChecked string

	mu      sync.RWMutex
	snap    *Snapshot
	lastErr error

	refreshMu sync.Mutex
}

// updateWatcher 后台定期检查更新，结果给面板显示红点（不自动安装）。
func (a *App) updateWatcher(ctx context.Context) {
	if a.updater == nil {
		return
	}
	timer := time.NewTimer(45 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		if a.updateCfg().URL != "" {
			cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			res := a.updater.Check(cctx)
			cancel()
			a.updMu.Lock()
			a.updAvail = res.HasUpdate && res.Error == ""
			a.updLatest = res.Latest
			a.updChecked = time.Now().Format("2006-01-02 15:04:05")
			a.updMu.Unlock()
			if res.HasUpdate && res.Error == "" {
				log.Printf("后台检查：发现新版本 %s（当前 %s）", res.Latest, a.updater.CurrentVersion)
			}
		}
		timer.Reset(6 * time.Hour)
	}
}

// loop 按"有没有人在看页面 / 有没有开告警推送"决定采样节奏：
//   - 页面在看：Poll.PageSeconds（默认 60 秒）
//   - 没人看但开了推送：Poll.NotifySeconds（默认 10 分钟）
//   - 都没：完全不采集（等页面打开或改设置时再唤醒）
func (a *App) loop(ctx context.Context) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	lastMode := ""
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		now := time.Now()
		cfg := a.config()

		seen := time.Unix(0, a.viewerAt.Load())
		watching := !seen.IsZero() && now.Sub(seen) < 3*time.Minute
		notifyOn := notifyEnabled(cfg)

		var interval time.Duration
		mode := "idle"
		switch {
		case watching:
			mode = "page"
			interval = time.Duration(cfg.Poll.PageSeconds) * time.Second
		case notifyOn:
			mode = "notify"
			interval = time.Duration(cfg.Poll.NotifySeconds) * time.Second
		}
		if mode != lastMode {
			switch mode {
			case "idle":
				log.Printf("采样：无人查看且未开告警推送，暂停采集（盘可以休眠）")
			case "page":
				log.Printf("采样：页面打开中，每 %d 秒", cfg.Poll.PageSeconds)
			case "notify":
				log.Printf("采样：无人查看但已开告警推送，每 %d 秒", cfg.Poll.NotifySeconds)
			}
			lastMode = mode
		}
		if interval <= 0 {
			continue
		}
		if snap, err := a.current(); err == nil && snap != nil && now.Sub(snap.Generated) < interval {
			continue
		}
		a.refresh(ctx)
	}
}

// notifyEnabled 是否配置了任何告警推送通道。
func notifyEnabled(cfg AppConfig) bool { return cfg.Notify.enabled() }

func (a *App) refresh(ctx context.Context) {
	a.refreshMu.Lock()
	defer a.refreshMu.Unlock()

	rctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	snap, err := a.col.Collect(rctx)
	if err != nil {
		a.mu.Lock()
		a.lastErr = err
		a.mu.Unlock()
		log.Printf("采集失败: %v", err)
		return
	}
	// SMART：首次采集同步补一次；之后有盘缺数据（个别盘偶尔读不到）也补，最多 2 分钟一次
	if a.sm != nil && a.sm.Enabled && len(snap.PDs) > 0 {
		need := a.sm.LastRefresh().IsZero() || time.Since(a.sm.LastRefresh()) >= a.sm.Interval
		if !need && time.Since(a.sm.LastRefresh()) >= 2*time.Minute {
			a.sm.Merge(snap.PDs)
			for i := range snap.PDs {
				if snap.PDs[i].DID > 0 && snap.PDs[i].PowerOnHours == nil && snap.PDs[i].SMARTAvail {
					a.sm.Refresh(rctx, snap.PDs)
					a.sm.Merge(snap.PDs)
					snap.Health = evaluateHealth(snap)
					break
				}
			}
		} else if need {
			a.sm.Refresh(rctx, snap.PDs)
			a.sm.Merge(snap.PDs)
			snap.Health = evaluateHealth(snap)
		}
	}
	if at := a.sm.LastRefresh(); !at.IsZero() {
		t := at
		snap.SmartAt = &t
	}
	a.mu.Lock()
	a.snap = snap
	a.lastErr = nil
	a.mu.Unlock()

	// 告警判定（异步推送，不阻塞刷新）
	if n := a.notifierPtr(); n != nil {
		n.Evaluate(ctx, snap)
	}
}

func (a *App) current() (*Snapshot, error) {
	a.mu.RLock()
	snap, err := a.snap, a.lastErr
	a.mu.RUnlock()
	if snap != nil {
		return snap, nil
	}
	// 首次请求时同步采集
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	a.refresh(ctx)
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.snap == nil {
		return nil, err
	}
	return a.snap, nil
}

func (a *App) currentPDs() []PD {
	snap, _ := a.current()
	if snap == nil {
		return nil
	}
	return snap.PDs
}

func (a *App) withAuth(next http.Handler) http.Handler {
	if a.auth == "" {
		return next
	}
	user, pass, _ := strings.Cut(a.auth, ":")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != user || p != pass {
			w.Header().Set("WWW-Authenticate", `Basic realm="raidmon"`)
			http.Error(w, "未授权", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ---------------------------------------------------------------- HTTP

func (a *App) handleIndex(w http.ResponseWriter, r *http.Request) {
	a.noteAccess(r)
	// 赞助二维码（内嵌静态资源）
	if strings.HasPrefix(r.URL.Path, "/sponsor/") {
		name := strings.TrimPrefix(r.URL.Path, "/sponsor/")
		if strings.Contains(name, "..") || !strings.HasSuffix(name, ".png") {
			http.NotFound(w, r)
			return
		}
		b, err := webFS.ReadFile("web/sponsor/" + name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		_, _ = w.Write(b)
		return
	}
	if r.URL.Path != "/" && r.URL.Path != "/index.html" {
		http.NotFound(w, r)
		return
	}
	b, err := webFS.ReadFile("web/index.html")
	if err != nil {
		http.Error(w, "页面缺失", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(b)
}

func (a *App) handleStatus(w http.ResponseWriter, r *http.Request) {
	// 有人在看页面：记下时间，采样切到"页面节奏"
	a.viewerAt.Store(time.Now().UnixNano())
	a.noteAccess(r)
	snap, err := a.current()
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"data": snap,
		"server": map[string]any{
			"version":     Version,
			"storcli":     a.cli.Path,
			"controller":  a.cli.Ctl,
			"smartDev":    a.sm.Dev,
			"smartOn":     a.sm.Enabled,
			"cacheTTL":    a.ttl.String(),
			"panelUrl":    a.effectivePanelURL(),
			"panelSrc":    a.panelURLSource(),
			"notify":      a.notifierPtr().Config().channels(),
			"dataDir":     a.dataDir,
			"maintenance": a.maintenanceOn(),
			"updateUrl":   a.updateCfg().URL,
			"updateAvail": a.updateStatus(),
			"channel":     a.updateCfg().Channel,
		},
	})
}

func (a *App) handleEvents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	scope := q.Get("scope") // recent(默认) | all
	limit := atoiDefault(q.Get("limit"), 200)
	level := strings.ToLower(q.Get("level")) // all|warn|crit|fatal|info
	withProgress := q.Get("progress") == "1"

	var (
		events []Event
		info   EventInfo
		err    error
	)
	if scope == "all" {
		ctx, cancel := context.WithTimeout(r.Context(), 120*time.Second)
		defer cancel()
		var out []byte
		out, err = a.cli.run(ctx, fmt.Sprintf("/c%d", a.cli.Ctl), "show", "events")
		if err == nil {
			events = ParseEvents(string(out))
		}
	} else {
		snap, serr := a.current()
		if serr != nil {
			err = serr
		} else {
			events, info = snap.EventsRecent, snap.EventInfo
		}
	}

	filtered := make([]Event, 0, len(events))
	for i := len(events) - 1; i >= 0; i-- { // 新事件在前
		e := events[i]
		if !withProgress && e.Progress {
			continue
		}
		switch level {
		case "", "all":
		case "warn":
			if e.Level != "warn" && e.Level != "crit" && e.Level != "fatal" {
				continue
			}
		case "crit":
			if e.Level != "crit" && e.Level != "fatal" {
				continue
			}
		case "fatal":
			if e.Level != "fatal" {
				continue
			}
		case "info":
			if e.Level != "info" {
				continue
			}
		}
		filtered = append(filtered, e)
		if limit > 0 && len(filtered) >= limit {
			break
		}
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	// 刷屏折叠：同一描述 10 分钟内只留最新一条（重要事件不折叠）
	window := 10 * time.Minute
	if v := q.Get("window"); v != "" {
		if n := atoiDefault(v, 600); n > 0 {
			window = time.Duration(n) * time.Second
		}
	}
	rawShown := len(filtered)
	if q.Get("dedupe") != "0" {
		filtered = dedupeEvents(filtered, window)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"total":     len(events),
		"shown":     len(filtered),
		"rawShown":  rawShown,
		"windowSec": int(window.Seconds()),
		"info":      info,
		"events":    filtered,
	})
}

// handleExport 导出只读原始日志/报告，供留档或发给厂商。
func (a *App) handleExport(w http.ResponseWriter, r *http.Request) {
	typ := r.URL.Query().Get("type")
	base := fmt.Sprintf("/c%d", a.cli.Ctl)
	ctx, cancel := context.WithTimeout(r.Context(), 120*time.Second)
	defer cancel()

	var (
		args []string
		name string
	)
	switch typ {
	case "events":
		args = []string{base, "show", "events", "type=sinceshutdown"}
		name = "events-since-shutdown"
	case "events-all":
		args = []string{base, "show", "events"}
		name = "events-full"
	case "eventloginfo":
		args = []string{base, "show", "eventloginfo"}
		name = "eventlog-info"
	case "showall":
		args = []string{base, "show", "all"}
		name = "controller-show-all"
	case "pdall":
		args = []string{base, "/eall", "/sall", "show", "all"}
		name = "physical-drives"
	case "termlog":
		args = []string{base, "show", "termlog"}
		name = "firmware-termlog"
	case "report":
		snap, err := a.current()
		if err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		text := snap.TextReport()
		if len(snap.EventsRecent) > 0 {
			text += fmt.Sprintf("\n== 最近事件（自上次关机以来 %d 条）==\n", len(snap.EventsRecent))
			for _, e := range snap.EventsRecent {
				text += fmt.Sprintf("%s  %-4s  %s\n", e.Time, e.LevelCN, e.Desc)
			}
		}
		writeAttachment(w, "raidmon-report", text, "text/plain; charset=utf-8")
		return
	default:
		http.Error(w, "未知导出类型", http.StatusBadRequest)
		return
	}

	out, err := a.cli.run(ctx, args...)
	if err != nil && len(out) == 0 {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	writeAttachment(w, name, string(out), "text/plain; charset=utf-8")
}

func (a *App) handleRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	a.refresh(ctx)
	if a.sm.Enabled {
		if snap, err := a.current(); err == nil {
			a.sm.Refresh(ctx, snap.PDs)
		}
	}
	snap, err := a.current()
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": snap})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeAttachment(w http.ResponseWriter, name, body, ctype string) {
	fn := fmt.Sprintf("%s-%s.txt", name, time.Now().Format("20060102-150405"))
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Disposition", `attachment; filename="`+fn+`"`)
	w.Header().Set("Cache-Control", "no-store")
	w.Write([]byte(body))
}

// ---------------------------------------------------------------- 工具

func findStorcli(given string) string {
	cands := []string{}
	if given != "" {
		cands = append(cands, given)
	}
	if exe, err := os.Executable(); err == nil {
		cands = append(cands, filepath.Join(filepath.Dir(exe), "storcli64"))
	}
	cands = append(cands,
		filepath.Join(exeDir(), "bin", storcliName()),
		"/app/storcli64",
		"/vol1/1000/Docker/raidmon/storcli64",
		"/opt/MegaRAID/storcli/storcli64",
		"/usr/sbin/storcli64",
		"/usr/sbin/storcli",
	)
	for _, c := range cands {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c
		}
	}
	for _, n := range []string{storcliName(), "storcli64", "storcli"} {
		if p, err := exec.LookPath(n); err == nil {
			return p
		}
	}
	return ""
}

// storcliName 返回当前平台的 storcli 文件名（Windows 是 storcli64.exe）。
func storcliName() string {
	if runtime.GOOS == "windows" {
		return "storcli64.exe"
	}
	return "storcli64"
}

// exeDir 返回程序所在目录。
func exeDir() string {
	if exe, err := os.Executable(); err == nil {
		return filepath.Dir(exe)
	}
	return "."
}

func checkRoot() error {
	if os.Geteuid() != 0 {
		return fmt.Errorf("当前用户不是 root（euid=%d）", os.Geteuid())
	}
	return nil
}

func atoiDefault(s string, def int) int {
	if s == "" {
		return def
	}
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return def
		}
		n = n*10 + int(c-'0')
	}
	if n <= 0 {
		return def
	}
	return n
}
