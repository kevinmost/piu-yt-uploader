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
	createNoWindow         = 0x08000000
	detachedProcess        = 0x00000008
	createBreakawayFromJob = 0x01000000
)

// scheduleSelfRestart launches a hidden detached helper outside the Task Scheduler
// Job Object (when permitted) that waits ~2 seconds for this process to exit,
// cleans up any lingering daemon process left behind by conhost.exe --headless,
// and asks Task Scheduler to start the updated binary.
// Uses ping instead of timeout because timeout fails without a console, and passes
// SysProcAttr.CmdLine with /D /S /C so Go's EscapeArg does not turn inner quotes
// into literal \" sequences that break schtasks.
func scheduleSelfRestart(taskName string, logger *slog.Logger) {
	if taskName == "" {
		logger.Info("Daemon updated; automatic Task Scheduler restart disabled (restart manually)")
		return
	}
	startWithFlags := func(flags uint32, includeEnd bool) (*exec.Cmd, error) {
		cmd := exec.Command("cmd.exe")
		cmd.SysProcAttr = &syscall.SysProcAttr{
			HideWindow:    true,
			CreationFlags: flags,
			CmdLine:       buildRestartCmdLine(taskName, includeEnd),
		}
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		return cmd, nil
	}

	cmd, err := startWithFlags(createNoWindow|detachedProcess|createBreakawayFromJob, true)
	if err != nil {
		logger.Warn("Could not detach restart helper from Job Object; retrying without breakaway", "task_name", taskName, "err", err)
		cmd, err = startWithFlags(createNoWindow|detachedProcess, false)
	}
	if err != nil {
		logger.Error("Failed to schedule daemon restart after update", "task_name", taskName, "err", err)
		return
	}
	_ = cmd.Process.Release()
	logger.Info("Scheduled headless restart via Windows Task Scheduler", "task_name", taskName)
}

func buildRestartCmdLine(taskName string, includeEnd bool) string {
	if includeEnd {
		return fmt.Sprintf(
			`cmd.exe /D /S /C "ping -n 3 127.0.0.1 >NUL & taskkill /F /IM stream-cab-daemon.exe >NUL 2>&1 & schtasks /End /TN "%s" >NUL 2>&1 & ping -n 2 127.0.0.1 >NUL & schtasks /Run /TN "%s""`,
			taskName, taskName,
		)
	}
	return fmt.Sprintf(
		`cmd.exe /D /S /C "ping -n 4 127.0.0.1 >NUL & taskkill /F /IM stream-cab-daemon.exe >NUL 2>&1 & ping -n 2 127.0.0.1 >NUL & schtasks /Run /TN "%s""`,
		taskName,
	)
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
