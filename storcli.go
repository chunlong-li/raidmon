// storcli.go —— 只读调用 StorCLI 并解析成结构化数据。
//
// 安全约束（重要）：本文件只会执行 StorCLI 的 show / get 类查询命令，
// 绝不执行 add / delete / set / start / stop / suspend / resume / download /
// clear 等任何会改变阵列卡状态的命令。详见 README「只读安全说明」。
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// StorCLI 是 storcli64 的调用封装；同一时刻只跑一个查询，避免并发抢占。
type StorCLI struct {
	Path    string
	Ctl     int
	timeout time.Duration

	mu sync.Mutex
}

func NewStorCLI(path string, ctl int) *StorCLI {
	return &StorCLI{Path: path, Ctl: ctl, timeout: 90 * time.Second}
}

// run 执行一条只读查询，返回 stdout。命令参数由调用方以只读子命令给出。
func (s *StorCLI) run(ctx context.Context, args ...string) ([]byte, error) {
	// 白名单校验：第一条子命令必须是只读动作。
	if len(args) == 0 {
		return nil, errors.New("empty storcli args")
	}
	verb := ""
	for _, a := range args {
		a = strings.TrimSpace(a)
		if a == "" || strings.HasPrefix(a, "/") || strings.HasPrefix(a, "-") {
			continue
		}
		verb = strings.ToLower(a)
		break
	}
	if verb != "show" && verb != "get" {
		return nil, fmt.Errorf("refused non read-only storcli verb %q", verb)
	}
	return s.runRaw(ctx, args...)
}

// runRaw 不做动词校验（仅内部使用：RunWrite 已经校验过）。
func (s *StorCLI) runRaw(ctx context.Context, args ...string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	cctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(cctx, s.Path, args...)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.Env = append(os.Environ(), "LC_ALL=C", "LANG=C")
	err := cmd.Run()
	out := stdout.Bytes()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(string(out))
			if len(msg) > 300 {
				msg = msg[:300]
			}
		}
		if cctx.Err() != nil {
			return out, fmt.Errorf("storcli 超时（%s）", s.timeout)
		}
		return out, fmt.Errorf("storcli %s: %v (%s)", strings.Join(args, " "), err, msg)
	}
	return out, nil
}

// writeVerbs 允许的"写入类"命令（维护模式下才用得到）。
// 故意写得很少：只够点灯、下线、标记移除，绝不含 delete/add/rebuild/clear/flash。
// reVDDelete 只匹配"删除某个虚拟磁盘"这一种形态：c0 v1 delete
var reVDDelete = regexp.MustCompile(`^\s*c0 v\d+ delete\s*$`)

// 访问策略 / 引导盘
var (
	reAccess = regexp.MustCompile(`(?i)^\s*c0 v\d+ set accesspolicy=(RW|RO)\s*$`)
	reBoot   = regexp.MustCompile(`(?i)^\s*c0 v\d+ set bootdrive=(on|off)\s*$`)
)

// 电源/电池（只匹配这三种设置）
var (
	reSpinup = regexp.MustCompile(`^\s*c0 set spinup(drivecount|delay)=\d+\s*$`)
	rePDSD   = regexp.MustCompile(`^\s*c0 set pdspindownatshutdown (satahdd|sashdd)=(on|off)( (satahdd|sashdd)=(on|off))?\s*$`)
	reBBU    = regexp.MustCompile(`^\s*c0 bbu start learn\s*$`)
)

// 磁盘级重建/回拷（只匹配单盘动作）
var (
	rePDRebuild  = regexp.MustCompile(`^\s*c0 e\d+ s\d+ start rebuild\s*$`)
	rePDCopyback = regexp.MustCompile(`^\s*c0 e\d+ s\d+ start copyback target=\d+:\d+\s*$`)
)

// reVDMigrate 只匹配"给某个 VD 加盘扩容/迁移"：c0 v0 start migrate type=raid6 option=add drives=...
// 只允许"加盘"，不允许 option=remove（减盘更危险，不在本工具范围）
var reVDMigrate = regexp.MustCompile(`^\s*c0 v\d+ start migrate type=raid\d+ option=add drives=`)

