// notify.go —— 告警推送：企业微信/钉钉/飞书 Webhook、Server酱、SMTP 邮件。
//
// 推送逻辑：状态快照每次刷新后比对「当前告警集合」，
// 新增告警 / 级别升级 / 恢复 时各推一条，同一告警在冷却期内不重复推。
// 只读采集 + 单向推送，不回调修改阵列卡。
package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/smtp"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type WebhookConf struct {
	URL  string `json:"url"`
	Kind string `json:"kind"` // wecom | dingtalk | feishu | generic
}

type ServerChanConf struct {
	Key string `json:"key"`
}

type EmailConf struct {
	Host string   `json:"host"`
	Port int      `json:"port"`
	User string   `json:"user"`
	Pass string   `json:"pass"`
	From string   `json:"from"`
	To   []string `json:"to"`
}

type NotifyConfig struct {
	PanelURL        string         `json:"panelUrl"`
	MinLevel        string         `json:"minLevel"`        // warn(默认) | crit
	CooldownMinutes int            `json:"cooldownMinutes"` // 同一告警重复提醒间隔，默认 360
	OnRecovery      bool           `json:"onRecovery"`
	OnNewFatalEvent bool           `json:"onNewFatalEvent"`
	Webhook         WebhookConf    `json:"webhook"`
	ServerChan      ServerChanConf `json:"serverchan"`
	Email           EmailConf      `json:"email"`
}

func (c NotifyConfig) enabled() bool {
	return (c.Webhook.URL != "" || c.ServerChan.Key != "" || (c.Email.Host != "" && len(c.Email.To) > 0))
}

// channels 返回已配置的通道名，用于界面展示。
func (c NotifyConfig) channels() []string {
	out := []string{}
	if c.Webhook.URL != "" {
		k := c.Webhook.Kind
		if k == "" {
			k = "webhook"
		}
		out = append(out, k)
	}
	if c.ServerChan.Key != "" {
		out = append(out, "serverchan")
	}
	if c.Email.Host != "" && len(c.Email.To) > 0 {
		out = append(out, "email")
	}
	return out
}

