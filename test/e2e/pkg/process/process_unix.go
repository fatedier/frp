//go:build unix

package process

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

func configureProcessGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

func processGroupID(cmd *exec.Cmd) int {
	if cmd.Process == nil {
		return 0
	}
	return cmd.Process.Pid
}

// Skip a potentially reused PGID if the leader was already reaped when Stop
// began. The probe and SIGTERM are not atomic. Descendants that leave the
// group via setsid or setpgid escape both signals.
func terminateProcess(cmd *exec.Cmd, pgid int) (bool, error) {
	if pgid <= 0 || errors.Is(cmd.Process.Signal(syscall.Signal(0)), os.ErrProcessDone) {
		return false, nil
	}
	err := syscall.Kill(-pgid, syscall.SIGTERM)
	if errors.Is(err, syscall.ESRCH) {
		return false, nil
	}
	return err == nil, err
}

func processGroupAlive(pgid int) bool {
	if pgid <= 0 {
		return false
	}
	err := syscall.Kill(-pgid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func waitForProcessGroupExit(pgid int, timeout time.Duration) bool {
	if !processGroupAlive(pgid) {
		return true
	}
	if timeout <= 0 {
		return false
	}
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		<-ticker.C
		if !processGroupAlive(pgid) {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
	}
}

// During an active Stop, escalate even after the leader exits if kill(-pgid, 0)
// finds surviving members, including children that redirected stdio. The group
// probe and SIGKILL are not atomic, so a narrow PGID reuse window remains.
func killProcess(_ *exec.Cmd, pgid int) error {
	if pgid <= 0 {
		return nil
	}
	err := syscall.Kill(-pgid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}
