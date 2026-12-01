// config.go —— 运行配置（告警通道 + 更新源）的读写与脱敏。
//
// 持久化在数据目录（默认 /data/config.json），设置页保存后立即热生效；
// 环境变量只在「文件里没写」时作为兜底，避免 compose 里的环境变量把网页上的设置盖掉。
package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

type UpdateConfig struct {
	URL     string `json:"url"`     // latest.json 地址（空 = 不检查更新）
	Channel string `json:"channel"` // stable | beta
}

type MaintenanceConfig struct {
	Enabled bool `json:"enabled"` // 维护模式：写操作总开关，默认关
}

// SchedJob 定时任务配置。
type SchedJob struct {
	Enabled bool   `json:"enabled"`
	At      string `json:"at"`      // "HH:MM"
	Weekday int    `json:"weekday"` // 0=周日 … 6=周六（仅周任务用）
}

// SchedConfig 定时任务。
type SchedConfig struct {
	DailyCC SchedJob `json:"dailyCC"` // 每天自动跑一致性校验
	Weekly  SchedJob `json:"weekly"`  // 每周推送健康摘要
}

// AuthConfig 面板登录（HTTP Basic）。默认关闭。
type AuthConfig struct {
	Enabled bool   `json:"enabled"`
	User    string `json:"user"`
	Salt    string `json:"salt"`
	Hash    string `json:"hash"` // sha256(salt+password) 迭代后的十六进制
}

// PollConfig 采样策略：页面打开时一个间隔，没人看但开了告警推送时另一个间隔；
// 两者都不满足（没人看、也没开推送）时完全不采集。
type PollConfig struct {
	PageSeconds    int `json:"pageSeconds"`    // 页面打开时的刷新间隔（秒，默认 60）
	NotifySeconds  int `json:"notifySeconds"`  // 无页面但启用了告警推送时的间隔（秒，默认 600）
	HistoryMinutes int `json:"historyMinutes"` // 历史曲线采样间隔（分钟，默认 5）
}

type AppConfig struct {
	Notify      NotifyConfig      `json:"notify"`
	Update      UpdateConfig      `json:"update"`
	Maintenance MaintenanceConfig `json:"maintenance"`
	Poll        PollConfig        `json:"poll"`
	Auth        AuthConfig        `json:"auth"`
	Sched       SchedConfig       `json:"sched"`
}

// defaultConfig 给所有字段一个可用的默认值。
func defaultConfig() AppConfig {
	return AppConfig{
		Notify: NotifyConfig{
			MinLevel:        "warn",
			CooldownMinutes: 360,
			OnRecovery:      true,
			OnNewFatalEvent: true,
			Email:           EmailConf{Port: 465},
		},
		Update: UpdateConfig{Channel: "stable"},
		Poll:   PollConfig{PageSeconds: 60, NotifySeconds: 600, HistoryMinutes: 5},
		Auth:   AuthConfig{},
		Sched: SchedConfig{
			DailyCC: SchedJob{Enabled: false, At: "03:30"},
			Weekly:  SchedJob{Enabled: false, At: "09:00", Weekday: 1},
		},
	}
}

// LoadConfig 读配置；文件不存在时返回默认值。兼容早期的 notify.json 扁平格式。
func LoadConfig(path string) AppConfig {
	cfg := defaultConfig()
	if b, err := os.ReadFile(path); err == nil {
		trimmed := strings.TrimSpace(string(b))
		if strings.HasPrefix(trimmed, "{") {
			// 新格式 {notify:{},update:{}}
			var probe map[string]json.RawMessage
			if json.Unmarshal(b, &probe) == nil {
				if _, ok := probe["notify"]; ok {
					_ = json.Unmarshal(b, &cfg)
				} else {
					// 旧格式：整个文件就是 NotifyConfig
					_ = json.Unmarshal(b, &cfg.Notify)
				}
			}
		}
	}
	applyEnvDefaults(&cfg)
	normalizeConfig(&cfg)
	return cfg
}

