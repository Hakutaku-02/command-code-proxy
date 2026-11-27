//go:build !windows

package accounts

import "os/exec"

func hideCommandWindow(*exec.Cmd) {}
