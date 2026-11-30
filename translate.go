// translate.go —— 阵列卡事件日志中文化。
//
// MegaRAID 的事件描述是固件写死的英文，且带参数（VD 号、盘位、条带号等）。
// 这里用「有序规则表 + 正则捕获」翻译：先匹配到具体规则，再替换参数。
// 没匹配到的保持英文原文（界面上会原样展示，不会瞎编）。
package main

import (
	"regexp"
	"strconv"
	"strings"
)

type eventRule struct {
	re *regexp.Regexp
	cn string // 支持 $1 $2 捕获引用
}

// 英文动作词 / 时间单位 → 中文
var wordCN = map[string]string{
	"started": "开始", "done": "完成", "aborted": "中止", "suspended": "挂起",
	"resumed": "恢复", "complete": "完成", "completed": "完成", "failed": "失败",
	"enabled": "开启", "disabled": "关闭",
	"day": "天", "days": "天", "hour": "小时", "hours": "小时",
}

var eventRules = buildEventRules()

func buildEventRules() []eventRule {
	raw := []struct{ pat, cn string }{
		// ---- 一致性校验 / 巡检（日志量最大的两类）----
		{`^Consistency Check progress on VD (\d+/\d+) is ([\d.]+)%\((\d+)s\)$`,
			`一致性校验进行中：VD $1，完成 $2%（已用 $3 秒）`},
		{`^Consistency Check (started|done|aborted|suspended|resumed) on VD (\d+/\d+)$`,
			`一致性校验$1：VD $2`},
		{`^Consistency Check started on an inconsistent VD (\d+/\d+)$`,
			`在存在不一致的 VD $1 上开始一致性校验`},
		{`^Consistency Check done with corrections on VD (\d+/\d+), \(corrections=(\d+)\)$`,
			`一致性校验完成并修正 $2 处：VD $1`},
		{`^Consistency Check found inconsistent parity on VD (\d+/\d+) at strip (\w+)$`,
			`一致性校验发现校验数据不一致：VD $1，条带 $2`},
		{`^Consistency Check inconsistency logging disabled on VD (\d+/\d+) \(too many inconsistencies\)$`,
			`不一致项过多，已停止记录：VD $1`},
		{`^Patrol Read (started|complete|resumed|aborted)$`, `巡检$1`},
		{`^Patrol Read aborted on PD (\d+)\((.*?)\)$`, `巡检在读盘 $1（$2）上中止`},
		{`^Patrol Read can't be started, as PDs are either not ONLINE, or are in a VD with an active process, or are in an excluded VD$`,
			`巡检无法启动：存在离线盘，或有 VD 正在执行其他任务，或 VD 已被排除`},

		// ---- 物理盘插拔 / 状态 ----
		{`^Inserted: PD (\d+)\((.*?)\)(?: Info: .*)?$`, `插入物理盘 $1（$2）`},
		{`^Removed: PD (\d+)\((.*?)\)$`, `移除物理盘 $1（$2）`},
		{`^Inserted: Encl PD (\d+)$`, `插入背板物理盘 $1`},
		{`^State change on PD (\d+)\((.*?)\) from (\w+)\((\d+)\) to (\w+)\((\d+)\)$`,
			`物理盘 $1（$2）状态变化：$3 → $5`},
		{`^PD (\S+) failed$`, `物理盘 $1 故障`},
		{`^Predictive failure on PD (\S+)$`, `物理盘 $1 上报预测故障`},
		{`^Media Error on PD (\S+)$`, `物理盘 $1 出现介质错误`},
		{`^Uncorrectable medium error on PD (\S+)$`, `物理盘 $1 出现不可纠正介质错误`},
		{`^Rebuild started on PD (\S+)$`, `开始重建：$1`},
		{`^Rebuild completed on PD (\S+)$`, `重建完成：$1`},
		{`^Rebuild progress on PD (\S+) is ([\d.]+)%\((\d+)s\)$`, `重建进度：$1 完成 $2%`},
		{`^Copyback started on PD (\S+)$`, `开始回拷：$1`},
		{`^Copyback completed on PD (\S+)$`, `回拷完成：$1`},

		// ---- 背板 / 机框 ----
		{`^Enclosure \(SES\) discovered on PD (\d+)\(c (.*?)\)$`, `在物理盘 $1（$2）上发现 SES 背板`},
		{`^Enclosure PD (\d+)\(c (.*?)\) communication restored$`, `背板物理盘 $1（$2）通信恢复`},
		{`^Enclosure PD (\d+)\(c (.*?)\) is not responding$`, `背板物理盘 $1（$2）无响应`},

		// ---- 电池 / 掉电保护 ----
		{`^Battery Present$`, `检测到电池（BBU）`},
		{`^Battery started charging$`, `电池开始充电`},
		{`^Battery charge complete$`, `电池充电完成`},
		{`^Battery is discharging$`, `电池正在放电`},
		{`^Battery temperature is normal$`, `电池温度正常`},
		{`^Battery temperature is high$`, `电池温度偏高`},
		{`^Battery properties changed$`, `电池属性变更`},
		{`^Battery relearn started$`, `电池学习周期开始`},
		{`^Battery relearn in progress$`, `电池学习进行中`},
		{`^Battery relearn completed$`, `电池学习周期完成`},
		{`^Battery relearn pending: Battery is under charge$`, `电池学习等待中：电池正在充电`},
		{`^Battery relearn will start in (\d+) (day|days|hour|hours)$`, `电池学习将在 $1 $2后开始`},
		{`^BBU disabled; changing WB virtual disks to WT, Forced WB VDs are not affected$`,
			`电池被禁用：写回（WB）改为直写（WT），强制写回的 VD 不受影响`},
		{`^BBU enabled; changing WT virtual disks to WB$`, `电池已启用：直写（WT）改回写回（WB）`},
		{`^BBU mode selected - id (\d+), DRT (\d+) hrs, SL (\d+)years, MaxTemp (\d+)C, +no transparent learn$`,
			`电池模式选择：id $1，掉电保持 $2 小时，设计寿命 $3 年，最高温度 $4℃（非透明学习）`},

		// ---- 控制器 / 固件 ----
		{`^Controller encountered a fatal error and was reset$`, `控制器发生致命错误并已复位`},
		{`^Controller Hot Plug detected$`, `检测到控制器热插拔`},
		{`^Controller requests a host bus rescan$`, `控制器请求主机重新扫描总线`},
		{`^Controller properties changed$`, `控制器属性变更`},
		{`^Firmware initialization started \(PCI ID (.*?)\)$`, `固件初始化开始（PCI ID $1）`},
		{`^Firmware version ([\w.\-]+)$`, `固件版本 $1`},
		{`^Package version ([\w.\-]+)$`, `固件包版本 $1`},
		{`^Board Revision (\w+)$`, `板卡版本 $1`},
		{`^Host driver is loaded and operational$`, `主机驱动已加载并正常工作`},
		{`^Time established as (.*?); \((.*?) seconds since power on\)$`, `时间已设定为 $1（开机后 $2 秒）`},
		{`^Shutdown command received from host$`, `收到主机下发的关机命令`},
		{`^Event log cleared$`, `事件日志已清空`},
		{`^Alarm enabled by user$`, `用户开启了声光报警`},
		{`^Alarm disabled by user$`, `用户关闭了声光报警`},
		{`^Configuration cleared$`, `配置已清除`},
		{`^Factory defaults restored$`, `已恢复出厂默认设置`},

		// ---- 外部配置（Foreign）----
		{`^Foreign Configuration Detected$`, `检测到外部配置（Foreign Configuration）`},
		{`^Foreign Configuration Cleared$`, `外部配置已清除`},
		{`^Foreign configuration auto-import did not import any drives$`, `外部配置自动导入未导入任何硬盘`},

		// ---- 虚拟磁盘 ----
		{`^Created VD (\d+/\d+)$`, `创建虚拟磁盘 VD $1`},
		{`^VD (\d+/\d+) is now OPTIMAL$`, `VD $1 状态恢复正常（OPTIMAL）`},
		{`^VD (\d+/\d+) is available$`, `VD $1 已可用`},
		{`^Initialization complete on VD (\d+/\d+)$`, `VD $1 初始化完成`},
		{`^Fast initialization started on VD (\d+/\d+)$`, `VD $1 开始快速初始化`},
		{`^Policy change on VD (\d+/\d+) to \[(.*?)\] from \[(.*?)\]$`, `VD $1 策略变更：$2（原 $3）`},
		{`^Cache data recovered successfully$`, `缓存数据已成功恢复`},
	}

	out := make([]eventRule, 0, len(raw))
	for _, r := range raw {
		out = append(out, eventRule{re: regexp.MustCompile(r.pat), cn: r.cn})
	}
	return out
}

// TranslateEvent 把英文事件描述翻成中文；无法识别时返回空字符串。
func TranslateEvent(desc string) string {
	d := strings.TrimSpace(desc)
	if d == "" {
		return ""
	}
	for _, r := range eventRules {
		m := r.re.FindStringSubmatch(d)
		if m == nil {
			continue
		}
		out := r.cn
		// 捕获值可能还是英文动作词 / 时间单位，再翻一道
		for i := len(m) - 1; i >= 1; i-- {
			val := m[i]
			if cn, ok := wordCN[strings.ToLower(strings.TrimSpace(val))]; ok {
				val = cn
			}
			out = strings.ReplaceAll(out, "$"+strconv.Itoa(i), val)
		}
		return out
	}
	return ""
}
