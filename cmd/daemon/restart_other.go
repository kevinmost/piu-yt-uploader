//go:build !windows

package main

import (
	"log/slog"
	"os"
	"syscall"
)

func scheduleSelfRestart(_ string, logger *slog.Logger) {
	exe, err := os.Executable()
	if err != nil {
		logger.Error("Failed to locate executable for restart after update", "err", err)
		return
	}
	logger.Info("Re-executing updated daemon binary", "exe", exe)
	if err := syscall.Exec(exe, os.Args, os.Environ()); err != nil {
		logger.Error("Re-exec failed after update; exiting so supervisor can restart", "err", err)
	}
}

func restartTaskIfExists(_ string) bool {
	return false
}