// loadNotifyConfig 读 JSON 配置，并用环境变量覆盖（方便 compose 直配）。
func loadNotifyConfig(path string) NotifyConfig {
	cfg := NotifyConfig{MinLevel: "warn", CooldownMinutes: 360, OnRecovery: true, OnNewFatalEvent: true}
	if path != "" {
		if b, err := os.ReadFile(path); err == nil {
			if err := json.Unmarshal(b, &cfg); err != nil {
				log.Printf("告警配置解析失败(%s): %v", path, err)
			}
		} else if !os.IsNotExist(err) {
			log.Printf("读告警配置失败(%s): %v", path, err)
		}
	}
	// 环境变量覆盖
	env := func(k string, dst *string) {
		if v := os.Getenv(k); v != "" {
			*dst = v
		}
	}
	env("RAIDMON_PANEL_URL", &cfg.PanelURL)
	env("RAIDMON_MIN_LEVEL", &cfg.MinLevel)
	env("RAIDMON_WEBHOOK_URL", &cfg.Webhook.URL)
	env("RAIDMON_WEBHOOK_KIND", &cfg.Webhook.Kind)
	env("RAIDMON_SERVERCHAN_KEY", &cfg.ServerChan.Key)
	env("RAIDMON_SMTP_HOST", &cfg.Email.Host)
	env("RAIDMON_SMTP_USER", &cfg.Email.User)
	env("RAIDMON_SMTP_PASS", &cfg.Email.Pass)
	env("RAIDMON_SMTP_FROM", &cfg.Email.From)
	if v := os.Getenv("RAIDMON_SMTP_PORT"); v != "" {
		cfg.Email.Port = atoi(v)
	}
	if v := os.Getenv("RAIDMON_SMTP_TO"); v != "" {
		cfg.Email.To = splitList(v)
	}
	if cfg.MinLevel == "" {
		cfg.MinLevel = "warn"
	}
	if cfg.CooldownMinutes <= 0 {
		cfg.CooldownMinutes = 360
	}
	if cfg.Email.Port == 0 {
		cfg.Email.Port = 465
	}
	return cfg
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ';' || r == ' ' }) {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// ---------------------------------------------------------------- 状态机

type alertState struct {
	level    string
	text     string
	where    string
	since    time.Time
	lastSent time.Time
}

type Notifier struct {
	cfg NotifyConfig
	log func(string, ...any)

	// panelFn 运行时解析面板地址（设置 > 最近访问的地址 > 自动探测）
	panelFn func() string

	mu       sync.Mutex
	active   map[string]*alertState
	lastSent map[string]time.Time
	lastSeq  int
	primed   bool

	http *http.Client
}

// SetPanelResolver 注入面板地址解析函数（推送消息里的链接用）。
func (n *Notifier) SetPanelResolver(fn func() string) {
	if n != nil {
		n.panelFn = fn
	}
}

func (n *Notifier) panelURL() string {
	if n.panelFn != nil {
		if u := n.panelFn(); u != "" {
			return u
		}
	}
	return n.cfg.PanelURL
}

func NewNotifier(cfg NotifyConfig) *Notifier {
	return &Notifier{
		cfg:      cfg,
		log:      log.Printf,
		active:   map[string]*alertState{},
		lastSent: map[string]time.Time{},
		http:     &http.Client{Timeout: 12 * time.Second},
	}
}

func (n *Notifier) Config() NotifyConfig { return n.cfg }

// Evaluate 在每次快照刷新后调用：比对告警集合，必要时推送。
//
// 推送时机：新增告警、级别升级、告警恢复、出现新的 fatal 事件。
// 同一告警在冷却期内反复抖动不会重复推送。
func (n *Notifier) Evaluate(ctx context.Context, snap *Snapshot) {
	if n == nil || !n.cfg.enabled() {
		return
	}
	cooldown := time.Duration(n.cfg.CooldownMinutes) * time.Minute
	now := time.Now()

	n.mu.Lock()

	cur := map[string]Issue{}
	for _, is := range snap.Health.Issues {
		if is.Level == "info" || is.Code == "" {
			continue
		}
		cur[is.Code+"|"+is.Where] = is
	}

	var fire []Issue
	var recovered []string

	for k, is := range cur {
		st, known := n.active[k]
		switch {
		case !known:
			// 首次启动只建立基线，不推送历史告警
			if n.primed && rank(is.Level) >= rank(n.cfg.MinLevel) {
				if last, ok := n.lastSent[k]; !ok || now.Sub(last) > cooldown {
					fire = append(fire, is)
				}
			}
			n.active[k] = &alertState{level: is.Level, text: is.Text, where: is.Where, since: now}
		default:
			// 级别升高要推；恢复后再次出现由 lastSent 冷却控制
			if rank(is.Level) > rank(st.level) && rank(is.Level) >= rank(n.cfg.MinLevel) {
				fire = append(fire, is)
			}
			st.level, st.text = is.Level, is.Text
		}
	}
	var recoveredKeys []string
	for k, st := range n.active {
		if _, ok := cur[k]; !ok {
			if n.cfg.OnRecovery && n.primed {
				recovered = append(recovered, st.where+"："+st.text)
			}
			recoveredKeys = append(recoveredKeys, k)
			delete(n.active, k)
		}
	}

	// 新的 fatal 事件（按事件序号比较，避免重复）
	var fatalEvents []Event
	if n.cfg.OnNewFatalEvent && n.lastSeq > 0 && snap.EventInfo.Newest > n.lastSeq {
		for _, e := range snap.EventsRecent {
			if e.Seq > n.lastSeq && e.Level == "fatal" {
				fatalEvents = append(fatalEvents, e)
			}
		}
	}
	if snap.EventInfo.Newest > n.lastSeq {
		n.lastSeq = snap.EventInfo.Newest
	}
	n.primed = true

	for _, is := range fire {
		n.lastSent[is.Code+"|"+is.Where] = now
	}
	// 恢复也算一次通知，冷却期内再抖起来不重复推
	for _, k := range recoveredKeys {
		n.lastSent[k] = now
	}
	n.mu.Unlock()

	if len(fire) == 0 && len(recovered) == 0 && len(fatalEvents) == 0 {
		return
	}
	msg := composeAlert(snap, n.cfg, n.panelURL(), fire, recovered, fatalEvents)
	go n.Send(context.WithoutCancel(ctx), msg)
}

// ResetBaseline 用于「重新建立基线」（例如改了阈值后不想被旧告警刷屏）。
func (n *Notifier) ResetBaseline() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.active = map[string]*alertState{}
	n.primed = false
}

