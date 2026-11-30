// smart.go —— 通过 smartctl 的 MegaRAID 直通模式补充每块盘的真实 SMART
// （通电时间、重映射扇区等；这些信息 storcli 不提供）。
// 只读：smartctl 仅做查询，不加任何 -t / --set 之类动作。
package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

type SmartInfo struct {
	PowerOnHours *int
	PowerCycles  *int
	StartStops   *int
	LoadCycles   *int
	Reallocated  *int
	Pending      *int
	Uncorrect    *int
	UDMACRC      *int
	TempMin      *int
	TempMax      *int
	Rotation     *int
	Manufactured string
	Health       string

	// SAS 专有：PHY 链路错误（≈SATA 的 CRC）+ SCSI 错误计数
	IsSAS         bool
	PHYInvalid    *int
	PHYDisparity  *int
	PHYLossSync   *int
	PHYReset      *int
	SCSIUncorr    *int
	SCSINonMed    *int
	SCSICorrected *int
}

type SmartCache struct {
	Enabled  bool
	Dev      string
	Interval time.Duration
	Log      func(string, ...any)

	mu   sync.RWMutex
	data map[int]*SmartInfo
	at   time.Time
}

func NewSmartCache(enabled bool, dev string, interval time.Duration) *SmartCache {
	if dev == "" {
		dev = detectMegaRAIDDisk()
	}
	return &SmartCache{Enabled: enabled, Dev: dev, Interval: interval, data: map[int]*SmartInfo{}}
}

// detectMegaRAIDDisk 找出控制器呈现给系统的第一块虚拟盘（/dev/sdX）。
func detectMegaRAIDDisk() string {
	if runtime.GOOS != "linux" {
		return "" // Windows / 其它平台没有 /sys 与 /dev/sdX，直接关掉 SMART 增强
	}
	paths, _ := filepath.Glob("/sys/block/sd*/device/model")
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		m := strings.ToLower(string(b))
		if strings.Contains(m, "megaraid") || strings.Contains(m, "mr9") ||
			strings.Contains(m, "avago") || strings.Contains(m, "lsi") {
			name := filepath.Base(filepath.Dir(filepath.Dir(p)))
			return "/dev/" + name
		}
	}
	return "/dev/sda"
}

// Merge 把 SMART 数据合并进 PD 列表。
func (s *SmartCache) Merge(pds []PD) {
	if s == nil {
		return
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := range pds {
		info := s.data[pds[i].DID]
		if info == nil {
			continue
		}
		p := &pds[i]
		p.PowerOnHours = info.PowerOnHours
		p.PowerCycles = info.PowerCycles
		p.StartStops = info.StartStops
		p.LoadCycles = info.LoadCycles
		p.Reallocated = info.Reallocated
		p.Pending = info.Pending
		p.Uncorrect = info.Uncorrect
		p.UDMACRC = info.UDMACRC
		p.TempMin = info.TempMin
		p.TempMax = info.TempMax
		p.Rotation = info.Rotation
		p.SMARTHealth = info.Health
		p.Manufactured = info.Manufactured
		p.IsSAS = info.IsSAS
		p.PHYInvalid = info.PHYInvalid
		p.PHYDisparity = info.PHYDisparity
		p.PHYLossSync = info.PHYLossSync
		p.PHYReset = info.PHYReset
		p.SCSIUncorr = info.SCSIUncorr
		p.SCSINonMed = info.SCSINonMed
	}
}

// LastRefresh 返回上次 SMART 采集时间。
func (s *SmartCache) LastRefresh() time.Time {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.at
}

// Refresh 对给定物理盘逐块执行 smartctl（只读）。
func (s *SmartCache) Refresh(ctx context.Context, pds []PD) {
	if s == nil || !s.Enabled {
		return
	}
	dev := s.Dev
	if dev == "" {
		return
	}
	newData := make(map[int]*SmartInfo, len(pds))
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 3) // 并发限制，别给卡太大压力

	for _, pd := range pds {
		if pd.DID <= 0 {
			continue
		}
		wg.Add(1)
		go func(did int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			info, err := querySMART(ctx, dev, did)
			if err != nil {
				return
			}
			mu.Lock()
			newData[did] = info
			mu.Unlock()
		}(pd.DID)
	}
	wg.Wait()

	if len(newData) > 0 {
		s.mu.Lock()
		s.data = newData
		s.at = time.Now()
		s.mu.Unlock()
	}
}

