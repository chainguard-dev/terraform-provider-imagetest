//go:build linux || darwin

package dockerauth

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// inProcessGroup starts cmd in a process group of its own and makes its
// cancellation kill that whole group, so a process the helper started to
// fetch a token stops with it instead of running on after the load ends.
func inProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}
