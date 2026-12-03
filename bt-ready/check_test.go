package main

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestPeriodicDoesNotResetRecoveryCap(t *testing.T) {
	calls := 0
	ops := probeOps{probe: func(context.Context) (pairState, error) {
		return pairState{Intent: "ENABLED", Phase: "recovery-exhausted"}, nil
	}, start: func(context.Context) error { calls++; return nil }, wait: func(context.Context) bool { return false }}
	r := checkPair(context.Background(), "renderer-idle", ops, new(startBudget))
	if r.State != "recovery-exhausted" || calls != 0 {
		t.Fatal(r, calls)
	}
}

func TestCheckReadyNeverRestarts(t *testing.T) {
	calls := 0
	ops := probeOps{probe: func(context.Context) (pairState, error) {
		return pairState{Intent: "ENABLED", Phase: "source-linked", Stage: "monitor", Active: true}, nil
	}, start: func(context.Context) error { calls++; return nil }}
	r := checkPair(context.Background(), "connect", ops, new(startBudget))
	if r.State != "ready" || calls != 0 {
		t.Fatalf("%+v starts=%d", r, calls)
	}
}
func TestCheckRespectsManualIntentAndProbeFailure(t *testing.T) {
	for _, intent := range []string{"STOP", "DISABLED", ""} {
		ops := probeOps{probe: func(context.Context) (pairState, error) { return pairState{Intent: intent}, nil }, start: func(context.Context) error { t.Fatal("overrode manual stop"); return nil }}
		if r := checkPair(context.Background(), "connect", ops, new(startBudget)); r.State != "disabled" {
			t.Fatal(r)
		}
	}
	ops := probeOps{probe: func(context.Context) (pairState, error) { return pairState{}, errors.New("probe") }, start: func(context.Context) error { t.Fatal("started on unreadable state"); return nil }}
	if r := checkPair(context.Background(), "connect", ops, new(startBudget)); r.State != "probe-failed" {
		t.Fatal(r)
	}
}
func TestStoppedControllerStartsOnceAndWaitsForLink(t *testing.T) {
	calls := 0
	probes := 0
	ops := probeOps{probe: func(context.Context) (pairState, error) {
		probes++
		if probes >= 3 {
			return pairState{Intent: "ENABLED", Phase: "renderer-linked", Stage: "monitor", Active: true}, nil
		}
		return pairState{Intent: "ENABLED"}, nil
	}, start: func(context.Context) error { calls++; return nil }, wait: func(context.Context) bool { return true }}
	r := checkPair(context.Background(), "connect", ops, new(startBudget))
	if r.State != "ready" || calls != 1 {
		t.Fatalf("%+v starts=%d", r, calls)
	}
}
func TestStopDuringWaitDoesNotStartAgain(t *testing.T) {
	n := 0
	calls := 0
	ops := probeOps{probe: func(context.Context) (pairState, error) {
		n++
		if n == 1 {
			return pairState{Intent: "ENABLED"}, nil
		}
		return pairState{Intent: "STOP"}, nil
	}, start: func(context.Context) error { calls++; return nil }, wait: func(context.Context) bool { return true }}
	r := checkPair(context.Background(), "connect", ops, new(startBudget))
	if r.State != "disabled" || calls != 1 {
		t.Fatal(r, calls)
	}
}
func TestSlowRecoveryIsNotReportedReady(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	ops := probeOps{probe: func(context.Context) (pairState, error) { return pairState{Intent: "ENABLED", Active: true}, nil }, wait: func(ctx context.Context) bool { <-ctx.Done(); return false }}
	if r := checkPair(ctx, "connect", ops, new(startBudget)); r.State != "not-ready-within-budget" {
		t.Fatal(r)
	}
}

func TestRecoveryFaultsAreNotRearmed(t *testing.T) {
	for _, phase := range []string{"restoring", "failed", "restore-failed", "restore-failed-intent-error", "failed-intent-error"} {
		ops := probeOps{probe: func(context.Context) (pairState, error) {
			return pairState{Intent: "ENABLED", Phase: phase}, nil
		}, start: func(context.Context) error { t.Fatal("re-armed", phase); return nil }}
		if r := checkPair(context.Background(), "connect", ops, new(startBudget)); r.State != "manual-review" {
			t.Fatalf("phase=%s result=%+v", phase, r)
		}
	}
}
