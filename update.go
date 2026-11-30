// update.go —— 在线更新（走自建更新网关的 latest.json 协议）。
//
// 流程：check 拉清单比对版本 → apply 重新拉清单、下载、校验 sha256、
// 解包出二进制，原子替换到 <数据目录>/runtime/raidmon，然后退出进程，
// 由容器 restart 策略（或 systemd Restart=always）拉起新版本。
package main

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

type PkgInfo struct {
	URL    string `json:"url"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type Manifest struct {
	Version    string             `json:"version"`
	Notes      string             `json:"notes"`
	ReleaseAt  string             `json:"releaseAt"`
	URL        string             `json:"url"`
	Size       int64              `json:"size"`
	SHA256     string             `json:"sha256"`
	MinVersion string             `json:"minVersion"`
	Packages   map[string]PkgInfo `json:"packages"`
}

type CheckResult struct {
	Current   string  `json:"current"`
	Latest    string  `json:"latest"`
	HasUpdate bool    `json:"hasUpdate"`
	Notes     string  `json:"notes"`
	Source    string  `json:"source"`
	Channel   string  `json:"channel"`
	Package   PkgInfo `json:"package"`
	ReleaseAt string  `json:"releaseAt"`
	CheckedAt string  `json:"checkedAt"`
	Error     string  `json:"error,omitempty"`
}

// UpdateState 记录最近一次在线更新的结果（给面板显示）。
type UpdateState struct {
	From string `json:"from"`
	To   string `json:"to"`
	At   string `json:"at"`
	By   string `json:"by"` // online
}

type Updater struct {
	CurrentVersion string
	DataDir        string
	Config         func() UpdateConfig

	http     *http.Client
	mu       sync.Mutex
	localIPs map[string]bool // 本机网卡地址，用于「本机地址回环回退」
}

func NewUpdater(version, dataDir string, cfg func() UpdateConfig) *Updater {
	return &Updater{
		localIPs:       localInterfaceIPs(),
		CurrentVersion: version,
		DataDir:        dataDir,
		Config:         cfg,
		http: &http.Client{
			Timeout: 15 * time.Second,
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{
					// 自建网关常用自签证书；包本身仍校验 sha256
					InsecureSkipVerify: os.Getenv("RAIDMON_INSECURE_TLS") != "0",
				},
			},
		},
	}
}

// localInterfaceIPs 收集本机所有网卡地址，用来识别「填的是这台机器自己」的 URL。
func localInterfaceIPs() map[string]bool {
	out := map[string]bool{}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return out
	}
	for _, a := range addrs {
		if ipnet, ok := a.(*net.IPNet); ok && ipnet.IP != nil {
			out[ipnet.IP.String()] = true
		}
	}
	return out
}

// loopbackVariant 把指向本机的 URL 换成 127.0.0.1 版本。
//
// 背景：容器用 host 网络时，访问「本机局域网 IP : docker 映射端口」这类地址，
// DNAT 之后回包会被宿主防火墙丢掉（表现为超时），但 127.0.0.1 同端口是通的。
// 所以配置里允许填局域网 IP（更直观、可跨机复用），实际拉取时自动回退到回环。
func (u *Updater) loopbackVariant(raw string) (string, bool) {
	pu, err := url.Parse(raw)
	if err != nil || pu.Host == "" {
		return "", false
	}
	host := pu.Hostname()
	if host == "" || host == "127.0.0.1" || host == "localhost" || host == "::1" {
		return "", false
	}
	if !u.localIPs[host] {
		return "", false
	}
	port := pu.Port()
	if port == "" {
		port = "80"
		if pu.Scheme == "https" {
			port = "443"
		}
	}
	pu.Host = net.JoinHostPort("127.0.0.1", port)
	return pu.String(), true
}

// exeName 返回当前平台的程序文件名。
func exeName() string {
	if runtime.GOOS == "windows" {
		return "raidmon.exe"
	}
	return "raidmon"
}

// RuntimeBinary 返回运行时可更新的二进制路径（容器 entrypoint 会优先用它）。
func (u *Updater) RuntimeBinary() string {
	return filepath.Join(u.DataDir, "runtime", exeName())
}

// validBinaryMagic 校验下载物是不是本平台的可执行文件（Linux=ELF，Windows=PE）。
func validBinaryMagic(magic []byte) bool {
	if runtime.GOOS == "windows" {
		return len(magic) >= 2 && magic[0] == 'M' && magic[1] == 'Z'
	}
	return len(magic) >= 4 && magic[0] == 0x7f && magic[1] == 'E' && magic[2] == 'L' && magic[3] == 'F'
}

// manifestURL 按通道拼出 latest.json 地址：正式版在根，测试版在 beta/ 下。
func (u *Updater) manifestURL(cfg UpdateConfig) string {
	raw := strings.TrimSpace(cfg.URL)
	if raw == "" {
		return ""
	}
	if cfg.Channel != "beta" {
		return raw
	}
	p, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	if strings.HasSuffix(p.Path, "/") {
		p.Path += "beta/latest.json"
	} else if strings.HasSuffix(p.Path, "latest.json") {
		p.Path = strings.TrimSuffix(p.Path, "latest.json") + "beta/latest.json"
	} else {
		p.Path = strings.TrimSuffix(p.Path, "/") + "/beta/latest.json"
	}
	return p.String()
}

// Check 只读地拉取清单并比较版本。
func (u *Updater) Check(ctx context.Context) CheckResult {
	cfg := u.Config()
	manURL := u.manifestURL(cfg)
	res := CheckResult{
		Current:   u.CurrentVersion,
		Channel:   cfg.Channel,
		Source:    manURL,
		CheckedAt: time.Now().Format("2006-01-02 15:04:05"),
	}
	if manURL == "" {
		res.Error = "还没有配置更新源（设置里填写 latest.json 地址）"
		return res
	}
	man, err := u.fetchManifest(ctx, manURL)
	if err != nil {
		res.Error = "拉取更新清单失败：" + err.Error()
		return res
	}
	pkg := pickPackage(man, manURL)
	res.Latest = strings.TrimPrefix(strings.TrimSpace(man.Version), "v")
	res.Notes = man.Notes
	res.ReleaseAt = man.ReleaseAt
	res.Package = pkg
	if res.Latest == "" {
		res.Error = "更新清单里没有版本号"
		return res
	}
	res.HasUpdate = compareVersion(res.Latest, u.CurrentVersion) > 0
	return res
}

func (u *Updater) fetchManifest(ctx context.Context, manURL string) (*Manifest, error) {
	man, err := u.fetchManifestOnce(ctx, manURL)
	if err == nil {
		return man, nil
	}
	// 本机地址超时/拒绝时回退到 127.0.0.1 再试一次
	if alt, ok := u.loopbackVariant(manURL); ok {
		log.Printf("更新源：%s 拉取失败（%v），改用回环地址 %s 重试", manURL, err, alt)
		if man2, err2 := u.fetchManifestOnce(ctx, alt); err2 == nil {
			return man2, nil
		}
	}
	return nil, err
}

func (u *Updater) fetchManifestOnce(ctx context.Context, manURL string) (*Manifest, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, manURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Cache-Control", "no-cache")
	resp, err := u.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var man Manifest
	if err := json.Unmarshal(body, &man); err != nil {
		return nil, fmt.Errorf("清单不是合法 JSON：%w", err)
	}
	return &man, nil
}

// pickPackage 取当前平台对应的包；兼容「单平台简写」。
func pickPackage(man *Manifest, manURL string) PkgInfo {
	key := runtime.GOOS + "-" + runtime.GOARCH
	pkg := PkgInfo{URL: man.URL, Size: man.Size, SHA256: man.SHA256}
	if man.Packages != nil {
		if p, ok := man.Packages[key]; ok {
			pkg = p
		} else if p, ok := man.Packages["linux-amd64"]; ok && runtime.GOOS == "linux" {
			pkg = p // 单平台部署时的兜底
		}
	}
	pkg.URL = resolveURL(manURL, pkg.URL)
	return pkg
}

func resolveURL(base, ref string) string {
	if ref == "" {
		return ""
	}
	bu, err := url.Parse(base)
	if err != nil {
		return ref
	}
	ru, err := url.Parse(ref)
	if err != nil {
		return ref
	}
	return bu.ResolveReference(ru).String()
}

// Apply 下载并校验更新包，返回 (版本, 新二进制路径)。
// Linux：直接原子替换 <数据目录>/runtime/raidmon，进程退出后由重启策略拉起；
// Windows：先把新 exe 放到临时目录，交给更新器（-update-helper）在进程退出后替换并拉起。
func (u *Updater) Apply(ctx context.Context) (string, string, error) {
	u.mu.Lock()
	defer u.mu.Unlock()

	res := u.Check(ctx)
	if res.Error != "" {
		return "", "", fmt.Errorf("%s", res.Error)
	}
	if !res.HasUpdate {
		return "", "", fmt.Errorf("当前已是最新版本 %s", u.CurrentVersion)
	}
	if res.Package.URL == "" || res.Package.SHA256 == "" {
		return "", "", fmt.Errorf("更新清单缺少下载地址或 sha256")
	}

	tmpDir := filepath.Join(u.DataDir, "tmp")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return "", "", err
	}
	pkgPath := filepath.Join(tmpDir, "update.pkg")
	if err := u.download(ctx, res.Package, pkgPath); err != nil {
		return "", "", err
	}
	defer os.Remove(pkgPath)

	binPath, err := extractBinary(pkgPath, tmpDir)
	if err != nil {
		return "", "", err
	}

	// 简单校验是不是本平台的 ELF，避免把 HTML 错误页当成程序
	f, err := os.Open(binPath)
	if err != nil {
		return "", "", err
	}
	magic := make([]byte, 4)
	_, err = io.ReadFull(f, magic)
	f.Close()
	if err != nil || !validBinaryMagic(magic) {
		return "", "", fmt.Errorf("更新包里的文件不是本平台的可执行程序（魔数不对）")
	}

	// Windows：交给更新器替换正在运行的 exe（运行中的 exe 不能被覆盖）
	if runtime.GOOS == "windows" {
		newPath := filepath.Join(tmpDir, "raidmon-new.exe")
		os.Remove(newPath)
		if err := os.Rename(binPath, newPath); err != nil {
			if err := copyFile(binPath, newPath, 0o755); err != nil {
				return "", "", err
			}
		}
		log.Printf("已下载新版本：%s → %s（等待更新器替换）", u.CurrentVersion, res.Latest)
		u.recordState(res.Latest)
		return res.Latest, newPath, nil
	}

	runtimeBin := u.RuntimeBinary()
	if err := os.MkdirAll(filepath.Dir(runtimeBin), 0o755); err != nil {
		return "", "", err
	}
	newPath := runtimeBin + ".new"
	if err := os.Rename(binPath, newPath); err != nil {
		// 跨分区时 rename 会失败，退化为复制
		if err := copyFile(binPath, newPath, 0o755); err != nil {
			return "", "", err
		}
	}
	if err := os.Chmod(newPath, 0o755); err != nil {
		return "", "", err
	}
	if err := os.Rename(newPath, runtimeBin); err != nil {
		return "", "", err
	}
	log.Printf("已更新二进制：%s → %s（%s）", u.CurrentVersion, res.Latest, runtimeBin)
	u.recordState(res.Latest)
	return res.Latest, runtimeBin, nil
}

// recordState 记下这次更新，供面板展示（写失败不影响更新结果）。
func (u *Updater) recordState(to string) {
	st := UpdateState{
		From: u.CurrentVersion,
		To:   to,
		At:   time.Now().Format("2006-01-02 15:04:05"),
		By:   "online",
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(u.DataDir, "update-state.json"), b, 0o644)
}

// LastUpdate 读取上次更新记录；没有就返回 nil。
func (u *Updater) LastUpdate() *UpdateState {
	b, err := os.ReadFile(filepath.Join(u.DataDir, "update-state.json"))
	if err != nil {
		return nil
	}
	var st UpdateState
	if json.Unmarshal(b, &st) != nil || st.To == "" {
		return nil
	}
	return &st
}

func (u *Updater) download(ctx context.Context, pkg PkgInfo, dst string) error {
	err := u.downloadOnce(ctx, pkg, dst)
	if err == nil {
		return err
	}
	if alt, ok := u.loopbackVariant(pkg.URL); ok {
		log.Printf("更新包：%s 下载失败（%v），改用回环地址重试", pkg.URL, err)
		pkg.URL = alt
		return u.downloadOnce(ctx, pkg, dst)
	}
	return err
}

func (u *Updater) downloadOnce(ctx context.Context, pkg PkgInfo, dst string) error {
	// 下载大文件用长超时，别被 15s 的客户端超时掐断
	cli := &http.Client{Timeout: 10 * time.Minute, Transport: u.http.Transport}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, pkg.URL, nil)
	if err != nil {
		return err
	}
	resp, err := cli.Do(req)
	if err != nil {
		return fmt.Errorf("下载更新包失败：%w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("下载更新包失败：HTTP %d", resp.StatusCode)
	}
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer f.Close()

	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), resp.Body)
	if err != nil {
		return fmt.Errorf("下载中断：%w", err)
	}
	if pkg.Size > 0 && n != pkg.Size {
		return fmt.Errorf("包大小不匹配：期望 %d，实际 %d", pkg.Size, n)
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(sum, pkg.SHA256) {
		return fmt.Errorf("sha256 校验失败：期望 %s，实际 %s", pkg.SHA256, sum)
	}
	return nil
}

// extractBinary 按文件头识别 zip / tar.gz，取出名为 raidmon 的可执行文件。
func extractBinary(pkgPath, workDir string) (string, error) {
	buf := make([]byte, 4)
	f, err := os.Open(pkgPath)
	if err != nil {
		return "", err
	}
	_, err = io.ReadFull(f, buf)
	f.Close()
	if err != nil {
		return "", fmt.Errorf("读更新包失败：%w", err)
	}

	out := filepath.Join(workDir, exeName()+".next")
	switch {
	case buf[0] == 'P' && buf[1] == 'K':
		if err := extractFromZip(pkgPath, out); err != nil {
			return "", err
		}
	case buf[0] == 0x1f && buf[1] == 0x8b:
		if err := extractFromTarGz(pkgPath, out); err != nil {
			return "", err
		}
	default:
		return "", fmt.Errorf("更新包格式不认识（既不是 zip 也不是 tar.gz）")
	}
	return out, nil
}

func isTargetBinary(name string) bool {
	base := strings.ToLower(path.Base(strings.ReplaceAll(name, "\\", "/")))
	return base == strings.ToLower(exeName()) || base == "raidmon" || base == "raidmon.exe"
}

func extractFromZip(pkgPath, out string) error {
	zr, err := zip.OpenReader(pkgPath)
	if err != nil {
		return fmt.Errorf("解压 zip 失败：%w", err)
	}
	defer zr.Close()
	for _, f := range zr.File {
		if f.FileInfo().IsDir() || !isTargetBinary(f.Name) {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		defer rc.Close()
		return writeLimited(out, rc)
	}
	return fmt.Errorf("更新包里没找到 raidmon 可执行文件")
}

func extractFromTarGz(pkgPath, out string) error {
	f, err := os.Open(pkgPath)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("解压 tar.gz 失败：%w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if hdr.Typeflag != tar.TypeReg || !isTargetBinary(hdr.Name) {
			continue
		}
		return writeLimited(out, tr)
	}
	return fmt.Errorf("更新包里没找到 raidmon 可执行文件")
}

func writeLimited(dst string, r io.Reader) error {
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	defer f.Close()
	// 二进制 200MB 上限，防止异常包把磁盘写满
	_, err = io.Copy(f, io.LimitReader(r, 200<<20))
	return err
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}

// compareVersion 按点分段数值比较：1.0.0.1122.6 → [1 0 0 1122 6]。
func compareVersion(a, b string) int {
	pa, pb := splitVersion(a), splitVersion(b)
	n := len(pa)
	if len(pb) > n {
		n = len(pb)
	}
	for i := 0; i < n; i++ {
		var x, y int
		if i < len(pa) {
			x = pa[i]
		}
		if i < len(pb) {
			y = pb[i]
		}
		if x != y {
			if x > y {
				return 1
			}
			return -1
		}
	}
	return 0
}

func splitVersion(v string) []int {
	v = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(v), "v"))
	if i := strings.IndexAny(v, "-+ "); i > 0 {
		v = v[:i]
	}
	parts := strings.Split(v, ".")
	out := make([]int, 0, len(parts))
	for _, p := range parts {
		n, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil {
			break
		}
		out = append(out, n)
	}
	return out
}
