package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 用 shell 脚本模拟 exe：验证「等旧进程 → 替换 → 拉起新版本」这条链路。
func TestRunUpdateHelperSwapsAndRestarts(t *testing.T) {
	dir := t.TempDir()
	to := filepath.Join(dir, "raidmon.exe")
	from := filepath.Join(dir, "raidmon-new.exe")
	marker := filepath.Join(dir, "restarted.txt")

	if err := os.WriteFile(to, []byte("#!/bin/sh\necho old\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// 新版本：被拉起时把 marker 写出来，代表"新进程真的起来了"
	newScript := "#!/bin/sh\necho new > " + marker + "\n"
	if err := os.WriteFile(from, []byte(newScript), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := runUpdateHelper(helperArgs{From: from, To: to, Restart: nil}); err != nil {
		t.Fatalf("更新器失败: %v", err)
	}

	got, err := os.ReadFile(to)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "echo new") {
		t.Fatalf("目标文件没被替换成新版本: %q", got)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(marker); err == nil {
			return // 新版本被拉起并执行了
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("新版本没有被拉起（marker 不存在）")
}

func TestRunUpdateHelperRejectsSamePath(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "a.exe")
	os.WriteFile(p, []byte("x"), 0o755)
	if err := runUpdateHelper(helperArgs{From: p, To: p}); err == nil {
		t.Fatal("源和目标是同一文件时应报错")
	}
}
