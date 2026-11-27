//go:build windows

package accounts

import (
	"os/exec"
	"syscall"
)

func hideCommandWindow(cmd *exec.Cmd) {
	// 防止桌面端（windowsgui）启动外部命令行探针时闪烁黑框。
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
}
