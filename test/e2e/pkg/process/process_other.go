//go:build !unix

package process

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

func configureProcessGroup(*exec.Cmd) {}

func processGroupID(*exec.Cmd) int { return 0 }

func processGroupAlive(int) bool { return false }

func waitForProcessGroupExit(int, time.Duration) bool { return true }

func terminateProcess(cmd *exec.Cmd, pgid int) (bool, error) {
	err := cmd.Process.Signal(syscall.SIGTERM)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrProcessDone) {
		return false, nil
	}
	// Some platforms, including Windows, do not support SIGTERM.
	return false, killProcess(cmd, pgid)
}

func killProcess(cmd *exec.Cmd, _ int) error {
	err := cmd.Process.Kill()
	if errors.Is(err, os.ErrProcessDone) {
		return nil
	}
	return err
}
