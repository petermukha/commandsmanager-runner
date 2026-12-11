// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 Peter Mukha

package execution

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

func systemShells() []Shell {
	directory, err := windows.GetSystemDirectory()
	if err != nil {
		return nil
	}
	return []Shell{{"powershell", filepath.Join(directory, "WindowsPowerShell", "v1.0", "powershell.exe")}}
}

func shellCommand(shell Shell, options Options) *exec.Cmd {
	// Windows PowerShell takes an encoded UTF-16LE command, avoiding Windows
	// command-line quoting ambiguities for multiline scripts.
	elements := utf16.Encode([]rune("[Console]::OutputEncoding = [System.Text.UTF8Encoding]::new($false)\n" + options.Script))
	data := make([]byte, len(elements)*2)
	for index, element := range elements {
		binary.LittleEndian.PutUint16(data[index*2:], element)
	}
	cmd := exec.Command(shell.Path, "-NoLogo", "-NoProfile", "-NonInteractive", "-EncodedCommand", base64.StdEncoding.EncodeToString(data))
	cmd.Dir = options.Directory
	cmd.Env = options.Environment
	return cmd
}

func (p Program) startTree(ctx context.Context, _ context.CancelFunc, deadline time.Time, cmd *exec.Cmd) (func() error, error) {
	failed := errors.New("could not start the shell inside a Windows job")
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, failed
	}
	limits := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		windows.CloseHandle(job)
		return nil, failed
	}

	// Start suspended so the shell cannot create a child before job assignment.
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_SUSPENDED | windows.CREATE_NO_WINDOW}
	if err := checkStart(ctx, deadline); err != nil {
		windows.CloseHandle(job)
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		windows.CloseHandle(job)
		return nil, failed
	}
	if err := assignAndResume(ctx, deadline, job, uint32(cmd.Process.Pid)); err != nil {
		windows.CloseHandle(job)
		_ = cmd.Process.Kill()
		go cmd.Wait()
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		return nil, failed
	}
	return func() error { return windows.CloseHandle(job) }, nil
}

func assignAndResume(ctx context.Context, deadline time.Time, job windows.Handle, pid uint32) error {
	process, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(process)
	if err := windows.AssignProcessToJobObject(job, process); err != nil {
		return err
	}
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(snapshot)
	entry := windows.ThreadEntry32{}
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err := windows.Thread32First(snapshot, &entry); err == nil; err = windows.Thread32Next(snapshot, &entry) {
		if entry.OwnerProcessID != pid {
			continue
		}
		thread, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, entry.ThreadID)
		if err != nil {
			return err
		}
		defer windows.CloseHandle(thread)
		// Once resumed, PowerShell can execute the encoded script immediately.
		if err := checkStart(ctx, deadline); err != nil {
			return err
		}
		count, err := windows.ResumeThread(thread)
		if err == nil && count != 1 {
			return errors.New("unexpected shell thread suspend count")
		}
		return err
	}
	return errors.New("suspended shell thread was unavailable")
}