func composeAlert(snap *Snapshot, cfg NotifyConfig, panelURL string, newIssues []Issue, recovered []string, fatalEvents []Event) string {
	var b strings.Builder
	crit, warn := 0, 0
	for _, is := range snap.Health.Issues {
		switch is.Level {
		case "crit", "fatal":
			crit++
		case "warn":
			warn++
		}
	}
	head := "RAID 告警"
	if crit == 0 && warn == 0 {
		head = "RAID 恢复"
	} else if crit > 0 {
		head = "RAID 故障"
	}
	fmt.Fprintf(&b, "【%s】%s · %s\n", head, hostname(), snap.Controller.Model)
	fmt.Fprintf(&b, "时间：%s\n", snap.Generated.Format("2006-01-02 15:04:05"))
	fmt.Fprintf(&b, "阵列：%s  硬盘：%d 块  控制器温度：%d°C\n", vdSummary(snap), len(snap.PDs), snap.Controller.ROCTemp)

	if len(newIssues) > 0 {
		b.WriteString("\n本次新告警：\n")
		sort.Slice(newIssues, func(i, j int) bool { return rank(newIssues[i].Level) > rank(newIssues[j].Level) })
		for _, is := range newIssues {
			fmt.Fprintf(&b, "· [%s] %s：%s\n", levelTextCN(is.Level), is.Where, is.Text)
		}
	}
	if len(fatalEvents) > 0 {
		b.WriteString("\n新增严重事件：\n")
		for i, e := range fatalEvents {
			if i >= 5 {
				fmt.Fprintf(&b, "· 其余 %d 条见面板\n", len(fatalEvents)-5)
				break
			}
			fmt.Fprintf(&b, "· %s %s\n", e.Time, e.Desc)
		}
	}
	if len(recovered) > 0 {
		b.WriteString("\n已恢复：\n")
		for _, r := range recovered {
			fmt.Fprintf(&b, "· %s\n", r)
		}
	}
	if len(snap.Health.Issues) > 0 {
		shown := map[string]bool{}
		for _, is := range newIssues {
			shown[is.Code+"|"+is.Where] = true
		}
		b.WriteString("\n当前未处理：\n")
		i := 0
		for _, is := range snap.Health.Issues {
			if is.Level == "info" || shown[is.Code+"|"+is.Where] {
				continue
			}
			if i >= 8 {
				fmt.Fprintf(&b, "· 共 %d 项，其余见面板\n", len(snap.Health.Issues))
				break
			}
			fmt.Fprintf(&b, "· [%s] %s：%s\n", levelTextCN(is.Level), is.Where, is.Text)
			i++
		}
	}
	if panelURL != "" {
		fmt.Fprintf(&b, "\n面板：%s\n", panelURL)
	}
	return b.String()
}

func vdSummary(s *Snapshot) string {
	if len(s.VDs) == 0 {
		return "-"
	}
	v := s.VDs[0]
	return fmt.Sprintf("%s %s %s(%s)", v.ID, v.Type, v.Size, v.StateCN)
}

func hostname() string {
	if h, err := os.Hostname(); err == nil && h != "" {
		return h
	}
	return "raidmon"
}

// Send 异步把消息发到所有已配置通道。
func (n *Notifier) Send(ctx context.Context, msg string) {
	go func() {
		for _, r := range n.SendSync(ctx, msg) {
			if r.OK {
				n.log("%s 已推送：%s", r.Channel, firstLineOf(msg))
			} else {
				n.log("%s 推送失败：%s", r.Channel, r.Error)
			}
		}
	}()
}

// SendSync 同步推送并返回每个通道的结果（设置页「测试推送」用）。
func (n *Notifier) SendSync(ctx context.Context, msg string) []notifyResult {
	var (
		wg  sync.WaitGroup
		mu  sync.Mutex
		res []notifyResult
	)
	record := func(r notifyResult) {
		mu.Lock()
		res = append(res, r)
		mu.Unlock()
	}

	if n.cfg.Webhook.URL != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := n.sendWebhook(ctx, msg)
			r := notifyResult{Channel: "webhook(" + n.cfg.Webhook.Kind + ")", OK: err == nil}
			if err != nil {
				r.Error = err.Error()
			}
			record(r)
		}()
	}
	if n.cfg.ServerChan.Key != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := n.sendServerChan(ctx, msg)
			r := notifyResult{Channel: "serverchan", OK: err == nil}
			if err != nil {
				r.Error = err.Error()
			}
			record(r)
		}()
	}
	if n.cfg.Email.Host != "" && len(n.cfg.Email.To) > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := n.sendEmail(msg)
			r := notifyResult{Channel: "email", OK: err == nil}
			if err != nil {
				r.Error = err.Error()
			}
			record(r)
		}()
	}
	wg.Wait()
	if len(res) == 0 {
		res = []notifyResult{{Channel: "none", OK: false, Error: "没有配置任何推送通道"}}
	}
	return res
}

