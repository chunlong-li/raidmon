package main

import "testing"

func TestTranslateEvent(t *testing.T) {
	cases := []struct{ en, want string }{
		{"Consistency Check progress on VD 00/0 is 1.99%(645s)", "一致性校验进行中：VD 00/0，完成 1.99%（已用 645 秒）"},
		{"Inserted: PD 0(e0/s0)", "插入物理盘 0（e0/s0）"},
		{"Inserted: PD 0(e0/s0) Info: enclPd=0, scsiType=0, portMap=0, sasAddr=5000c500a1b2c3d4,0",
			"插入物理盘 0（e0/s0）"},
		{"Inserted: PD 0(c Port 0 - 3/p0) Info: enclPd=0, scsiType=d, portMap=0, sasAddr=5000c500a1b2c3d4,0",
			"插入物理盘 0（c Port 0 - 3/p0）"},
		{"Patrol Read aborted on PD 0(e0/s0)", "巡检在读盘 0（e0/s0）上中止"},
		{"Patrol Read started", "巡检开始"},
		{"Battery relearn will start in 1 day", "电池学习将在 1 天后开始"},
		{"Battery relearn will start in 5 hours", "电池学习将在 5 小时后开始"},
		{"Time established as 11/29/2026 12:00:00; (8 seconds since power on)",
			"时间已设定为 11/29/2026 12:00:00（开机后 8 秒）"},
		{"State change on PD 16(e16x1/s1) from UNCONFIGURED_GOOD(0) to ONLINE(1)",
			"物理盘 16（e16x1/s1）状态变化：UNCONFIGURED_GOOD → ONLINE"},
		{"Consistency Check done with corrections on VD 00/0, (corrections=797)",
			"一致性校验完成并修正 797 处：VD 00/0"},
		{"Consistency Check found inconsistent parity on VD 00/0 at strip 6e1a",
			"一致性校验发现校验数据不一致：VD 00/0，条带 6e1a"},
		{"Consistency Check (started) on VD 00/0", ""},
		{"Consistency Check started on VD 00/0", "一致性校验开始：VD 00/0"},
		{"Controller encountered a fatal error and was reset", "控制器发生致命错误并已复位"},
		{"BBU mode selected - id 5, DRT 48 hrs, SL 1years, MaxTemp 55C,  no transparent learn",
			"电池模式选择：id 5，掉电保持 48 小时，设计寿命 1 年，最高温度 55℃（非透明学习）"},
		{"Foreign Configuration Detected", "检测到外部配置（Foreign Configuration）"},
		{"VD 00/0 is now OPTIMAL", "VD 00/0 状态恢复正常（OPTIMAL）"},
		{"Firmware version 3.450.75-4319", "固件版本 3.450.75-4319"},
		{"Something never seen before", ""},
	}
	for _, c := range cases {
		if got := TranslateEvent(c.en); got != c.want {
			t.Errorf("\n输入: %s\n得到: %q\n期望: %q", c.en, got, c.want)
		}
	}
}
