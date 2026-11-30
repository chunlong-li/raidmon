// events.go —— 解析 StorCLI 的事件日志文本（该子命令不支持 JSON 输出）。
package main

import (
	"strconv"
	"strings"
	"time"
)

type Event struct {
	Seq         int    `json:"seq"`
	SeqHex      string `json:"seqHex"`
	TimeRaw     string `json:"timeRaw"`
	Time        string `json:"time"`        // 规范化后的 "2006-01-02 15:04:05"，解析失败时为空
	SinceReboot int    `json:"sinceReboot"` // 开机后秒数（部分事件带）
	Code        string `json:"code"`
	Class       int    `json:"class"`
	Locale      string `json:"locale"`
	Desc        string `json:"desc"`
	DescCN      string `json:"descCn"` // 中文翻译，识别不了为空
	Data        string `json:"data"`
	Level       string `json:"level"`           // fatal / crit / warn / info
	LevelCN     string `json:"levelCn"`         // 严重 / 错误 / 警告 / 提示
	Progress    bool   `json:"progress"`        // 巡检、一致性校验进度类，量很大
	Count       int    `json:"count,omitempty"` // 折叠后代表多少条（10 分钟窗口内）
}

type EventInfo struct {
	Newest   int `json:"newest"`
	Oldest   int `json:"oldest"`
	Clear    int `json:"clear"`
	Shutdown int `json:"shutdown"`
	Reboot   int `json:"reboot"`
}

// ParseEvents 解析 `storcli /cx show events` 的文本输出。
//
// 单条格式：
//
//	seqNum: 0x0000ed47
//	Time: Sun Nov 15 19:47:21 2026
//
//	Code: 0x0000002a
//	Class: 0
//	Locale: 0x20
//	Event Description: Shutdown command received from host
//	Event Data:
//	===========
//	None
func ParseEvents(text string) []Event {
	var (
		out     []Event
		cur     *Event
		inData  bool
		haveAny bool
	)
	flush := func() {
		if cur != nil && (cur.Seq > 0 || cur.Desc != "") {
			cur.DescCN = TranslateEvent(cur.Desc)
			cur.Level, cur.LevelCN = classifyEvent(cur.Desc)
			cur.Progress = strings.Contains(strings.ToLower(cur.Desc), "progress")
			cur.Data = strings.TrimSpace(cur.Data)
			out = append(out, *cur)
		}
		cur = nil
		inData = false
	}

	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimRight(raw, "\r")
		trimmed := strings.TrimSpace(line)

		// 日志正文结束的标志
		if strings.HasPrefix(trimmed, "CLI Version") || strings.HasPrefix(trimmed, "Controller Properties") ||
			strings.HasPrefix(trimmed, "Ctrl Status") || strings.HasPrefix(trimmed, "Events = ") {
			if haveAny {
				flush()
				haveAny = false
			}
			continue
		}

		if strings.HasPrefix(trimmed, "seqNum:") {
			flush()
			haveAny = true
			cur = &Event{SeqHex: strings.TrimSpace(strings.TrimPrefix(trimmed, "seqNum:"))}
			cur.Seq = parseInt(cur.SeqHex)
			continue
		}
		if cur == nil {
			continue
		}

		switch {
		case strings.HasPrefix(trimmed, "Time:"):
			cur.TimeRaw = strings.TrimSpace(strings.TrimPrefix(trimmed, "Time:"))
			cur.Time = normEventTime(cur.TimeRaw)
			inData = false
		case strings.HasPrefix(trimmed, "Seconds since last reboot:"):
			cur.SinceReboot = parseInt(strings.TrimSpace(strings.TrimPrefix(trimmed, "Seconds since last reboot:")))
			inData = false
		case strings.HasPrefix(trimmed, "Code:"):
			cur.Code = strings.TrimSpace(strings.TrimPrefix(trimmed, "Code:"))
			inData = false
		case strings.HasPrefix(trimmed, "Class:"):
			cur.Class = parseInt(strings.TrimSpace(strings.TrimPrefix(trimmed, "Class:")))
			inData = false
		case strings.HasPrefix(trimmed, "Locale:"):
			cur.Locale = strings.TrimSpace(strings.TrimPrefix(trimmed, "Locale:"))
			inData = false
		case strings.HasPrefix(trimmed, "Event Description:"):
			cur.Desc = strings.TrimSpace(strings.TrimPrefix(trimmed, "Event Description:"))
			inData = false
		case strings.HasPrefix(trimmed, "Event Data:"):
			inData = true
		case inData:
			if strings.HasPrefix(trimmed, "===") {
				continue
			}
			if trimmed == "" {
				continue
			}
			if cur.Data != "" {
				cur.Data += "\n"
			}
			cur.Data += trimmed
		}
	}
	flush()
	return out
}