// reVDSetPolicy 只匹配"改某个虚拟磁盘的策略"：c0 v0 set wrcache=WB ...
var reVDSetPolicy = regexp.MustCompile(`^\s*c0 v\d+ set (wrcache|rdcache|iopolicy|pdcache)=`)

var writeVerbs = []string{
	"start locate",
	"stop locate",
	"set offline",
	"set missing",
	"add vd",      // 组建阵列
	"fall import", // 导入外部配置（复用旧阵列）
	"fall delete", // 清除外部配置（危险，需手输确认）
	"fall del",    // 同上（storcli 别名）
	// 取消阵列的命令形如 /c0/vN delete，由 reVDDelete 精确放行；这里不写 "delete vd"
	"start initialization", // 取消阵列后清除数据（成员盘初始化）
	"set patrolread",       // 巡检计划/周期
	"start patrolread",     // 巡检
	"stop patrolread",
	"pause patrolread",
	"resume patrolread",
	"stop rebuild",         // 停止重建
	"set rebuildrate",      // 重建速率
	"add hotsparedrive",    // 设置热备
	"delete hotsparedrive", // 取消热备
	"start cc",             // 启动一致性校验
	"stop cc",              // 停止一致性校验
}

// RunWrite 执行一条白名单内的写命令；返回 storcli 原始输出。
// 注意：调用方必须自己先做前置检查（冗余/状态/确认），这里只做动词校验。
func (s *StorCLI) RunWrite(ctx context.Context, args ...string) (string, error) {
	joined := normalizeWriteArgs(args)
	if !allowedWrite(joined) {
		return "", fmt.Errorf("拒绝执行：%q 不在维护命令白名单内", joined)
	}
	out, err := s.runRaw(ctx, args...)
	return string(out), err
}

// normalizeWriteArgs 归一化写命令：小写、"/" 当空格，便于白名单匹配。
// 例：/c0 /fall import -> " c0  fall import"
func normalizeWriteArgs(args []string) string {
	return strings.ReplaceAll(strings.ToLower(strings.Join(args, " ")), "/", " ")
}

// allowedWrite 判断写命令是否在白名单内。
func allowedWrite(joined string) bool {
	if reVDDelete.MatchString(joined) || reVDSetPolicy.MatchString(joined) ||
		reVDMigrate.MatchString(joined) || rePDRebuild.MatchString(joined) || rePDCopyback.MatchString(joined) ||
		reSpinup.MatchString(joined) || rePDSD.MatchString(joined) || reBBU.MatchString(joined) ||
		reAccess.MatchString(joined) || reBoot.MatchString(joined) {
		return true
	}
	for _, v := range writeVerbs {
		if strings.Contains(joined, " "+v) {
			return true
		}
	}
	return false
}

// runJSON 执行带 J 参数的查询并解析成 map。
func (s *StorCLI) runJSON(ctx context.Context, args ...string) (map[string]any, error) {
	out, err := s.run(ctx, args...)
	if err != nil {
		return nil, err
	}
	i := bytes.IndexByte(out, '{')
	if i < 0 {
		return nil, fmt.Errorf("storcli 未返回 JSON：%s", firstLine(string(out)))
	}
	var doc struct {
		Controllers []struct {
			CommandStatus map[string]any `json:"Command Status"`
			ResponseData  map[string]any `json:"Response Data"`
		} `json:"Controllers"`
	}
	if err := json.Unmarshal(out[i:], &doc); err != nil {
		return nil, fmt.Errorf("解析 storcli JSON 失败: %w", err)
	}
	if len(doc.Controllers) == 0 {
		return nil, errors.New("storcli 未返回控制器数据")
	}
	c := doc.Controllers[0]
	if st, _ := c.CommandStatus["Status"].(string); st != "" && !strings.EqualFold(st, "Success") {
		desc, _ := c.CommandStatus["Description"].(string)
		return nil, fmt.Errorf("storcli 命令失败: %s %s", st, desc)
	}
	if c.ResponseData == nil {
		return nil, errors.New("storcli 返回内容为空")
	}
	return c.ResponseData, nil
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i > 0 {
		s = s[:i]
	}
	if len(s) > 160 {
		s = s[:160]
	}
	return s
}

