// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 Peter Mukha

package execution

import (
	"context"
	"errors"
	"testing"
	"time"
)

func startTest(t *testing.T, ctx context.Context, options Options) *Process {
	t.Helper()
	program, err := Prepare(options)
	if err != nil {
		t.Fatal(err)
	}
	process, err := program.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return process
}

func TestExpiredStartDeadline(t *testing.T) {
	program, err := Prepare(Options{Script: "echo synthetic", Directory: t.TempDir(), Timeout: time.Second, OutputLimit: 1024})
	if err != nil {
		t.Fatal(err)
	}
	if process, err := program.StartBefore(context.Background(), time.Now().Add(-time.Second)); process != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("an expired deadline permitted a start")
	}
}