// ParseEventInfo 解析 `storcli /cx show eventloginfo`。
func ParseEventInfo(text string) EventInfo {
	var info EventInfo
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		kv := strings.SplitN(line, "=", 2)
		if len(kv) != 2 {
			continue
		}
		k, v := strings.TrimSpace(kv[0]), strings.TrimSpace(kv[1])
		n := parseInt(v)
		switch k {
		case "Newest Sequence Number":
			info.Newest = n
		case "Oldest Sequence Number":
			info.Oldest = n
		case "Clear Sequence Number":
			info.Clear = n
		case "Shutdown Sequence Number":
			info.Shutdown = n
		case "Reboot Sequence Number":
			info.Reboot = n
		}
	}
	return info
}

func parseInt(s string) int {
	s = strings.TrimSpace(s)
	base := 10
	if strings.HasPrefix(strings.ToLower(s), "0x") {
		base = 0
	}
	n, err := strconv.ParseInt(s, base, 64)
	if err != nil {
		return 0
	}
	return int(n)
}

// normEventTime 把 "Sun Nov 15 19:47:21 2026" 规范化成 "2026-11-15 19:47:21"。
func normEventTime(s string) string {
	s = strings.TrimSpace(s)
	layouts := []string{
		"Mon Jan 2 15:04:05 2006",
		"Mon Jan _2 15:04:05 2006",
		"Mon Jan 02 15:04:05 2006",
		"01/02/2006 15:04:05",
		"2006/01/02 15:04:05",
	}
	for _, l := range layouts {
		if t, err := time.Parse(l, s); err == nil {
			return t.Format("2006-01-02 15:04:05")
		}
	}
	return ""
}

