//go:build unix

package tools

import (
	"os/exec"
	"syscall"
)

// SetProcessGroup runs the command in its own process group so cancelling
// kills the shell and everything it spawned (go test binaries, servers...).
func SetProcessGroup(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.Cancel = func() error {
		return syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
	}
}
