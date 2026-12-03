package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestHelperRejectsModifiedBinary(t *testing.T) {
	if _, ok := helperPin(); ok {
		t.Fatal("default build admitted a helper")
	}
	previousSHA, previousSize := helperSHA256, helperSize
	t.Cleanup(func() { helperSHA256, helperSize = previousSHA, previousSize })
	helperSHA256, helperSize = fmt.Sprintf("%x", sha256.Sum256([]byte("vetted ELF"))), strconv.Itoa(len("vetted ELF"))
	p := filepath.Join(t.TempDir(), "mic-control")
	if err := os.WriteFile(p, []byte("forged ELF"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := invokeHelper(context.Background(), p, true, func() error { return nil }); !errors.Is(err, errHelperIntegrity) {
		t.Fatalf("error=%v", err)
	}
}

func TestHelperBoundsOutput(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, "/bin/sh", "-c", "while :; do printf 'synthetic data'; done")
	if err := runBounded(ctx, c); !errors.Is(err, errHelperOutput) {
		t.Fatalf("error=%v", err)
	}
}

func TestHelperTimesOut(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	c := exec.CommandContext(ctx, "/bin/sh", "-c", "exec sleep 20")
	if err := runBounded(ctx, c); !errors.Is(err, errHelperTimeout) {
		t.Fatalf("error=%v", err)
	}
}

func TestLifecycleGateFlockAndGracefulStop(t *testing.T) {
	d, err := os.MkdirTemp(".", ".lifecycle-") // AF_UNIX has a short pathname limit.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := os.Chmod(d, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "DISABLED"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := serve(ctx, d, "/nonexistent-test-bus", nil); !errors.Is(err, errDisabled) {
		t.Fatalf("disabled result=%v", err)
	}
	if err := os.Remove(filepath.Join(d, "DISABLED")); err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- serve(ctx, d, "/nonexistent-test-bus", func() { close(ready) }) }()
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal("not ready")
	}
	if err := serve(ctx, d, "/nonexistent-test-bus", nil); !errors.Is(err, errAlreadyRunning) {
		t.Fatalf("parallel result=%v", err)
	}
	if err := stopDaemon(d); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	s, err := readStatus(d)
	if err != nil || s.Running || s.SnapshotValid || s.AppliedKnown {
		t.Fatalf("status=%+v err=%v", s, err)
	}
}