func firstLineOf(s string) string {
	if i := strings.IndexByte(s, '\n'); i > 0 {
		return s[:i]
	}
	return s
}

func (n *Notifier) postJSON(ctx context.Context, url string, payload any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := n.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

func (n *Notifier) sendWebhook(ctx context.Context, msg string) error {
	switch strings.ToLower(n.cfg.Webhook.Kind) {
	case "feishu", "lark":
		return n.postJSON(ctx, n.cfg.Webhook.URL, map[string]any{
			"msg_type": "text",
			"content":  map[string]string{"text": msg},
		})
	case "generic", "text":
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.cfg.Webhook.URL, strings.NewReader(msg))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "text/plain; charset=utf-8")
		resp, err := n.http.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			return fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		return nil
	default: // 企业微信 / 钉钉 都是 msgtype + text.content
		return n.postJSON(ctx, n.cfg.Webhook.URL, map[string]any{
			"msgtype": "text",
			"text":    map[string]string{"content": msg},
		})
	}
}

func (n *Notifier) sendServerChan(ctx context.Context, msg string) error {
	url := "https://sctapi.ftqq.com/" + n.cfg.ServerChan.Key + ".send"
	form := "title=" + urlEncode(firstLineOf(msg)) + "&desp=" + urlEncode(msg)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(form))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := n.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

func urlEncode(s string) string {
	var b strings.Builder
	for _, c := range []byte(s) {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// sendEmail 支持 465（隐式 TLS）与 587/25（STARTTLS）。
func (n *Notifier) sendEmail(msg string) error {
	cfg := n.cfg.Email
	from := cfg.From
	if from == "" {
		from = cfg.User
	}
	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	subject := "=?UTF-8?B?" + base64Std(firstLineOf(msg)) + "?="
	body := "From: " + from + "\r\nTo: " + strings.Join(cfg.To, ",") +
		"\r\nSubject: " + subject + "\r\nMIME-Version: 1.0" +
		"\r\nContent-Type: text/plain; charset=UTF-8\r\nContent-Transfer-Encoding: 8bit" +
		"\r\nDate: " + time.Now().Format(time.RFC1123Z) + "\r\n\r\n" + msg

	var auth smtp.Auth
	if cfg.User != "" {
		auth = smtp.PlainAuth("", cfg.User, cfg.Pass, cfg.Host)
	}

	if cfg.Port == 465 {
		conn, err := tls.Dial("tcp", addr, &tls.Config{ServerName: cfg.Host, MinVersion: tls.VersionTLS12})
		if err != nil {
			return err
		}
		defer conn.Close()
		c, err := smtp.NewClient(conn, cfg.Host)
		if err != nil {
			return err
		}
		defer c.Close()
		if auth != nil {
			if err := c.Auth(auth); err != nil {
				return err
			}
		}
		return smtpDeliver(c, from, cfg.To, []byte(body))
	}

	c, err := smtp.Dial(addr)
	if err != nil {
		return err
	}
	defer c.Close()
	if ok, _ := c.Extension("STARTTLS"); ok {
		if err := c.StartTLS(&tls.Config{ServerName: cfg.Host, MinVersion: tls.VersionTLS12}); err != nil {
			return err
		}
	}
	if auth != nil {
		if err := c.Auth(auth); err != nil {
			return err
		}
	}
	return smtpDeliver(c, from, cfg.To, []byte(body))
}

func smtpDeliver(c *smtp.Client, from string, to []string, body []byte) error {
	if err := c.Mail(from); err != nil {
		return err
	}
	for _, rcpt := range to {
		if err := c.Rcpt(rcpt); err != nil {
			return err
		}
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write(body); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return c.Quit()
}

func base64Std(s string) string {
	const tbl = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	var b strings.Builder
	data := []byte(s)
	for i := 0; i < len(data); i += 3 {
		var n uint32
		rem := len(data) - i
		n = uint32(data[i]) << 16
		if rem > 1 {
			n |= uint32(data[i+1]) << 8
		}
		if rem > 2 {
			n |= uint32(data[i+2])
		}
		b.WriteByte(tbl[(n>>18)&63])
		b.WriteByte(tbl[(n>>12)&63])
		if rem > 1 {
			b.WriteByte(tbl[(n>>6)&63])
		} else {
			b.WriteByte('=')
		}
		if rem > 2 {
			b.WriteByte(tbl[n&63])
		} else {
			b.WriteByte('=')
		}
	}
	return b.String()
}
