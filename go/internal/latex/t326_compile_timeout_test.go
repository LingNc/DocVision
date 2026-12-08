//go:build !windows

package latex

import (
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// T326：超时必须**真的**收得回来。真实事故：latexmk 到点被杀，它拉起的
// `sh -c xelatex` 变孤儿继续 100% CPU 空转；而 CombinedOutput 还握着那个被
// 孙子进程继承的管道，于是工具调用又陪着挂了 45 分钟。
func TestRunCmdTimeoutKillsGroup(t *testing.T) {
	// 孙子进程自己也 sleep：管道会被它继承（旧实现就是卡在这里）。
	cmd := exec.Command("sh", "-c", "sleep 30 & sleep 30")
	start := time.Now()
	_, err, timedOut := runCmdTimeout(cmd, 300*time.Millisecond)
	elapsed := time.Since(start)
	if !timedOut {
		t.Fatalf("应当判成超时（err=%v）", err)
	}
	if elapsed > 8*time.Second {
		t.Fatalf("超时收尾太慢：%v", elapsed)
	}
	// 整组应当被杀干净。只查这次拉起的那个进程组（Setpgid 让 sh 成为组长，
	// 组号 = 它的 pid）：本机别的服务也在不停地起 sleep（定时脚本、设备重连
	// 循环每秒一条），按"机器上是否多出 sleep 进程"判会把它们算成我们的孤儿。
	if cmd.Process == nil {
		t.Fatalf("命令没跑起来（err=%v）", err)
	}
	time.Sleep(200 * time.Millisecond)
	if pids := groupSleepers(t, cmd.Process.Pid); len(pids) > 0 {
		t.Fatalf("进程组 %d 里还有孤儿 sleep：%v", cmd.Process.Pid, pids)
	}
}

// groupSleepers 返回该进程组里还活着的、名字精确为 sleep 的进程。
func groupSleepers(t *testing.T, pgid int) []int {
	t.Helper()
	out, _ := exec.Command("pgrep", "-g", strconv.Itoa(pgid)).Output()
	var got []int
	for _, f := range strings.Fields(string(out)) {
		pid, err := strconv.Atoi(f)
		if err != nil {
			continue
		}
		comm, err := exec.Command("ps", "-o", "comm=", "-p", strconv.Itoa(pid)).Output()
		if err == nil && strings.TrimSpace(string(comm)) == "sleep" {
			got = append(got, pid)
		}
	}
	return got
}

// 正常命令照旧拿到输出、不判超时。
func TestRunCmdTimeoutNormal(t *testing.T) {
	cmd := exec.Command("sh", "-c", "echo hello")
	out, err, timedOut := runCmdTimeout(cmd, 5*time.Second)
	if err != nil || timedOut {
		t.Fatalf("正常命令不该失败：err=%v timedOut=%v", err, timedOut)
	}
	if out != "hello\n" {
		t.Fatalf("输出不对：%q", out)
	}
}