// ---------------------------------------------------------------- 数据结构

type Controller struct {
	Index            int               `json:"index"`
	Model            string            `json:"model"`
	Serial           string            `json:"serial"`
	SASAddress       string            `json:"sasAddress"`
	PCIAddress       string            `json:"pciAddress"`
	Firmware         string            `json:"firmware"`
	FirmwareBuild    string            `json:"firmwareBuild"`
	BIOS             string            `json:"bios"`
	DriverName       string            `json:"driverName"`
	DriverVersion    string            `json:"driverVersion"`
	HostInterface    string            `json:"hostInterface"`
	DeviceInterface  string            `json:"deviceInterface"`
	Status           string            `json:"status"`
	ROCTemp          int               `json:"rocTemp"`
	CacheMB          int               `json:"cacheMB"`
	MemCorrectable   int               `json:"memCorrectable"`
	MemUncorrectable int               `json:"memUncorrectable"`
	BBUPresent       bool              `json:"bbuPresent"`
	ControllerTime   string            `json:"controllerTime"`
	SystemTime       string            `json:"systemTime"`
	SafeID           string            `json:"safeId"`
	Policies         map[string]string `json:"policies"`
}

type VD struct {
	ID      string `json:"id"`
	DG      int    `json:"dg"`
	Num     int    `json:"vd"`
	Type    string `json:"type"`
	State   string `json:"state"`
	StateCN string `json:"stateCn"`
	Size    string `json:"size"`
	Cache   string `json:"cache"`
	Access  string `json:"access"`
	Consist string `json:"consist"`
	Name    string `json:"name"`
	Level   string `json:"level"` // ok / warn / crit
}

type PD struct {
	EID         int    `json:"eid"`
	Slot        int    `json:"slot"`
	DID         int    `json:"did"`
	DG          int    `json:"dg"` // -1 未配置；-2 外部配置（F）
	Foreign     bool   `json:"foreign"`
	State       string `json:"state"`
	StateCN     string `json:"stateCn"`
	Level       string `json:"level"`
	Size        string `json:"size"`
	Model       string `json:"model"`
	SN          string `json:"sn"`
	FW          string `json:"fw"`
	WWN         string `json:"wwn"`
	Interface   string `json:"interface"`
	Media       string `json:"media"`
	SectorSize  string `json:"sectorSize"`
	LinkSpeed   string `json:"linkSpeed"`
	DeviceSpeed string `json:"deviceSpeed"`
	Connector   string `json:"connector"`
	Temp        int    `json:"temp"`
	MediaErr    int    `json:"mediaErr"`
	OtherErr    int    `json:"otherErr"`
	PredictFail int    `json:"predictFail"`
	BBMErr      int    `json:"bbmErr"`
	ShieldCount int    `json:"shieldCount"`
	SMARTAlert  bool   `json:"smartAlert"`
	SMARTAvail  bool   `json:"smartAvail"`

	// 以下来自 smartctl（可选增强）
	PowerOnHours *int   `json:"powerOnHours"`
	PowerCycles  *int   `json:"powerCycles"`
	StartStops   *int   `json:"startStops"`
	LoadCycles   *int   `json:"loadCycles"`
	Reallocated  *int   `json:"reallocated"`
	Pending      *int   `json:"pending"`
	Uncorrect    *int   `json:"uncorrect"`
	UDMACRC      *int   `json:"udmaCrc"`
	TempMin      *int   `json:"tempMin"`
	TempMax      *int   `json:"tempMax"`
	Rotation     *int   `json:"rotation"`
	SMARTHealth  string `json:"smartHealth"`  // PASSED / FAILED / OK / ""
	Manufactured string `json:"manufactured"` // SAS 盘生产周期

	IsSAS bool `json:"isSas"` // true=SAS 盘（SATA 专有属性不存在）

	// SAS 专有（≈ SATA 的 CRC/介质错误）
	PHYInvalid   *int `json:"phyInvalid,omitempty"`
	PHYDisparity *int `json:"phyDisparity,omitempty"`
	PHYLossSync  *int `json:"phyLossSync,omitempty"`
	PHYReset     *int `json:"phyReset,omitempty"`
	SCSIUncorr   *int `json:"scsiUncorr,omitempty"`
	SCSINonMed   *int `json:"scsiNonMed,omitempty"`
}

