//go:build linux || darwin

// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 Peter Mukha

package execution

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStreamsUnicodeExitAndEnvironment(t *testing.T) {
	t.Setenv("RUNNER_TEST_SECRET", "synthetic")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "marker"), []byte("selected directory"), 0600); err != nil {
		t.Fatal(err)
	}
	process := startTest(t, context.Background(), Options{Script: `printf 'café 世界 🌱\n'
cat marker
printf 'error stream' >&2
test -z "$RUNNER_TEST_SECRET" || exit 99
if read -r unwanted; then exit 98; fi
exit 23`, Shell: "sh", Directory: dir, Timeout: 5 * time.Second, OutputLimit: 1024, Environment: []string{"PATH=/usr/bin:/bin"}})
	result, output := process.Wait(), process.Output()
	if result.Status != Failed || result.ExitCode == nil || *result.ExitCode != 23 ||
		output.Stdout != "café 世界 🌱\nselected directory" || output.Stderr != "error stream" || output.Truncated {
		t.Fatalf("unexpected result %+v and output %+v", result, output)
	}
}

func TestCancellationTerminatesChildren(t *testing.T) {
	for _, state := range []Status{Cancelled, TimedOut} {
		t.Run(string(state), func(t *testing.T) {
			dir := t.TempDir()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			started := time.Now()
			process := startTest(t, ctx, Options{Script: `(sleep 2; printf survived > marker) &
printf ready
wait`, Directory: dir, Timeout: time.Second, OutputLimit: 1024})
			for !strings.Contains(process.Output().Stdout, "ready") {
				select {
				case <-process.Done():
					t.Fatal("process never became ready")
				case <-time.After(5 * time.Millisecond):
				}
			}
			if state == Cancelled {
				cancel()
			}
			if result := process.Wait(); result.Status != state || result.Error != "" {
				t.Fatalf("unexpected completion %+v", result)
			}
			time.Sleep(time.Until(started.Add(2200 * time.Millisecond)))
			if _, err := os.Stat(filepath.Join(dir, "marker")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("child escaped normal group cleanup")
			}
		})
	}
}

func TestOutputLimit(t *testing.T) {
	process := startTest(t, context.Background(), Options{Script: `i=0
while [ "$i" -lt 1000 ]; do
    printf abc
    printf def >&2
    i=$((i+1))
done`, Directory: t.TempDir(), Timeout: 5 * time.Second, OutputLimit: 1024})
	result := process.Wait()
	output := process.Output()
	if result.Status != Succeeded || !output.Truncated || len(output.Stdout)+len(output.Stderr) != 1024 {
		t.Fatal("output cap or exit status was incorrect")
	}
}

func TestUnixFileDeliveryPreservesScriptBytes(t *testing.T) {
	process := startTest(t, context.Background(), Options{
		Script: "printf '%s\\n' \"$0\"\nprintf '%s' 'literal $HOME\r\ncafé 🌱'",
		Shell:  "sh", Directory: t.TempDir(), Timeout: 5 * time.Second, OutputLimit: 1024,
	})
	if result, output := process.Wait(), process.Output(); result.Status != Succeeded ||
		output.Stdout != "/dev/fd/3\nliteral $HOME\r\ncafé 🌱" || output.Stderr != "" || output.Truncated {
		t.Fatalf("unexpected result %+v and output %+v", result, output)
	}
}
