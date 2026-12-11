// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 Peter Mukha

// Package execution runs scripts that the caller has already authorized.
package execution

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

type Shell struct {
	ID   string `json:"id"`
	Path string `json:"path"`
}

// Shells lists the available system shells, with the platform default first.
func Shells() []Shell {
	shells := make([]Shell, 0)
	for _, shell := range systemShells() {
		if info, err := os.Stat(shell.Path); err == nil && info.Mode().IsRegular() {
			shells = append(shells, shell)
		}
	}
	return shells
}

type Options struct {
	Script      string
	Shell       string
	Directory   string
	Timeout     time.Duration
	OutputLimit int
	// Environment is an explicit environment. Nil uses the caller's environment.
	Environment []string
}

type Program struct {
	options Options
	shell   Shell
}

func (p Program) Shell() Shell      { return p.shell }
func (p Program) Directory() string { return p.options.Directory }

// Prepare validates the options and resolves the directory for an approval preview.
func Prepare(options Options) (Program, error) {
	if strings.TrimSpace(options.Script) == "" || strings.ContainsRune(options.Script, 0) || !utf8.ValidString(options.Script) {
		return Program{}, errors.New("enter a non-empty UTF-8 script without NUL characters")
	}
	if options.Timeout <= 0 || options.OutputLimit <= 0 {
		return Program{}, errors.New("timeout and output limit must be positive")
	}
	var selected Shell
	for _, shell := range Shells() {
		if options.Shell == "" || options.Shell == shell.ID {
			selected = shell
			break
		}
	}
	if selected.ID == "" {
		return Program{}, errors.New("the selected system shell is unavailable")
	}
	if !filepath.IsAbs(options.Directory) {
		return Program{}, errors.New("choose an absolute working directory")
	}
	directory, err := filepath.EvalSymlinks(options.Directory)
	if err != nil {
		return Program{}, errors.New("working directory is unavailable")
	}
	if stat, err := os.Stat(directory); err != nil || !stat.IsDir() {
		return Program{}, errors.New("working directory is unavailable")
	}
	options.Directory = directory
	if options.Environment != nil {
		options.Environment = append([]string{}, options.Environment...)
	}
	return Program{options: options, shell: selected}, nil
}

type Status string

const (
	Running   Status = "running"
	Succeeded Status = "succeeded"
	Failed    Status = "failed"
	Cancelled Status = "cancelled"
	TimedOut  Status = "timed-out"
)

type Result struct {
	Status   Status
	ExitCode *int
	Duration time.Duration
	Error    string
}

type Output struct {
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	Truncated bool   `json:"truncated"`
}

// Process exposes output snapshots while the two pipes are drained independently.
type Process struct {
	done   chan struct{}
	result Result
	output *capture
}

func (p *Process) Done() <-chan struct{} { return p.done }

func (p *Process) Wait() Result {
	<-p.done
	return p.result
}

func (p *Process) Output() Output {
	c := p.output
	c.mu.Lock()
	defer c.mu.Unlock()
	return Output{strings.ToValidUTF8(c.stdout.String(), "�"), strings.ToValidUTF8(c.stderr.String(), "�"), c.truncated}
}

type capture struct {
	mu             sync.Mutex
	stdout, stderr bytes.Buffer
	remaining      int
	sealed         bool
	truncated      bool
}

type stream struct {
	capture *capture
	buffer  *bytes.Buffer
}

func (s stream) Write(data []byte) (int, error) {
	c := s.capture
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sealed {
		return len(data), nil
	}
	size := min(len(data), c.remaining)
	s.buffer.Write(data[:size])
	c.remaining -= size
	c.truncated = c.truncated || size < len(data)
	return len(data), nil
}

// Start launches the selected shell with stdin at the null device.
func (p Program) Start(parent context.Context) (*Process, error) {
	return p.StartBefore(parent, time.Time{})
}