// classifyEvent 按事件描述做严重级别判定（启发式，仅用于界面着色/筛选）。
// storcli 的事件文本不带严重级别字段，这里按「越具体的规则越靠前」的
// 顺序匹配关键字，规则来自实机事件描述清单。
func classifyEvent(desc string) (level, cn string) {
	d := strings.ToLower(strings.TrimSpace(desc))

	type rule struct {
		sub string
		lvl string
	}
	rules := []rule{
		// 控制器级严重故障
		{"fatal", "fatal"}, {"unrecoverable", "fatal"}, {"not responding", "fatal"},
		{"panic", "fatal"}, {"double fault", "fatal"}, {"sdram", "fatal"},

		// 明确的磁盘/阵列故障
		{"failed", "crit"}, {"failure", "crit"}, {"is offline", "crit"},
		{"media error", "crit"}, {"uncorrectable", "crit"}, {"bad block", "crit"},
		{"removed", "crit"}, {"missing", "crit"}, {"dead", "crit"},
		{"bbu disabled", "crit"}, {"enter safe mode", "crit"},

		// 例行/提示类（先于 warning 词根判断，避免误报）
		{"consistency check progress", "info"},
		{"patrol read progress", "info"},
		{"inserted:", "info"},
		{"enclosure (ses) discovered", "info"},
		{"enclosure pd", "info"},
		{"battery present", "info"},
		{"battery charge complete", "info"},
		{"battery temperature is normal", "info"},
		{"battery relearn completed", "info"},
		{"battery relearn will start", "info"},
		{"battery relearn pending", "info"},
		{"battery relearn in progress", "info"},
		{"battery relearn started", "info"},
		{"bbu enabled", "info"},
		{"package version", "info"},
		{"firmware version", "info"},
		{"firmware initialization started", "info"},
		{"board revision", "info"},
		{"host driver is loaded", "info"},
		{"shutdown command received", "info"},
		{"time established as", "info"},
		{"patrol read started", "info"},
		{"patrol read complete", "info"},
		{"patrol read resumed", "info"},
		{"consistency check started on an inconsistent", "info"},
		{"consistency check started", "info"},
		{"consistency check done", "info"},
		{"consistency check resumed", "info"},
		{"initialization complete", "info"},
		{"fast initialization started", "info"},
		{"created vd", "info"},
		{"is now optimal", "info"},
		{"state change on pd", "info"},
		{"controller requests a host bus rescan", "info"},
		{"alarm disabled by user", "info"},
		{"alarm enabled by user", "info"},
		{"event log cleared", "info"},
		{"foreign configuration auto-import did not import", "info"},
		{"cache data recovered successfully", "info"},
		{"foreign configuration detected", "warn"},
		{"controller hot plug detected", "warn"},
		{"battery temperature is high", "warn"},
		{"battery is discharging", "warn"},
		{"battery started charging", "warn"},
		{"policy change", "info"},
		{"controller properties changed", "info"},
		{"configuration cleared", "warn"},
		{"factory defaults restored", "warn"},
		{"foreign configuration cleared", "warn"},
		{"consistency check aborted", "warn"},
		{"consistency check suspended", "warn"},
		{"consistency check found inconsistent parity", "warn"},
		{"consistency check done with corrections", "warn"},
		{"consistency check inconsistency logging disabled", "warn"},
		{"patrol read aborted", "warn"},
		{"patrol read can't be started", "warn"},
		{"rebuild", "warn"},
		{"copyback", "warn"},
		{"predictive", "warn"},
		{"smart", "warn"},
		{"warning", "warn"},
		{"relearn", "warn"},
		{"degraded", "crit"},
		{"temperature", "warn"},
		{"timeout", "warn"},
		{"retry", "warn"},
		{"reset", "warn"},
	}
	for _, r := range rules {
		if strings.Contains(d, r.sub) {
			return r.lvl, levelCN(r.lvl)
		}
	}
	return "info", "提示"
}

func levelCN(level string) string {
	switch level {
	case "fatal":
		return "严重"
	case "crit":
		return "错误"
	case "warn":
		return "警告"
	}
	return "提示"
}

// importantEvent 重要事件不参与折叠（错误/严重一律全量显示）。
func importantEvent(e Event) bool {
	return e.Level == "fatal" || e.Level == "crit"
}

// dedupeEvents 按「同一描述 + 时间窗口」折叠刷屏事件：
// 同一类提示/警告在 window 内只保留最新一条，其余计数累加到 Count。
// 输入需为"新的在前"；重要事件（fatal/crit）原样保留。
func dedupeEvents(list []Event, window time.Duration) []Event {
	if window <= 0 {
		return list
	}
	out := make([]Event, 0, len(list))
	lastAt := map[string]time.Time{}
	idxOf := map[string]int{} // key -> out 里的下标，便于累加 Count

	for _, e := range list {
		if importantEvent(e) || e.Progress {
			out = append(out, e)
			continue
		}
		key := e.Desc
		t, ok := parseEventClock(e)
		if !ok {
			// 时间解析不了就不过滤，避免误吞
			out = append(out, e)
			continue
		}
		if prev, seen := lastAt[key]; seen && prev.Sub(t) < window {
			if i, has := idxOf[key]; has {
				out[i].Count++
			}
			continue
		}
		lastAt[key] = t
		e.Count = 1
		idxOf[key] = len(out)
		out = append(out, e)
	}
	return out
}

// parseEventClock 把事件时间解析成 time.Time（优先规范化后的 Time）。
func parseEventClock(e Event) (time.Time, bool) {
	if e.Time != "" {
		if t, err := time.Parse("2006-01-02 15:04:05", e.Time); err == nil {
			return t, true
		}
	}
	if e.TimeRaw != "" {
		if s := normEventTime(e.TimeRaw); s != "" {
			if t, err := time.Parse("2006-01-02 15:04:05", s); err == nil {
				return t, true
			}
		}
	}
	return time.Time{}, false
}