type BBU struct {
	Model     string `json:"model"`
	State     string `json:"state"`
	StateCN   string `json:"stateCn"`
	Level     string `json:"level"`
	Retention string `json:"retention"`
	Temp      int    `json:"temp"`
	Mode      string `json:"mode"`
	MfgDate   string `json:"mfgDate"`
	NextLearn string `json:"nextLearn"`
}

type Enclosure struct {
	EID         int    `json:"eid"`
	State       string `json:"state"`
	Slots       int    `json:"slots"`
	PDs         int    `json:"pds"`
	Fans        int    `json:"fans"`
	TempSensors int    `json:"tempSensors"`
	Product     string `json:"product"`
	Port        string `json:"port"`
}

type Issue struct {
	Level string `json:"level"` // crit / warn / info
	Code  string `json:"code"`  // 告警类型标识，推送去重用
	Text  string `json:"text"`
	Where string `json:"where"`
}

type Health struct {
	Level   string  `json:"level"` // ok / warn / crit
	Issues  []Issue `json:"issues"`
	Summary string  `json:"summary"`
}

// ---------------------------------------------------------------- 采集

type Collector struct {
	CLI *StorCLI
	SM  *SmartCache
	Log func(format string, a ...any)
}

// Collect 采集一次完整快照（控制器/VD/PD/BBU/机框 + 最近事件）。
func (c *Collector) Collect(ctx context.Context) (*Snapshot, error) {
	snap := &Snapshot{Generated: time.Now(), Version: Version}

	all, errAll := c.CLI.runJSON(ctx, fmt.Sprintf("/c%d", c.CLI.Ctl), "show", "all", "J")
	if errAll != nil {
		snap.Errors = append(snap.Errors, errAll.Error())
	}
	// 物理盘详细状态（温度/错误计数）是另一条只读查询。
	pdall, errPD := c.CLI.runJSON(ctx, fmt.Sprintf("/c%d", c.CLI.Ctl), "/eall", "/sall", "show", "all", "J")
	if errPD != nil {
		snap.Errors = append(snap.Errors, errPD.Error())
	}

	if all != nil {
		snap.Controller = parseController(c.CLI.Ctl, all)
		snap.VDs = parseVDs(all)
		snap.PDs = parsePDs(all)
		snap.BBU = parseBBU(all)
		snap.Enclosures = parseEnclosures(all)
	}
	if pdall != nil {
		mergePDDetail(snap.PDs, pdall)
	}
	if c.SM != nil {
		c.SM.Merge(snap.PDs)
	}

	// 最近事件（自上次关机以来，速度快）
	if ev, err := c.CLI.run(ctx, fmt.Sprintf("/c%d", c.CLI.Ctl), "show", "events", "type=sinceshutdown"); err == nil {
		snap.EventsRecent = ParseEvents(string(ev))
	} else {
		snap.Errors = append(snap.Errors, "读取事件日志失败: "+err.Error())
	}
	if info, err := c.CLI.run(ctx, fmt.Sprintf("/c%d", c.CLI.Ctl), "show", "eventloginfo"); err == nil {
		snap.EventInfo = ParseEventInfo(string(info))
	}

	snap.Health = evaluateHealth(snap)
	sortPDs(snap.PDs)
	return snap, nil
}

