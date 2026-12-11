// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 Peter Mukha

package execution

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestWindowsJobAssignmentBeforeResume(t *testing.T) {
	program, err := Prepare(Options{
		Script: "exit 23", Shell: "powershell", Directory: t.TempDir(),
		Timeout: 10 * time.Second, OutputLimit: 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(job)
	cmd := shellCommand(program.shell, program.options)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_SUSPENDED | windows.CREATE_NO_WINDOW}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Wait()
	defer cmd.Process.Kill()

	ctx := context.Background()
	pid := uint32(cmd.Process.Pid)
	if err := assignAndResume(ctx, time.Now().Add(-time.Second), job, pid); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("assignment with an expired resume deadline: %v", err)
	}

	var members struct {
		Assigned uint32
		Listed   uint32
		PID      uintptr
	}
	err = windows.QueryInformationJobObject(job, windows.JobObjectBasicProcessIdList,
		uintptr(unsafe.Pointer(&members)), uint32(unsafe.Sizeof(members)), nil)
	if err != nil || members.Assigned != 1 || members.Listed != 1 || members.PID != uintptr(pid) {
		t.Fatalf("suspended shell missing from its job: %+v, %v", members, err)
	}

	handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, pid)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(handle)
	if event, err := windows.WaitForSingleObject(handle, 1000); err != nil || event != uint32(windows.WAIT_TIMEOUT) {
		t.Fatalf("the expired start unexpectedly let the shell exit: event %d, %v", event, err)
	}
}

func TestWindowsStreamsUnicodeCRLFExitAndEnvironment(t *testing.T) {
	t.Setenv("EXECUTION_TEST_SECRET", "synthetic")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "marker"), []byte("selected directory"), 0600); err != nil {
		t.Fatal(err)
	}
	script := strings.Join([]string{
		`$ErrorActionPreference = 'Stop'`,
		`if ($env:EXECUTION_TEST_SECRET -or $env:EXECUTION_TEST_SETTING -ne 'привет' -or -not $env:SystemRoot) { exit 99 }`,
		`if ([Console]::Read() -ne -1) { exit 98 }`,
		`[Console]::WriteLine('café 世界 🌱 ''literal $HOME''')`,
		`[Console]::Write([IO.File]::ReadAllText('marker'))`,
		`[Console]::Error.Write('ошибка 🌱')`,
		`exit 23`,
	}, "\r\n")
	process := startTest(t, context.Background(), Options{
		Script: script, Shell: "powershell", Directory: dir, Timeout: 10 * time.Second,
		OutputLimit: 1024, Environment: []string{"EXECUTION_TEST_SETTING=привет"},
	})
	result, output := process.Wait(), process.Output()
	if result.Status != Failed || result.ExitCode == nil || *result.ExitCode != 23 ||
		output.Stdout != "café 世界 🌱 'literal $HOME'\r\nselected directory" || output.Stderr != "ошибка 🌱" || output.Truncated {
		t.Fatalf("unexpected result %+v and output %+v", result, output)
	}
}

func TestWindowsOutputLimit(t *testing.T) {
	t.Setenv("EXECUTION_TEST_SETTING", "inherit me")
	process := startTest(t, context.Background(), Options{
		Script: `if ($env:EXECUTION_TEST_SETTING -ne 'inherit me') { exit 99 }
[Console]::Write('x' * 32768)
[Console]::Error.Write('y' * 32768)`,
		Directory: t.TempDir(), Timeout: 10 * time.Second, OutputLimit: 1024,
	})
	result, output := process.Wait(), process.Output()
	if result.Status != Succeeded || !output.Truncated || len(output.Stdout)+len(output.Stderr) != 1024 {
		t.Fatalf("unexpected result %+v and output %+v", result, output)
	}
}

func TestWindowsJobTerminatesChildren(t *testing.T) {
	for _, state := range []Status{Succeeded, Cancelled, TimedOut} {
		t.Run(string(state), func(t *testing.T) {
			dir := t.TempDir()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			process := startTest(t, ctx, Options{
				Script: `$ErrorActionPreference = 'Stop'
$child = Start-Process -FilePath (Join-Path $PSHOME 'powershell.exe') -ArgumentList '-NoProfile -NonInteractive -Command Start-Sleep -Seconds 60' -NoNewWindow -PassThru
[Console]::WriteLine($child.Id)
while (-not (Test-Path -LiteralPath 'finish')) { Start-Sleep -Milliseconds 20 }`,
				Directory: dir, Timeout: 10 * time.Second, OutputLimit: 1024,
			})
			var pid uint64
			for {
				out := process.Output().Stdout
				if strings.Contains(out, "\n") {
					var err error
					pid, err = strconv.ParseUint(strings.TrimSpace(out), 10, 32)
					if err != nil {
						t.Fatalf("invalid child PID %q: %v", out, err)
					}
					break
				}
				select {
				case <-process.Done():
					t.Fatalf("child did not start: %+v, %+v", process.Wait(), process.Output())
				case <-time.After(10 * time.Millisecond):
				}
			}
			child, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
			if err != nil {
				t.Fatal(err)
			}
			defer windows.CloseHandle(child)
			if event, err := windows.WaitForSingleObject(child, 0); err != nil || event != uint32(windows.WAIT_TIMEOUT) {
				t.Fatalf("child was not running before shell shutdown: event %d, %v", event, err)
			}
			switch state {
			case Succeeded:
				if err := os.WriteFile(filepath.Join(dir, "finish"), nil, 0600); err != nil {
					t.Fatal(err)
				}
			case Cancelled:
				cancel()
			}
			if result := process.Wait(); result.Status != state || result.Error != "" {
				t.Fatalf("unexpected completion %+v, output %+v", result, process.Output())
			}
			if event, err := windows.WaitForSingleObject(child, 1000); err != nil || event != windows.WAIT_OBJECT_0 {
				t.Fatalf("the job left a live child: event %d, %v", event, err)
			}
		})
	}
}
