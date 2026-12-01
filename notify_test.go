package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// 记录 webhook 收到的消息
type hookRecorder struct {
	mu   sync.Mutex
	msgs []string
	srv  *httptest.Server
}

func newHook(t *testing.T) *hookRecorder {
	t.Helper()
	h := &hookRecorder{}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.msgs = append(h.msgs, string(b))
		h.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *hookRecorder) wait(t *testing.T, n int) []string {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		h.mu.Lock()
		got := append([]string(nil), h.msgs...)
		h.mu.Unlock()
		if len(got) >= n {
			return got
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	t.Fatalf("期望 %d 条推送，实际 %d 条：%v", n, len(h.msgs), h.msgs)
	return nil
}

func testSnap(issues ...Issue) *Snapshot {
	s := &Snapshot{
		Version:   "test",
		Generated: time.Now(),
		Controller: Controller{
			Model:   "LSI MegaRAID SAS 9271-8i",
			Status:  "Optimal",
			ROCTemp: 70,
		},
		VDs: []VD{{ID: "0/0", Type: "RAID6", Size: "10.913 TB", StateCN: "正常", Level: "ok"}},
		PDs: []PD{{EID: 16, Slot: 0}},
	}
	s.Health.Issues = issues
	s.Health.Level = "ok"
	for _, is := range issues {
		if rank(is.Level) > rank(s.Health.Level) {
			s.Health.Level = is.Level
		}
	}
	return s
}

func testNotifier(h *hookRecorder) *Notifier {
	n := NewNotifier(NotifyConfig{
		Webhook:         WebhookConf{URL: h.srv.URL, Kind: "generic"},
		MinLevel:        "warn",
		CooldownMinutes: 60,
		OnRecovery:      true,
		OnNewFatalEvent: true,
		PanelURL:        "http://example:8899",
	})
	n.log = func(string, ...any) {}
	return n
}

func TestNotifierBaselineThenAlertThenRecovery(t *testing.T) {
	h := newHook(t)
	n := testNotifier(h)
	ctx := context.Background()

	// 1) 首次只建立基线，不推送历史告警
	n.Evaluate(ctx, testSnap(Issue{Level: "warn", Code: "ctl_temp", Where: "控制器", Text: "ROC 温度 82°C 偏高"}))
	time.Sleep(150 * time.Millisecond)
	if len(h.msgs) != 0 {
		t.Fatalf("首次基线不应推送，实际 %d 条", len(h.msgs))
	}

	// 2) 新增告警 → 推一条，且内容包含位置与说明
	n.Evaluate(ctx, testSnap(
		Issue{Level: "warn", Code: "ctl_temp", Where: "控制器", Text: "ROC 温度 82°C 偏高"},
		Issue{Level: "crit", Code: "pd_state", Where: "硬盘 16:1", Text: "状态 离线（Offln）"},
	))
	got := h.wait(t, 1)
	if !strings.Contains(got[0], "硬盘 16:1") || !strings.Contains(got[0], "离线") {
		t.Fatalf("推送内容不对: %s", got[0])
	}
	// 基线里已存在的告警只能出现在「当前未处理」，不能进「本次新告警」
	newPart := got[0]
	if i := strings.Index(newPart, "当前未处理"); i > 0 {
		newPart = newPart[:i]
	}
	if strings.Contains(newPart, "ROC 温度 82°C 偏高") {
		t.Fatalf("基线告警被当成新告警推送了: %s", newPart)
	}

	// 3) 告警恢复正常 → 推恢复消息
	n.Evaluate(ctx, testSnap(Issue{Level: "warn", Code: "ctl_temp", Where: "控制器", Text: "ROC 温度 82°C 偏高"}))
	got = h.wait(t, 2)
	if !strings.Contains(got[1], "已恢复") {
		t.Fatalf("恢复消息格式不对: %s", got[1])
	}
}

func TestNotifierCooldownSuppressesFlapping(t *testing.T) {
	h := newHook(t)
	n := testNotifier(h)
	ctx := context.Background()
	issue := Issue{Level: "warn", Code: "pd_crc", Where: "硬盘 16:0", Text: "CRC 错误"}

	n.Evaluate(ctx, testSnap(issue)) // 基线
	n.Evaluate(ctx, testSnap())      // 消失 → 恢复消息
	n.Evaluate(ctx, testSnap(issue)) // 冷却期内再次出现 → 不推
	got := h.wait(t, 1)
	time.Sleep(200 * time.Millisecond)
	if len(got) != 1 {
		t.Fatalf("冷却期内应只收到 1 条恢复消息，实际 %d 条: %v", len(got), got)
	}
}

func TestNotifierFatalEvent(t *testing.T) {
	h := newHook(t)
	n := testNotifier(h)
	ctx := context.Background()

	first := testSnap()
	first.EventInfo.Newest = 100
	n.Evaluate(ctx, first) // 基线事件序号
	time.Sleep(100 * time.Millisecond)

	second := testSnap()
	second.EventInfo.Newest = 102
	second.EventsRecent = []Event{
		{Seq: 101, Level: "crit", Time: "2026-11-29 10:00:00", Desc: "PD 16:0 failed"},
		{Seq: 102, Level: "fatal", Time: "2026-11-29 10:05:00", Desc: "Controller encountered a fatal error and was reset"},
	}
	n.Evaluate(ctx, second)
	got := h.wait(t, 1)
	if !strings.Contains(got[0], "fatal error") {
		t.Fatalf("fatal 事件未推送: %s", got[0])
	}
}

func TestClassifyEventLevels(t *testing.T) {
	cases := []struct {
		desc string
		want string
	}{
		{"Controller encountered a fatal error and was reset", "fatal"},
		{"PD 16:0 failed", "crit"},
		{"Media Error on PD 16:0", "crit"},
		{"Battery started charging", "warn"},
		{"Consistency Check progress on VD 0/0 is 45.0%(120s)", "info"},
		{"Inserted: PD 16:0(e16/s0)", "info"},
		{"Battery charge complete", "info"},
		{"Shutdown command received from host", "info"},
	}
	for _, c := range cases {
		if lvl, _ := classifyEvent(c.desc); lvl != c.want {
			t.Errorf("classifyEvent(%q) = %s, 期望 %s", c.desc, lvl, c.want)
		}
	}
}

func TestParseEventsText(t *testing.T) {
	text := `
seqNum: 0x0000ed47
Time: Sun Nov 15 19:47:21 2026

Code: 0x0000002a
Class: 0
Locale: 0x20
Event Description: Shutdown command received from host
Event Data:
===========
None

seqNum: 0x0000ed48
Seconds since last reboot: 8
Code: 0x00000000
Class: 0
Locale: 0x20
Event Description: Firmware initialization started (PCI ID 005b/1000/9271/1000)
Event Data:
===========
VendorId: 1000
DeviceId: 5b

CLI Version = 007.3811.0000
`
	evs := ParseEvents(text)
	if len(evs) != 2 {
		t.Fatalf("解析出 %d 条事件，期望 2: %+v", len(evs), evs)
	}
	if evs[0].Seq != 0xed47 || evs[0].Time != "2026-11-15 19:47:21" {
		t.Fatalf("第一条解析错误: %+v", evs[0])
	}
	if !strings.Contains(evs[1].Data, "DeviceId: 5b") {
		t.Fatalf("事件数据解析错误: %+v", evs[1])
	}
}

func TestRetentionHours(t *testing.T) {
	cases := map[string]int{"48 hours +": 48, "24 hours": 24, "2 days": 48, "1 day": 24}
	for in, want := range cases {
		got, ok := retentionHours(in)
		if !ok || got != want {
			t.Errorf("retentionHours(%q) = %d,%v 期望 %d", in, got, ok, want)
		}
	}
}

func TestLoopbackVariant(t *testing.T) {
	u := &Updater{localIPs: map[string]bool{"192.0.2.10": true}}

	got, ok := u.loopbackVariant("http://192.0.2.10:18080/raidmon/latest.json")
	if !ok || got != "http://127.0.0.1:18080/raidmon/latest.json" {
		t.Fatalf("本机地址应回退到回环，得到 %q ok=%v", got, ok)
	}
	if _, ok := u.loopbackVariant("http://192.168.1.191:18080/x"); ok {
		t.Fatal("非本机地址不应回退")
	}
	if _, ok := u.loopbackVariant("http://127.0.0.1:18080/x"); ok {
		t.Fatal("回环地址不需要再回退")
	}
	if _, ok := u.loopbackVariant("https://example.com/x"); ok {
		t.Fatal("外网域名不应回退")
	}
}

func TestAutoPanelURLShape(t *testing.T) {
	got := autoPanelURL(":8899")
	if got != "" && !strings.HasPrefix(got, "http://") {
		t.Fatalf("自动面板地址格式不对: %q", got)
	}
	if got != "" && !strings.HasSuffix(got, ":8899") {
		t.Fatalf("端口没跟随 -listen: %q", got)
	}
	if g := autoPanelURL(":1234"); g != "" && !strings.HasSuffix(g, ":1234") {
		t.Fatalf("自定义端口没生效: %q", g)
	}
	if ip := preferredLocalIP(); ip != "" && strings.HasPrefix(ip, "127.") {
		t.Fatalf("不该选回环地址: %q", ip)
	}
}

func TestEffectivePanelURL(t *testing.T) {
	a := &App{cfgPath: filepath.Join(t.TempDir(), "config.json"), listen: ":8899"}
	if err := a.applyConfig(defaultConfig()); err != nil {
		t.Fatal(err)
	}

	// 1) 没配置、没访问记录 → 自动探测
	got := a.effectivePanelURL()
	if got == "" || !strings.HasPrefix(got, "http://") {
		t.Fatalf("应回退到自动探测，得到 %q", got)
	}

	// 2) 有访问记录 → 用访问地址（优先反代头）
	req := httptest.NewRequest("GET", "http://panel.example.com/", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("X-Forwarded-Host", "panel.example.com")
	a.noteAccess(req)
	if got := a.effectivePanelURL(); got != "https://panel.example.com" {
		t.Fatalf("应使用最近访问地址，得到 %q", got)
	}

	// 3) 回环地址不记录（保持自动探测）
	req2 := httptest.NewRequest("GET", "http://127.0.0.1:8899/", nil)
	a.noteAccess(req2)
	if got := a.effectivePanelURL(); got != "https://panel.example.com" {
		t.Fatalf("回环地址不应覆盖，得到 %q", got)
	}

	// 4) 设置里显式配置优先
	cfg := defaultConfig()
	cfg.Notify.PanelURL = "https://my.domain/raidmon"
	if err := a.applyConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if got := a.effectivePanelURL(); got != "https://my.domain/raidmon" {
		t.Fatalf("设置应优先，得到 %q", got)
	}
}

func TestManifestURLBeta(t *testing.T) {
	u := &Updater{}
	cases := []struct{ in, channel, want string }{
		{"https://gw/raidmon/latest.json", "beta", "https://gw/raidmon/beta/latest.json"},
		{"https://gw/raidmon/latest.json", "stable", "https://gw/raidmon/latest.json"},
		{"https://gw/raidmon/", "beta", "https://gw/raidmon/beta/latest.json"},
		{"", "beta", ""},
	}
	for _, c := range cases {
		if got := u.manifestURL(UpdateConfig{URL: c.in, Channel: c.channel}); got != c.want {
			t.Errorf("manifestURL(%q,%s) = %q, 期望 %q", c.in, c.channel, got, c.want)
		}
	}
	// 四段测试版号要能比出"有更新"
	if compareVersion("1.0.8.1130.1", "1.0.8") <= 0 {
		t.Fatal("测试版号应比同前缀正式版新")
	}
	if compareVersion("1.0.9", "1.0.8.1130.9") <= 0 {
		t.Fatal("更高的正式版应胜过测试版")
	}
}

func TestMaintenanceGuards(t *testing.T) {
	if !isRedundant("RAID6") || !isRedundant("raid5") {
		t.Fatal("RAID5/6 应识别为有冗余")
	}
	if isRedundant("RAID0") {
		t.Fatal("RAID0 无冗余")
	}
	if minDisksFor["RAID6"] != 4 {
		t.Fatalf("RAID6 最少盘数应为 4，得到 %d", minDisksFor["RAID6"])
	}
	// 保护规则
	cases := []struct {
		m         mountInfo
		protected bool
	}{
		{mountInfo{Device: "/dev/sda1", Mount: "/", FSType: "btrfs"}, true},
		{mountInfo{Device: "/dev/mapper/trim_02ce-x", Mount: "/vol1", FSType: "btrfs"}, true},
		{mountInfo{Device: "/dev/mapper/trim_02ce-x", Mount: "/vol1/data", FSType: "btrfs"}, true},
		{mountInfo{Device: "/dev/sdb1", Mount: "/mnt/usb", FSType: "ext4"}, false},
		{mountInfo{Device: "proc", Mount: "/proc", FSType: "proc"}, true},
		{mountInfo{Device: "/dev/sdz1", Mount: "/mnt/backup", FSType: "xfs"}, false},
	}
	for _, c := range cases {
		got := isProtectedMount(c.m) != ""
		if got != c.protected {
			t.Errorf("isProtectedMount(%s on %s) = %v，期望 %v", c.m.Device, c.m.Mount, got, c.protected)
		}
	}
}

func TestParseSASSmart(t *testing.T) {
	// 真实 Seagate SAS 输出（16:3 ST6000NM0095）
	out := `SMART Health Status: OK
Current Drive Temperature:     38 C
Drive Trip Temperature:        60 C
Accumulated power on time, hours:minutes 15804:28
Manufactured in week 40 of year 2018
Specified cycle count over device lifetime:  10000
Accumulated start-stop cycles:  590
Specified load-unload count over device lifetime:  300000
Accumulated load-unload cycles: 128998
Elements in grown defect list: 0
`
	in := parseSMART(out)
	if in.PowerOnHours == nil || *in.PowerOnHours != 15804 {
		t.Fatalf("通电小时解析失败: %v", in.PowerOnHours)
	}
	if in.StartStops == nil || *in.StartStops != 590 {
		t.Fatalf("启停次数解析失败: %v", in.StartStops)
	}
	if in.LoadCycles == nil || *in.LoadCycles != 128998 {
		t.Fatalf("加载循环解析失败: %v", in.LoadCycles)
	}
	if in.Reallocated == nil || *in.Reallocated != 0 {
		t.Fatalf("grown defect 解析失败: %v", in.Reallocated)
	}
	if in.Health != "OK" {
		t.Fatalf("健康状态解析失败: %q", in.Health)
	}
	if in.Manufactured != "2018 年第 40 周" {
		t.Fatalf("生产周期解析失败: %q", in.Manufactured)
	}
}

func TestParseSASPhyAndErrors(t *testing.T) {
	// 真实 -l sasphy + SCSI error counter log 片段
	out := `Accumulated power on time, hours:minutes 15804:28
Accumulated start-stop cycles:  590
Elements in grown defect list: 0
  phy identifier = 0
    Invalid DWORD count = 3
    Running disparity error count = 0
    Loss of DWORD synchronization count = 1
    Phy reset problem count = 2
Error counter log:
           Errors Corrected by           Total   Correction     Gigabytes    Total
               ECC          rereads/    errors   algorithm      processed    uncorrected
           fast | delayed   rewrites  corrected  invocations   [10^9 bytes]  errors
read:      38486        0         0     38486          0          0.006           5
write:         0        0         0         0          0          0.267           1
Non-medium error count:        0
`
	in := parseSMART(out)
	if in.PHYInvalid == nil || *in.PHYInvalid != 3 {
		t.Fatalf("Invalid DWORD 解析失败: %v", in.PHYInvalid)
	}
	if in.PHYLossSync == nil || *in.PHYLossSync != 1 {
		t.Fatalf("失步解析失败: %v", in.PHYLossSync)
	}
	if in.PHYReset == nil || *in.PHYReset != 2 {
		t.Fatalf("PHY 复位解析失败: %v", in.PHYReset)
	}
	if in.SCSIUncorr == nil || *in.SCSIUncorr != 6 {
		t.Fatalf("SCSI 不可纠正错误应为 read5+write1=6，得到 %v", in.SCSIUncorr)
	}
	if in.PowerCycles == nil || *in.PowerCycles != 590 {
		t.Fatalf("SAS 通电次数应取 start-stop=590，得到 %v", in.PowerCycles)
	}
}

func TestDetectSASTransport(t *testing.T) {
	sas := "Transport protocol:   SAS (SPL-4)\nAccumulated power on time, hours:minutes 15804:28\n"
	if in := parseSMART(sas); !in.IsSAS {
		t.Fatal("SAS 盘应识别 isSas=true")
	}
	sata := "Transport protocol:   Serial ATA\n  5 Reallocated_Sector_Ct 0x0033 100 100 005 Pre-fail Always - 0\n"
	if in := parseSMART(sata); in.IsSAS {
		t.Fatal("SATA 盘不应识别成 SAS")
	}
}

func TestDedupeEvents(t *testing.T) {
	mk := func(desc, tm string, lvl string) Event {
		return Event{Desc: desc, DescCN: desc, Time: tm, Level: lvl}
	}
	list := []Event{
		mk("Foreign Configuration Detected", "2026-11-30 20:40:00", "warn"),
		mk("Foreign Configuration Detected", "2026-11-30 20:39:40", "warn"),
		mk("Foreign Configuration Detected", "2026-11-30 20:39:20", "warn"),
		mk("Foreign Configuration Detected", "2026-11-30 20:20:00", "warn"), // 超过 10 分钟窗口
		mk("Media Error on PD 0(e0/s0)", "2026-11-30 20:39:50", "crit"),
		mk("Media Error on PD 0(e0/s0)", "2026-11-30 20:39:30", "crit"),
	}
	out := dedupeEvents(list, 10*time.Minute)
	if len(out) != 4 {
		t.Fatalf("期望 4 条（2 条 Foreign + 2 条 crit 不折叠），得到 %d: %+v", len(out), out)
	}
	if out[0].Count != 3 {
		t.Fatalf("第一条 Foreign 应折叠 3 条，得到 %d", out[0].Count)
	}
	if out[1].Level != "warn" || out[1].Count != 1 {
		t.Fatalf("20:20 那条应单独保留，得到 %+v", out[1])
	}
	if out[2].Level != "crit" || out[3].Level != "crit" {
		t.Fatal("crit 事件不应被折叠")
	}
}

func TestCreateVDPlan(t *testing.T) {
	// 容量计算
	if got := vdCapacity(6, 4<<40, 5); got != 12<<40 {
		t.Fatalf("RAID6 5 盘 4TB 应为 12TB，得到 %d", got)
	}
	if got := vdCapacity(5, 4<<40, 5); got != 16<<40 {
		t.Fatalf("RAID5 5 盘 4TB 应为 16TB，得到 %d", got)
	}
	if got := vdCapacity(1, 4<<40, 2); got != 4<<40 {
		t.Fatalf("RAID1 2 盘 4TB 应为 4TB，得到 %d", got)
	}
	// 尺寸解析
	tb := func(v float64) int64 { return int64(v * float64(int64(1)<<40)) }
	gb := func(v float64) int64 { return int64(v * float64(int64(1)<<30)) }
	cases := map[string]int64{
		"3.637 TB":   tb(3.637),
		"558.911 GB": gb(558.911),
		"512 B":      512,
	}
	for in, want := range cases {
		if got := sizeToBytes(in); got != want {
			t.Fatalf("sizeToBytes(%q)=%d，期望 %d", in, got, want)
		}
	}
	// 级别归一化
	for in, want := range map[string]int{"5": 5, "r6": 6, "RAID10": 10, "raid0": 0} {
		if got, ok := normLevel(in); !ok || got != want {
			t.Fatalf("normLevel(%q)=%d,%v，期望 %d", in, got, ok, want)
		}
	}
	if _, ok := normLevel("7"); ok {
		t.Fatal("RAID7 不支持")
	}
}

func TestWriteWhitelist(t *testing.T) {
	allow := [][]string{
		{"/c0", "/fall", "import"},
		{"/c0", "/fall", "delete"},
		{"/c0", "add", "vd", "r5", "drives=16:2,16:3,16:7"},
		{"/c0/v1", "delete"},
		{"/c0/v1", "start", "cc", "force"},
		{"/c0/v1", "stop", "cc"},
		{"/c0/e16/s2", "start", "initialization"},
		{"/c0/e16/s0", "set", "offline"},
		{"/c0/e16/s3", "start", "locate"},
	}
	for _, a := range allow {
		if !allowedWrite(normalizeWriteArgs(a)) {
			t.Fatalf("应放行却拒绝: %v", a)
		}
	}
	deny := [][]string{
		{"/c0/v1", "delete", "preservedcache"},
		{"/c0", "delete", "vd", "all"},
		{"/c0/v1", "start", "rebuild"},
		{"/c0", "clear", "config"},
		{"/c0", "download", "file=x"},
		{"/c1/v1", "delete", "force"},
	}
	for _, a := range deny {
		if allowedWrite(normalizeWriteArgs(a)) {
			t.Fatalf("应拒绝却放行: %v", a)
		}
	}
}

func TestVDSetPolicyWhitelist(t *testing.T) {
	allow := [][]string{
		{"/c0/v0", "set", "rdcache=NoRA"},
		{"/c0/v0", "set", "accesspolicy=RO"},
		{"/c0/v0", "set", "accesspolicy=RW"},
		{"/c0/v0", "set", "bootdrive=on"},
		{"/c0/v0", "set", "bootdrive=off"},
		{"/c0/v0", "set", "wrcache=WB"},
		{"/c0/v0", "set", "wrcache=WT", "rdcache=RA", "iopolicy=Direct", "pdcache=Default"},
	}
	for _, a := range allow {
		if !allowedWrite(normalizeWriteArgs(a)) {
			t.Fatalf("应放行却拒绝: %v", a)
		}
	}
	deny := [][]string{
		{"/c0/v0", "set", "name=hack"},
		{"/c0/v0", "set", "emulationType=0"},
		{"/c0/v0", "set", "hidden=on"},
		{"/c0/v0", "set", "hidden=on"},
	}
	for _, a := range deny {
		if allowedWrite(normalizeWriteArgs(a)) {
			t.Fatalf("应拒绝却放行: %v", a)
		}
	}
}

func TestVDMigrateWhitelist(t *testing.T) {
	allow := [][]string{
		{"/c0/v0", "start", "migrate", "type=raid6", "option=add", "drives=16:2,16:7"},
		{"/c0/v0", "start", "migrate", "type=raid5", "option=add", "drives=16:3"},
	}
	for _, a := range allow {
		if !allowedWrite(normalizeWriteArgs(a)) {
			t.Fatalf("应放行却拒绝: %v", a)
		}
	}
	deny := [][]string{
		{"/c0/v0", "start", "migrate", "type=raid6", "option=remove", "drives=16:0"},
		{"/c0/v0", "start", "migrate", "type=raid6"},
		{"/c0/v0", "expand", "Size=100"},
	}
	for _, a := range deny {
		if allowedWrite(normalizeWriteArgs(a)) {
			t.Fatalf("应拒绝却放行: %v", a)
		}
	}
}

func TestPDReplaceWhitelist(t *testing.T) {
	allow := [][]string{
		{"/c0/e16/s2", "start", "rebuild"},
		{"/c0/e16/s2", "start", "copyback", "target=16:0"},
	}
	for _, a := range allow {
		if !allowedWrite(normalizeWriteArgs(a)) {
			t.Fatalf("应放行却拒绝: %v", a)
		}
	}
	deny := [][]string{
		{"/c0/e16/s2", "start", "rebuild", "force"},
		{"/c0/e16/s2", "start", "copyback"},
		{"/c0/e16", "start", "rebuild"},
	}
	for _, a := range deny {
		if allowedWrite(normalizeWriteArgs(a)) {
			t.Fatalf("应拒绝却放行: %v", a)
		}
	}
}

func TestPowerWhitelist(t *testing.T) {
	allow := [][]string{
		{"/c0", "set", "spinupdrivecount=3"},
		{"/c0", "set", "spinupdelay=12"},
		{"/c0", "set", "pdspindownatshutdown", "satahdd=on", "sashdd=off"},
		{"/c0", "set", "pdspindownatshutdown", "satahdd=off"},
		{"/c0/bbu", "start", "learn"},
	}
	for _, a := range allow {
		if !allowedWrite(normalizeWriteArgs(a)) {
			t.Fatalf("应放行却拒绝: %v", a)
		}
	}
	deny := [][]string{
		{"/c0", "set", "spinupdrivecount=abc"},
		{"/c0", "set", "pdspindownatshutdown", "nvmessd=on"},
		{"/c0/bbu", "stop", "learn"},
		{"/c0", "set", "power=on"},
	}
	for _, a := range deny {
		if allowedWrite(normalizeWriteArgs(a)) {
			t.Fatalf("应拒绝却放行: %v", a)
		}
	}
}
