//go:build !windows

package main

import (
	"os/exec"
	"syscall"
)

func detachGatewayLogin(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
