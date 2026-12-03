package main

import (
	"context"
	"time"
)

type pairState struct {
	Intent, Phase, Stage string
	Active               bool
}
type result struct {
	Trigger   string `json:"trigger"`
	State     string `json:"state"`
	ElapsedMS int64  `json:"elapsed_ms"`
	Starts    int    `json:"starts"`
	Events    uint64 `json:"events"`
}
type probeOps struct {
	probe func(context.Context) (pairState, error)
	start func(context.Context) error
	wait  func(context.Context) bool
}

func checkPair(ctx context.Context, trigger string, ops probeOps, b *startBudget) (r result) {
	began := time.Now()
	r.Trigger = trigger
	defer func() { r.ElapsedMS = time.Since(began).Milliseconds(); r.Starts = len(b.times) }()
	started := false
	for ctx.Err() == nil {
		s, e := ops.probe(ctx)
		if e != nil {
			r.State = "probe-failed"
			return
		}
		if s.Intent != "ENABLED" {
			r.State = "disabled"
			return
		}
		if s.Active && (s.Phase == "source-linked" || s.Phase == "renderer-linked") && s.Stage == "monitor" {
			r.State = "ready"
			return
		}
		if trigger != "connect" && s.Phase == "recovery-exhausted" {
			r.State = "recovery-exhausted"
			return
		}
		switch s.Phase {
		case "restoring", "failed", "restore-failed", "restore-failed-intent-error", "failed-intent-error":
			r.State = "manual-review"
			return
		}
		if !s.Active && !started {
			if !b.take(s.Intent, time.Now()) {
				r.State = "rate-limited"
				return
			}
			if e = ops.start(ctx); e != nil {
				r.State = "start-failed"
				return
			}
			started = true
		}
		if !ops.wait(ctx) {
			break
		}
	}
	r.State = "not-ready-within-budget"
	return
}
