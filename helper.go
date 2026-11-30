// helper.go —— Windows 更新器。
//
// Windows 不能覆盖正在运行的 exe，所以主进程把新版本下载到临时目录后，
// 以 `-update-helper` 模式拉起这个更新器（就是新版本自己），然后退出；
// 更新器等旧进程退出 → 把安装目录里的 exe 改名挪走 → 放入新 exe → 启动新版本。
//
// Linux 不需要它（二进制可原子替换 + systemd/compose 负责拉起）。
package main

import (
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

type helperArgs struct {
	From    string   // 新版本 exe 路径
	To      string   // 安装位置（要被替换的 exe）
	Restart []string // 启动参数
}

// runUpdateHelper 执行"替换 + 拉起"，是更新器模式的全部逻辑。
func runUpdateHelper(a helperArgs) error {
	if a.From == "" || a.To == "" {
		return fmt.Errorf("更新器参数不完整（-from / -to 必填）")
	}
	if samePath(a.From, a.To) {
		return fmt.Errorf("更新器：源和目标是同一个文件")
	}
	log.Printf("更新器启动：%s → %s", a.From, a.To)

	// 1) 等旧进程松开目标文件：Windows 允许给运行中的 exe 改名，但删/覆盖不行。
	//    改名成功就说明可以落新文件了；最多等 90 秒。
	old := a.To + ".old"
	deadline := time.Now().Add(90 * time.Second)
	moved := false
	for time.Now().Before(deadline) {
		if _, err := os.Stat(a.To); os.IsNotExist(err) {
			moved = true
			break
		}
		_ = os.Remove(old)
		if err := os.Rename(a.To, old); err == nil {
			moved = true
			break
		}
		time.Sleep(400 * time.Millisecond)
	}
	if !moved {
		log.Printf("更新器：等待旧进程超时，尝试直接覆盖")
	}

	// 2) 放新文件（先拷到临时名再 rename，尽量保证要么旧要么新）
	tmpDst := a.To + ".new"
	_ = os.Remove(tmpDst)
	if err := copyFile(a.From, tmpDst, 0o755); err != nil {
		// 兜底：更新器自己就是新版本，从自身拷贝
		if self, e := os.Executable(); e == nil {
			if err2 := copyFile(self, tmpDst, 0o755); err2 != nil {
				return fmt.Errorf("写入新版本失败：%v / 自身拷贝也失败：%v", err, err2)
			}
		} else {
			return fmt.Errorf("写入新版本失败：%w", err)
		}
	}
	_ = os.Chmod(tmpDst, 0o755)
	if err := os.Rename(tmpDst, a.To); err != nil {
		return fmt.Errorf("替换程序失败：%w", err)
	}
	_ = os.Remove(old) // 旧文件可能仍被映射，删不掉就留给下次启动清理

	// 3) 拉起新版本
	cmd := exec.Command(a.To, a.Restart...)
	cmd.Dir = filepath.Dir(a.To)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.Stdin = nil
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("拉起新版本失败：%w", err)
	}
	log.Printf("更新器：已启动新版本，pid=%d", cmd.Process.Pid)
	return nil
}

// cleanupOldExe 启动时清理上次更新留下的 raidmon.exe.old（Windows 上可能删不掉）。
func cleanupOldExe() {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	_ = os.Remove(exe + ".old")
	_ = os.Remove(exe + ".new")
}

func samePath(a, b string) bool {
	aa, err1 := filepath.Abs(a)
	bb, err2 := filepath.Abs(b)
	if err1 != nil || err2 != nil {
		return a == b
	}
	return filepath.Clean(aa) == filepath.Clean(bb)
}
