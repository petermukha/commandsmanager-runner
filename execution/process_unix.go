//go:build linux || darwin

// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 Peter Mukha

package execution

import (
	"errors"
	"os/exec"
	"strings"
	"syscall"
)

func systemShells() []Shell {
	return []Shell{{"sh", "/bin/sh"}, {"bash", "/bin/bash"}}
}

func shellCommand(shell Shell, directory string, environment []string) *exec.Cmd {
	args := []string{"/dev/fd/3"}
	if shell.ID == "bash" {
		args = append([]string{"--noprofile", "--norc"}, args...)
	}
	cmd := exec.Command(shell.Path, args...)
	cmd.Dir = directory
	if environment == nil {
		environment = cmd.Environ()
	}
	cmd.Env = make([]string, 0, len(environment))
	for _, variable := range environment {
		name, _, _ := strings.Cut(variable, "=")
		switch name {
		case "ENV", "BASH_ENV":
			continue
		}
		cmd.Env = append(cmd.Env, variable)
	}
	return cmd
}

func startTree(cmd *exec.Cmd) (func() error, error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return nil, errors.New("could not start the shell")
	}
	return func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}, nil
}