// Loop 周期性刷新 SMART 数据；getPDs 每次取当前最新盘列表。
func (s *SmartCache) Loop(ctx context.Context, getPDs func() []PD) {
	if s == nil || !s.Enabled {
		return
	}
	interval := s.Interval
	if interval < time.Minute {
		interval = 10 * time.Minute
	}
	time.Sleep(3 * time.Second) // 等首个快照就绪
	for {
		if pds := getPDs(); len(pds) > 0 {
			s.Refresh(ctx, pds)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

// querySMART 读取单块盘（-d megaraid,<DID>）的 SMART 信息。
func querySMART(ctx context.Context, dev string, did int) (*SmartInfo, error) {
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	var out bytes.Buffer
	// -a（all）：SAS 盘的 "Elements in grown defect list" 只有全量输出里才有
	cmd := exec.CommandContext(cctx, "smartctl", "-d", fmt.Sprintf("megaraid,%d", did), "-a", dev)
	cmd.Stdout = &out
	cmd.Stderr = nil
	cmd.Env = append(os.Environ(), "LC_ALL=C", "LANG=C")
	if err := cmd.Run(); err != nil {
		// smartctl 用退出码表达健康状态，输出仍可能有效：有输出就继续解析
		if out.Len() < 40 {
			return nil, err
		}
	}
	text := out.String()

	// SAS 盘的 PHY 链路错误只在 -l sasphy 里，单独补一次
	if strings.Contains(text, "SAS (SPL") || strings.Contains(text, "Transport protocol:   SAS") {
		if extra, err := runSmartctl(ctx, dev, did, "-l", "sasphy"); err == nil && len(extra) > 20 {
			text += "\n" + extra
		}
	}
	return parseSMART(text), nil
}

// runSmartctl 跑一条 smartctl 附加查询（只读）。
func runSmartctl(ctx context.Context, dev string, did int, extra ...string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	args := append([]string{"-d", fmt.Sprintf("megaraid,%d", did)}, append(extra, dev)...)
	var out bytes.Buffer
	cmd := exec.CommandContext(cctx, "smartctl", args...)
	cmd.Stdout = &out
	cmd.Stderr = nil
	cmd.Env = append(os.Environ(), "LC_ALL=C", "LANG=C")
	err := cmd.Run()
	return out.String(), err
}

var (
	reRotation = regexp.MustCompile(`(?i)Rotation Rate:\s*(\d+)\s*rpm`)
	reTempNow  = regexp.MustCompile(`(?i)(?:Current Drive Temperature|Drive Temperature):\s*(\d+)\s*C`)
	// Seagate/HGST SAS：`Accumulated power on time, hours:minutes 15804:28`（空格，不带冒号）
	reSASPower   = regexp.MustCompile(`(?i)Accumulated power on time,\s*hours:minutes\s+(\d+):(\d+)`)
	reSASStart   = regexp.MustCompile(`(?i)Accumulated start-stop cycles:\s*(\d+)`)
	reSASLoad    = regexp.MustCompile(`(?i)Accumulated load-unload cycles:\s*(\d+)`)
	reSASDefect  = regexp.MustCompile(`(?i)Elements in grown defect list:\s*(\d+)`)
	reSASMfg     = regexp.MustCompile(`(?i)Manufactured in week\s+(\d+)\s+of year\s+(\d+)`)
	rePHYInvalid = regexp.MustCompile(`(?i)Invalid DWORD count = (\d+)`)
	rePHYDisp    = regexp.MustCompile(`(?i)Running disparity error count = (\d+)`)
	rePHYLoss    = regexp.MustCompile(`(?i)Loss of DWORD synchronization count = (\d+)`)
	rePHYReset   = regexp.MustCompile(`(?i)Phy reset problem count = (\d+)`)
	reSCSINonMed = regexp.MustCompile(`(?i)Non-medium error count:\s*(\d+)`)
	reTempRange  = regexp.MustCompile(`(?i)Min/Max\s+(\d+)/(\d+)`)
	reHealth     = regexp.MustCompile(`(?i)SMART overall-health self-assessment test result:\s*(\w+)`)
	reHealthSAS  = regexp.MustCompile(`(?i)SMART Health Status:\s*(\w+)`)
	reTransport  = regexp.MustCompile(`(?i)Transport protocol:\s*([^\r\n]+)`)
)

// parseSMART 解析 smartctl 输出，兼容 SATA 属性表与 SAS 文本两种格式。
func parseSMART(text string) *SmartInfo {
	info := &SmartInfo{}
	if m := reRotation.FindStringSubmatch(text); m != nil {
		info.Rotation = intPtr(atoi(m[1]))
	} else if strings.Contains(strings.ToLower(text), "solid state device") {
		info.Rotation = intPtr(0)
	}
	if m := reHealth.FindStringSubmatch(text); m != nil {
		info.Health = strings.ToUpper(m[1])
	} else if m := reHealthSAS.FindStringSubmatch(text); m != nil {
		info.Health = strings.ToUpper(m[1])
	}
	if m := reTransport.FindStringSubmatch(text); m != nil {
		info.IsSAS = strings.Contains(strings.ToUpper(m[1]), "SAS")
	}
	if m := reSASPower.FindStringSubmatch(text); m != nil {
		info.PowerOnHours = intPtr(atoi(m[1])) // 小时
	}
	if m := reSASStart.FindStringSubmatch(text); m != nil {
		info.StartStops = intPtr(atoi(m[1]))
		// SCSI 没有单独的"通电次数"，start-stop cycles 就是主轴上电次数
		info.PowerCycles = intPtr(atoi(m[1]))
	}
	if m := reSASLoad.FindStringSubmatch(text); m != nil {
		info.LoadCycles = intPtr(atoi(m[1]))
	}
	// SAS 没有 ATA 的 Reallocated_Sector_Ct，用 grown defect list 对应
	if m := reSASDefect.FindStringSubmatch(text); m != nil {
		info.Reallocated = intPtr(atoi(m[1]))
	}
	if m := reSASMfg.FindStringSubmatch(text); m != nil {
		info.Manufactured = m[2] + " 年第 " + m[1] + " 周"
	}

	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 10 {
			continue
		}
		id, err := strconv.Atoi(fields[0])
		if err != nil {
			continue
		}
		raw := strings.Join(fields[9:], " ")
		switch id {
		case 5:
			info.Reallocated = intPtr(atoi(raw))
		case 9:
			info.PowerOnHours = intPtr(atoi(raw))
		case 12:
			info.PowerCycles = intPtr(atoi(raw))
		case 4:
			info.StartStops = intPtr(atoi(raw))
		case 193:
			info.LoadCycles = intPtr(atoi(raw))
		case 190, 194:
			if info.TempMin == nil {
				if m := reTempRange.FindStringSubmatch(raw); m != nil {
					info.TempMin = intPtr(atoi(m[1]))
					info.TempMax = intPtr(atoi(m[2]))
				}
			}
		case 197:
			info.Pending = intPtr(atoi(raw))
		case 198:
			info.Uncorrect = intPtr(atoi(raw))
		case 199:
			info.UDMACRC = intPtr(atoi(raw))
		}
	}
	// SAS 专有：PHY 链路错误（≈SATA 的 CRC）+ SCSI 错误计数
	info.PHYInvalid = maxMatch(text, rePHYInvalid)
	info.PHYDisparity = maxMatch(text, rePHYDisp)
	info.PHYLossSync = maxMatch(text, rePHYLoss)
	info.PHYReset = maxMatch(text, rePHYReset)
	if m := reSCSINonMed.FindStringSubmatch(text); m != nil {
		info.SCSINonMed = intPtr(atoi(m[1]))
	}
	var uncorr int
	for _, line := range strings.Split(text, "\n") {
		t := strings.TrimSpace(line)
		if !(strings.HasPrefix(t, "read:") || strings.HasPrefix(t, "write:")) {
			continue
		}
		f := strings.Fields(t)
		if len(f) >= 2 {
			uncorr += atoi(f[len(f)-1])
		}
	}
	info.SCSIUncorr = intPtr(uncorr)

	if strings.HasPrefix(info.Health, "FAIL") {
		info.Health = "FAILED"
	}
	return info
}

// maxMatch 多个 PHY 段里取最大值（一个盘可能有多个 phy）
func maxMatch(text string, re *regexp.Regexp) *int {
	ms := re.FindAllStringSubmatch(text, -1)
	if len(ms) == 0 {
		return nil
	}
	best := 0
	for _, m := range ms {
		if v := atoi(m[1]); v > best {
			best = v
		}
	}
	return intPtr(best)
}

func atoi(s string) int {
	n, _ := strconv.Atoi(strings.TrimSpace(s))
	return n
}

func intPtr(n int) *int { return &n }