// applyEnvDefaults 只填空字段，不覆盖文件里的值。
func applyEnvDefaults(cfg *AppConfig) {
	setIfEmpty := func(p *string, env string) {
		if *p == "" {
			*p = os.Getenv(env)
		}
	}
	setIfEmpty(&cfg.Notify.PanelURL, "RAIDMON_PANEL_URL")
	setIfEmpty(&cfg.Notify.MinLevel, "RAIDMON_MIN_LEVEL")
	setIfEmpty(&cfg.Notify.Webhook.URL, "RAIDMON_WEBHOOK_URL")
	setIfEmpty(&cfg.Notify.Webhook.Kind, "RAIDMON_WEBHOOK_KIND")
	setIfEmpty(&cfg.Notify.ServerChan.Key, "RAIDMON_SERVERCHAN_KEY")
	setIfEmpty(&cfg.Notify.Email.Host, "RAIDMON_SMTP_HOST")
	setIfEmpty(&cfg.Notify.Email.User, "RAIDMON_SMTP_USER")
	setIfEmpty(&cfg.Notify.Email.Pass, "RAIDMON_SMTP_PASS")
	setIfEmpty(&cfg.Notify.Email.From, "RAIDMON_SMTP_FROM")
	setIfEmpty(&cfg.Update.URL, "RAIDMON_UPDATE_URL")
	setIfEmpty(&cfg.Update.Channel, "RAIDMON_UPDATE_CHANNEL")
	if cfg.Notify.Email.Port == 0 {
		if v := os.Getenv("RAIDMON_SMTP_PORT"); v != "" {
			cfg.Notify.Email.Port = atoi(v)
		}
	}
	if len(cfg.Notify.Email.To) == 0 {
		if v := os.Getenv("RAIDMON_SMTP_TO"); v != "" {
			cfg.Notify.Email.To = splitList(v)
		}
	}
}

func normalizeConfig(cfg *AppConfig) {
	if cfg.Poll.PageSeconds < 10 {
		cfg.Poll.PageSeconds = 60
	}
	if cfg.Poll.PageSeconds > 3600 {
		cfg.Poll.PageSeconds = 3600
	}
	if cfg.Poll.NotifySeconds < 30 {
		cfg.Poll.NotifySeconds = 600
	}
	if cfg.Poll.NotifySeconds > 7200 {
		cfg.Poll.NotifySeconds = 7200
	}
	if !validHHMM(cfg.Sched.DailyCC.At) {
		cfg.Sched.DailyCC.At = "03:30"
	}
	if !validHHMM(cfg.Sched.Weekly.At) {
		cfg.Sched.Weekly.At = "09:00"
	}
	if cfg.Sched.Weekly.Weekday < 0 || cfg.Sched.Weekly.Weekday > 6 {
		cfg.Sched.Weekly.Weekday = 1
	}
	if cfg.Poll.HistoryMinutes < 1 {
		cfg.Poll.HistoryMinutes = 5
	}
	if cfg.Poll.HistoryMinutes > 120 {
		cfg.Poll.HistoryMinutes = 120
	}
	if cfg.Notify.MinLevel != "crit" {
		cfg.Notify.MinLevel = "warn"
	}
	if cfg.Notify.CooldownMinutes <= 0 {
		cfg.Notify.CooldownMinutes = 360
	}
	if cfg.Notify.Email.Port == 0 {
		cfg.Notify.Email.Port = 465
	}
	cfg.Update.Channel = strings.ToLower(strings.TrimSpace(cfg.Update.Channel))
	if cfg.Update.Channel != "beta" {
		cfg.Update.Channel = "stable"
	}
	cfg.Update.URL = strings.TrimSpace(cfg.Update.URL)
	cfg.Notify.Webhook.URL = strings.TrimSpace(cfg.Notify.Webhook.URL)
	cfg.Notify.Webhook.Kind = strings.ToLower(strings.TrimSpace(cfg.Notify.Webhook.Kind))
	if cfg.Notify.Webhook.Kind == "" {
		cfg.Notify.Webhook.Kind = "wecom"
	}
}

// SaveConfig 原子写入配置文件（先写临时文件再 rename）。
func SaveConfig(path string, cfg AppConfig) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// masked 返回给前端看的配置：密码类字段打码。
func (n NotifyConfig) masked() NotifyConfig {
	if n.Email.Pass != "" {
		n.Email.Pass = "***"
	}
	if n.ServerChan.Key != "" {
		n.ServerChan.Key = "***"
	}
	return n
}

func (c AppConfig) masked() AppConfig {
	out := c
	if out.Notify.Email.Pass != "" {
		out.Notify.Email.Pass = "***"
	}
	if out.Notify.ServerChan.Key != "" {
		out.Notify.ServerChan.Key = "***"
	}
	return out
}

