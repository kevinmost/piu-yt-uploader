//go:build !windows

package tunnel

import (
	"os"
	"os/exec"
)

func configurePlatformCmd(_ *exec.Cmd) {}

func attachProcessGuard(_ *os.Process) (func(), error) {
	return nil, nil
}