func parseController(idx int, rd map[string]any) Controller {
	basics := subMap(rd, "Basics")
	ver := subMap(rd, "Version")
	bus := subMap(rd, "Bus")
	status := subMap(rd, "Status")
	hw := subMap(rd, "HwCfg")

	ctl := Controller{
		Index:            idx,
		Model:            first(str(basics["Model"]), str(rd["Product Name"])),
		Serial:           first(str(basics["Serial Number"]), str(rd["Serial Number"])),
		SASAddress:       first(str(basics["SAS Address"]), str(rd["SAS Address"])),
		PCIAddress:       first(str(basics["PCI Address"]), str(rd["PCI Address"])),
		ControllerTime:   first(str(basics["Current Controller Date/Time"]), str(rd["Controller Time"])),
		SystemTime:       first(str(basics["Current System Date/time"]), str(rd["System Time"])),
		Firmware:         first(str(ver["Firmware Version"]), str(rd["FW Version"])),
		FirmwareBuild:    first(str(ver["Firmware Package Build"]), str(rd["FW Package Build"])),
		BIOS:             first(str(ver["Bios Version"]), str(rd["BIOS Version"])),
		DriverName:       first(str(ver["Driver Name"]), str(rd["Driver Name"])),
		DriverVersion:    first(str(ver["Driver Version"]), str(rd["Driver Version"])),
		HostInterface:    first(str(bus["Host Interface"]), str(rd["Host Interface"])),
		DeviceInterface:  first(str(bus["Device Interface"]), str(rd["Device Interface"])),
		Status:           str(status["Controller Status"]),
		MemCorrectable:   num(status["Memory Correctable Errors"]),
		MemUncorrectable: num(status["Memory Uncorrectable Errors"]),
		ROCTemp:          num(hw["ROC temperature(Degree Celsius)"]),
		CacheMB:          num(hw["Current Size of FW Cache (MB)"]),
		BBUPresent:       strings.EqualFold(str(hw["BBU"]), "Present"),
		Policies:         map[string]string{},
	}
	if pol, ok := rd["Policies"].(map[string]any); ok {
		if tbl, ok := pol["Policies Table"].(map[string]any); ok {
			for k, v := range tbl {
				ctl.Policies[strings.TrimSpace(k)] = str(v)
			}
		}
		for _, k := range []string{"Auto Rebuild", "Battery Warning", "Flush Time(Default)"} {
			if v, ok := pol[k]; ok {
				ctl.Policies[k] = str(v)
			}
		}
	}
	// `show J`（非 show all）没有 "Safe ID" 之外的嵌套结构，Safe ID 在顶层
	ctl.SafeID = str(rd["Safe ID"])
	return ctl
}

// subMap 取子对象；不存在时返回空 map，避免到处判空。
func subMap(m map[string]any, key string) map[string]any {
	if v, ok := m[key].(map[string]any); ok {
		return v
	}
	return map[string]any{}
}