// validate 校验设置页提交的内容；返回错误信息给前端。
func (c *AppConfig) validate() error {
	normalizeConfig(c)
	if u := c.Notify.Webhook.URL; u != "" {
		pu, err := url.Parse(u)
		if err != nil || (pu.Scheme != "http" && pu.Scheme != "https") || pu.Host == "" {
			return fmt.Errorf("机器人 Webhook 地址不是合法的 http(s) 链接")
		}
	}
	if u := c.Update.URL; u != "" {
		pu, err := url.Parse(u)
		if err != nil || (pu.Scheme != "http" && pu.Scheme != "https") || pu.Host == "" {
			return fmt.Errorf("更新源地址不是合法的 http(s) 链接")
		}
	}
	if len(c.Notify.Email.To) > 0 || c.Notify.Email.Host != "" {
		if c.Notify.Email.Host == "" {
			return fmt.Errorf("填了收件人就必须填 SMTP 服务器")
		}
		if len(c.Notify.Email.To) == 0 {
			return fmt.Errorf("填了 SMTP 服务器就必须填收件人")
		}
		for _, to := range c.Notify.Email.To {
			if !strings.Contains(to, "@") {
				return fmt.Errorf("收件人地址不合法：%s", to)
			}
		}
	}
	if c.Notify.CooldownMinutes < 5 {
		return fmt.Errorf("冷却时间至少 5 分钟")
	}
	return nil
}

// mergeMasked 处理「密码字段没改」的情况：前端回传 *** 表示沿用旧值。
func mergeMasked(old, in *AppConfig) {
	if in.Notify.Email.Pass == "***" {
		in.Notify.Email.Pass = old.Notify.Email.Pass
	}
	if in.Notify.ServerChan.Key == "***" {
		in.Notify.ServerChan.Key = old.Notify.ServerChan.Key
	}
	if in.Notify.Email.Pass == "" {
		in.Notify.Email.Pass = old.Notify.Email.Pass
	}
}

// autoPanelURL 自动猜一个面板地址：优先本机 192.168 网段，其次 10.x、172.16-31。
// 端口取 -listen 里的端口。探测不到就返回空（消息里就不带链接）。
func autoPanelURL(listen string) string {
	port := "8899"
	if listen != "" {
		if _, p, err := net.SplitHostPort(listen); err == nil && p != "" {
			port = p
		}
	}
	ip := preferredLocalIP()
	if ip == "" {
		return ""
	}
	return "http://" + net.JoinHostPort(ip, port)
}

// preferredLocalIP 挑一个最像"局域网地址"的本机 IPv4，跳过容器/虚拟网卡。
func preferredLocalIP() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	best, bestScore := "", -1
	for _, ifi := range ifaces {
		if ifi.Flags&net.FlagUp == 0 || ifi.Flags&net.FlagLoopback != 0 {
			continue
		}
		name := ifi.Name
		if strings.HasPrefix(name, "br-") || strings.HasPrefix(name, "docker") ||
			strings.HasPrefix(name, "veth") || strings.HasPrefix(name, "virbr") ||
			strings.HasPrefix(name, "lo") {
			continue
		}
		addrs, err := ifi.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipnet, ok := a.(*net.IPNet)
			if !ok || ipnet.IP.To4() == nil {
				continue
			}
			ip := ipnet.IP.String()
			score := -1
			switch {
			case strings.HasPrefix(ip, "192.168."):
				score = 3
			case strings.HasPrefix(ip, "10."):
				score = 2
			case strings.HasPrefix(ip, "172."):
				score = 1
			case strings.HasPrefix(ip, "169.254."):
				score = -1
			default:
				score = 0
			}
			if score > bestScore {
				best, bestScore = ip, score
			}
		}
	}
	return best
}

// notifyResult 单个通道的推送结果，用于「测试推送」按钮回显。
type notifyResult struct {
	Channel string `json:"channel"`
	OK      bool   `json:"ok"`
	Error   string `json:"error,omitempty"`
}

// validHHMM 校验 "HH:MM"。
func validHHMM(s string) bool {
	if len(s) != 5 || s[2] != ':' {
		return false
	}
	h, m := atoi(s[:2]), atoi(s[3:])
	return h >= 0 && h <= 23 && m >= 0 && m <= 59
}
