//go:build windows

package main

import (
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"syscall"
)

const (
	createNoWindow  = 0x08000000
	detachedProcess = 0x00000008
)

// scheduleSelfRestart launches a hidden detached helper that waits ~2 seconds
// for this process to exit, cleans up any lingering daemon process left behind
// by conhost.exe --headless, and asks Task Scheduler to start the updated binary.
// Uses ping instead of timeout because timeout fails without a console.
func scheduleSelfRestart(taskName string, logger *slog.Logger) {
	if taskName == "" {
		logger.Info("Daemon updated; automatic Task Scheduler restart disabled (restart manually)")
		return
	}
	script := fmt.Sprintf(
		`ping -n 3 127.0.0.1 >NUL & taskkill /F /IM stream-cab-daemon.exe >NUL 2>&1 & schtasks /End /TN "%s" >NUL 2>&1 & schtasks /Run /TN "%s"`,
		taskName, taskName,
	)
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

// restartTaskIfExists stops any other running stream-cab-daemon.exe process
// and restarts the named Windows Scheduled Task if it exists.
func restartTaskIfExists(taskName string) bool {
	if taskName == "" {
		return false
	}
	query := exec.Command("schtasks", "/Query", "/TN", taskName)
	query.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if err := query.Run(); err != nil {
		return false
	}

	kill := exec.Command("taskkill", "/F", "/FI", fmt.Sprintf("PID ne %d", os.Getpid()), "/IM", "stream-cab-daemon.exe")
	kill.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	_ = kill.Run()

	end := exec.Command("schtasks", "/End", "/TN", taskName)
	end.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	_ = end.Run()

	run := exec.Command("schtasks", "/Run", "/TN", taskName)
	run.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	return run.Run() == nil
}