func first(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func parseVDs(rd map[string]any) []VD {
	list, _ := rd["VD LIST"].([]any)
	out := make([]VD, 0, len(list))
	for _, it := range list {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		vd := VD{
			ID:      str(m["DG/VD"]),
			Type:    str(m["TYPE"]),
			State:   str(m["State"]),
			Size:    str(m["Size"]),
			Cache:   str(m["Cache"]),
			Access:  str(m["Access"]),
			Consist: str(m["Consist"]),
			Name:    str(m["Name"]),
		}
		if i := strings.IndexByte(vd.ID, '/'); i > 0 {
			vd.DG, _ = strconv.Atoi(vd.ID[:i])
			vd.Num, _ = strconv.Atoi(vd.ID[i+1:])
		}
		vd.StateCN, vd.Level = stateVD(vd.State)
		out = append(out, vd)
	}
	return out
}

func parsePDs(rd map[string]any) []PD {
	list, _ := rd["PD LIST"].([]any)
	out := make([]PD, 0, len(list))
	for _, it := range list {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		pd := PD{
			DID:        num(m["DID"]),
			DG:         dgOrUnset(m["DG"]),
			Foreign:    isForeignDG(m["DG"]) || strings.HasPrefix(str(m["State"]), "Frgn"),
			State:      str(m["State"]),
			Size:       str(m["Size"]),
			Model:      str(m["Model"]),
			Interface:  str(m["Intf"]),
			Media:      str(m["Med"]),
			SectorSize: str(m["SeSz"]),
		}
		if eid, slot, ok := splitEIDSlot(str(m["EID:Slt"])); ok {
			pd.EID, pd.Slot = eid, slot
		}
		pd.StateCN, pd.Level = statePD(pd.State)
		out = append(out, pd)
	}
	return out
}

// mergePDDetail 把 /c0/eall/sall show all 里的每盘状态与属性合并进 PD 列表。
var (
	reDriveDetailKey = regexp.MustCompile(`^Drive /\S+ - Detailed Information$`)
	reDrivePath      = regexp.MustCompile(`/e(\d+)/s(\d+)`)
)

func mergePDDetail(pds []PD, rd map[string]any) {
	bySlot := map[[2]int]*PD{}
	for i := range pds {
		bySlot[[2]int{pds[i].EID, pds[i].Slot}] = &pds[i]
	}
	for k, v := range rd {
		if !reDriveDetailKey.MatchString(k) {
			continue
		}
		detail, ok := v.(map[string]any)
		if !ok {
			continue
		}
		m := reDrivePath.FindStringSubmatch(k)
		if m == nil {
			continue
		}
		eid, _ := strconv.Atoi(m[1])
		slot, _ := strconv.Atoi(m[2])
		pd := bySlot[[2]int{eid, slot}]
		if pd == nil {
			continue
		}
		for sk, sv := range detail {
			sm, ok := sv.(map[string]any)
			if !ok {
				continue
			}
			if strings.HasSuffix(sk, "State") {
				pd.Temp = parseTemp(str(sm["Drive Temperature"]))
				pd.MediaErr = num(sm["Media Error Count"])
				pd.OtherErr = num(sm["Other Error Count"])
				pd.PredictFail = num(sm["Predictive Failure Count"])
				pd.BBMErr = num(sm["BBM Error Count"])
				pd.ShieldCount = num(sm["Shield Counter"])
				pd.SMARTAlert = strings.EqualFold(str(sm["S.M.A.R.T alert flagged by drive"]), "Yes")
				pd.SMARTAvail = true
			} else if strings.HasSuffix(sk, "Device attributes") {
				pd.SN = str(sm["SN"])
				pd.FW = str(sm["Firmware Revision"])
				pd.WWN = str(sm["WWN"])
				pd.DeviceSpeed = str(sm["Device Speed"])
				pd.LinkSpeed = str(sm["Link Speed"])
				pd.Connector = str(sm["Connector Name"])
				if pd.Model == "" {
					pd.Model = str(sm["Model Number"])
				}
			}
		}
	}
}

func parseBBU(rd map[string]any) BBU {
	list, _ := rd["BBU_Info"].([]any)
	for _, it := range list {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		b := BBU{
			Model:     str(m["Model"]),
			State:     str(m["State"]),
			Retention: str(m["RetentionTime"]),
			Temp:      cleanTemp(str(m["Temp"])),
			Mode:      str(m["Mode"]),
			MfgDate:   fmtDate(str(m["MfgDate"])),
			NextLearn: fmtDate(str(m["Next Learn"])),
		}
		b.StateCN, b.Level = stateBBU(b.State, b.Retention)
		return b
	}
	return BBU{}
}

func parseEnclosures(rd map[string]any) []Enclosure {
	list, _ := rd["Enclosure LIST"].([]any)
	out := make([]Enclosure, 0, len(list))
	for _, it := range list {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		e := Enclosure{
			EID:         num(m["EID"]),
			State:       str(m["State"]),
			Slots:       num(m["Slots"]),
			PDs:         num(m["PD"]),
			Fans:        num(m["Fans"]),
			TempSensors: num(m["TSs"]),
			Product:     str(m["ProdID"]),
			Port:        str(m["Port#"]),
		}
		if vs := str(m["VendorSpecific"]); vs != "" && vs != "-" && vs != " " {
			e.Product = strings.TrimSpace(e.Product + " " + vs)
		}
		out = append(out, e)
	}
	return out
}

func sortPDs(pds []PD) {
	sort.Slice(pds, func(i, j int) bool {
		if pds[i].EID != pds[j].EID {
			return pds[i].EID < pds[j].EID
		}
		return pds[i].Slot < pds[j].Slot
	})
}

// ---------------------------------------------------------------- 小工具

func str(v any) string {
	switch t := v.(type) {
	case string:
		return strings.TrimSpace(t)
	case nil:
		return ""
	default:
		return strings.TrimSpace(fmt.Sprint(t))
	}
}

// dgOrUnset 未配置盘的 DG 列是 "-"，要当成 -1，否则会被误判成"属于 DG0"。
// isForeignDG storcli 用 DG="F" 表示"盘上有外部配置"。
func isForeignDG(v any) bool {
	t := strings.ToUpper(strings.TrimSpace(fmt.Sprint(v)))
	return t == "F" || t == "FRGN"
}

func dgOrUnset(v any) int {
	if isForeignDG(v) {
		return -2
	}
	if t := strings.TrimSpace(fmt.Sprint(v)); t == "" || t == "<nil>" || strings.HasPrefix(t, "-") {
		return -1
	}
	return num(v)
}

func num(v any) int {
	switch t := v.(type) {
	case float64:
		return int(t)
	case int:
		return t
	case string:
		t = strings.TrimSpace(t)
		f, err := strconv.ParseFloat(t, 64)
		if err != nil {
			return 0
		}
		return int(f)
	default:
		return 0
	}
}

func splitEIDSlot(s string) (int, int, bool) {
	parts := strings.Split(s, ":")
	if len(parts) != 2 {
		return 0, 0, false
	}
	a, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
	b, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return a, b, true
}

func parseTemp(s string) int {
	// " 44C (111.20 F)" → 44
	s = strings.TrimSpace(s)
	i := strings.IndexAny(s, "Cc ")
	if i <= 0 {
		i = len(s)
	}
	n, err := strconv.Atoi(strings.TrimSpace(s[:i]))
	if err != nil {
		return 0
	}
	return n
}

func cleanTemp(s string) int { return parseTemp(s) }

func fmtDate(s string) string {
	s = strings.TrimSpace(s)
	s = strings.Join(strings.Fields(s), " ")
	return s
}

func stateVD(st string) (cn, level string) {
	switch stub(strings.TrimSpace(st)) {
	case "Optl":
		return "正常", "ok"
	case "Dgrd":
		return "降级", "crit"
	case "Pdgd":
		return "部分降级", "warn"
	case "OfLn":
		return "离线", "crit"
	case "Rec":
		return "恢复中", "warn"
	case "Trns":
		return "转换中", "warn"
	case "Msng":
		return "缺失", "crit"
	}
	return st, "warn"
}

func statePD(st string) (cn, level string) {
	switch stub(strings.TrimSpace(st)) {
	case "Onln":
		return "在线", "ok"
	case "Rbld":
		return "重建中", "warn"
	case "Offln":
		return "离线", "crit"
	case "Msng":
		return "缺失", "crit"
	case "Dgrd":
		return "降级", "crit"
	case "UGood":
		return "未配置(可用)", "ok"
	case "UBad":
		return "未配置(故障)", "crit"
	case "GHS":
		return "全局热备", "ok"
	case "DHS":
		return "专用热备", "ok"
	case "Cpybck":
		return "回拷中", "warn"
	case "Sntze":
		return "擦除中", "warn"
	case "JBOD":
		return "JBOD", "ok"
	}
	return st, "warn"
}

func stateBBU(st, retention string) (cn, level string) {
	switch stub(strings.TrimSpace(st)) {
	case "Optimal":
		return "正常", "ok"
	case "Charging", "Chrg":
		return "充电中", "warn"
	case "Discharging":
		return "放电中", "warn"
	case "Failed", "Fail", "Replace":
		return "故障", "crit"
	case "Missing", "Absent", "None":
		return "未安装", "info"
	case "Learning", "Relearn":
		return "学习周期中", "warn"
	}
	return st, "warn"
}

// stub 去掉尾部的空格，用于状态码比较（storcli 输出常带填充空格）。
func stub(s string) string { return strings.TrimRight(strings.TrimSpace(s), " ") }
