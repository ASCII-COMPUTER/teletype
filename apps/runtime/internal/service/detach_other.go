//go:build !windows

package service

import (
	"os/exec"
	"syscall"
)

// Detach starts a program that outlives this one, in its own session.
func Detach(exe string, args []string) error {
	cmd := exec.Command(exe, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}
