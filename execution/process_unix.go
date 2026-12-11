//go:build linux || darwin

// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 Peter Mukha

package execution

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

func systemShells() []Shell {
	return []Shell{{"sh", "/bin/sh"}, {"bash", "/bin/bash"}}
}

func shellCommand(shell Shell, options Options) *exec.Cmd {
	args := []string{"/dev/fd/3"}
	if shell.ID == "bash" {
		args = append([]string{"--noprofile", "--norc"}, args...)
	}
	cmd := exec.Command(shell.Path, args...)
	cmd.Dir = options.Directory
	environment := options.Environment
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

func (p Program) startTree(ctx context.Context, cancel context.CancelFunc, deadline time.Time, cmd *exec.Cmd) (func() error, error) {
	source, writer, err := os.Pipe()
	if err != nil {
		return nil, errors.New("could not open the script pipe")
	}
	defer source.Close()
	cmd.ExtraFiles = []*os.File{source}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := checkStart(ctx, deadline); err != nil {
		writer.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		writer.Close()
		return nil, errors.New("could not start the shell")
	}
	go func() {
		defer writer.Close()
		// Recheck after scheduling the writer so a late handoff sends no bytes.
		if checkStart(ctx, deadline) != nil {
			cancel()
			return
		}
		_, _ = io.WriteString(writer, p.options.Script)
	}()
	return func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		writer.Close()
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}, nil
}