// StartBefore also checks a caller-supplied deadline before spawning the shell
// and handing it the script. It does not impose that deadline on the running process.
func (p Program) StartBefore(parent context.Context, deadline time.Time) (*Process, error) {
	if p.shell.ID == "" {
		return nil, errors.New("prepare the script before starting it")
	}
	ctx, cancel := context.WithTimeout(parent, p.options.Timeout)
	cmd := shellCommand(p.shell, p.options.Directory, p.options.Environment)
	source, sourceWriter, err := os.Pipe()
	if err != nil {
		cancel()
		return nil, errors.New("could not open the script pipe")
	}
	defer source.Close()
	cmd.ExtraFiles = []*os.File{source}
	// Separate pipes let us reap the shell and terminate its descendants even
	// when a child keeps a pipe open after the shell exits.
	stdout, stdoutWriter, err := os.Pipe()
	if err != nil {
		cancel()
		sourceWriter.Close()
		return nil, errors.New("could not open the stdout pipe")
	}
	stderr, stderrWriter, err := os.Pipe()
	if err != nil {
		cancel()
		stdout.Close()
		stdoutWriter.Close()
		sourceWriter.Close()
		return nil, errors.New("could not open the stderr pipe")
	}
	cmd.Stdout, cmd.Stderr = stdoutWriter, stderrWriter
	started := time.Now()
	var cleanup func() error
	switch {
	case ctx.Err() != nil:
		err = ctx.Err()
	case !deadline.IsZero() && !time.Now().Before(deadline):
		err = context.DeadlineExceeded
	default:
		cleanup, err = startTree(cmd)
	}
	stdoutWriter.Close()
	stderrWriter.Close()
	if err != nil {
		cancel()
		stdout.Close()
		stderr.Close()
		sourceWriter.Close()
		return nil, err
	}
	go func() {
		defer sourceWriter.Close()
		if ctx.Err() != nil || (!deadline.IsZero() && !time.Now().Before(deadline)) {
			cancel()
			return
		}
		_, _ = io.WriteString(sourceWriter, p.options.Script)
	}()
	process := &Process{done: make(chan struct{}), output: &capture{remaining: p.options.OutputLimit}}
	var readers sync.WaitGroup
	for _, pipe := range []struct {
		reader *os.File
		buffer *bytes.Buffer
	}{{stdout, &process.output.stdout}, {stderr, &process.output.stderr}} {
		readers.Go(func() {
			defer pipe.reader.Close()
			_, _ = io.Copy(stream{process.output, pipe.buffer}, pipe.reader)
		})
	}
	go func() {
		process.finish(ctx, cancel, cmd, cleanup, started, &readers, stdout, stderr)
		sourceWriter.Close()
	}()
	return process, nil
}

func (p *Process) finish(ctx context.Context, cancel context.CancelFunc, cmd *exec.Cmd, cleanup func() error,
	started time.Time, readers *sync.WaitGroup, stdout, stderr *os.File) {
	defer close(p.done)
	defer cancel()
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()

	var waitErr, stopped, cleanupErr error
	reaped := false
	select {
	case waitErr = <-waited:
		reaped = true
		cleanupErr = cleanup()
	case <-ctx.Done():
		stopped = ctx.Err()
		cleanupErr = cleanup()
		if cleanupErr != nil {
			_ = cmd.Process.Kill()
		}
		timer := time.NewTimer(time.Second)
		select {
		case waitErr = <-waited:
			reaped = true
		case <-timer.C:
		}
		timer.Stop()
	}

	// Descendants that escaped cleanup may still hold the pipe handles.
	drained := make(chan struct{})
	go func() {
		readers.Wait()
		close(drained)
	}()
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-drained:
	case <-timer.C:
		p.output.mu.Lock()
		p.output.sealed = true
		p.output.truncated = true
		p.output.mu.Unlock()
		go stdout.Close()
		go stderr.Close()
	}

	result := Result{Status: Succeeded, Duration: time.Since(started)}
	if reaped {
		if code := cmd.ProcessState.ExitCode(); code >= 0 {
			result.ExitCode = &code
		}
	}

	switch {
	case errors.Is(stopped, context.DeadlineExceeded):
		result.Status = TimedOut
	case stopped != nil:
		result.Status = Cancelled
	case waitErr != nil:
		result.Status = Failed
	}
	if cleanupErr != nil || !reaped {
		if result.Status == Succeeded {
			result.Status = Failed
		}
		result.Error = "process cleanup did not complete"
	}
	p.result = result
}
