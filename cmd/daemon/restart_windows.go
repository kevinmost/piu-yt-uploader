//go:build windows

package main

import (
	"fmt"
	"log/slog"
	"os/exec"
	"syscall"
)

const (
	createNoWindow  = 0x08000000
	detachedProcess = 0x00000008
)

// scheduleSelfRestart launches a hidden detached helper that waits ~2 seconds
// for this process to exit and then asks Task Scheduler to start the updated
// binary cleanly. Uses ping instead of timeout because timeout fails without a
// console under conhost.exe --headless.
func scheduleSelfRestart(taskName string, logger *slog.Logger) {
	if taskName == "" {
		logger.Info("Daemon updated; automatic Task Scheduler restart disabled (restart manually)")
		return
	}
	script := fmt.Sprintf("ping -n 3 127.0.0.1 >NUL & schtasks /Run /TN \"%s\"", taskName)
	cmd := exec.Command("cmd.exe", "/C", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNoWindow | detachedProcess,
	}
	if err := cmd.Start(); err != nil {
		logger.Error("Failed to schedule daemon restart after update", "task_name", taskName, "err", err)
		return
	}
	_ = cmd.Process.Release()
	logger.Info("Scheduled headless restart via Windows Task Scheduler", "task_name", taskName)
}
