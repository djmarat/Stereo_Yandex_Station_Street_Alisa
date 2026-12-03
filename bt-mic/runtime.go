package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

var (
	errDisabled       = errors.New("disabled")
	errAlreadyRunning = errors.New("already_running")
	errRuntime        = errors.New("runtime_failed")
	errUnknownState   = errors.New("bluez_unknown")
)

const (
	statusName   = "status.json"
	lockName     = "daemon.lock"
	controlName  = "stop.sock"
	resyncPeriod = 2 * time.Second
)

type status struct {
	Running          bool   `json:"running"`
	Disabled         bool   `json:"disabled"`
	SnapshotValid    bool   `json:"snapshot_valid"`
	ConnectedSources int    `json:"connected_sources"`
	AppliedKnown     bool   `json:"applied_known"`
	LastAppliedMuted bool   `json:"last_applied_muted"`
	Error            string `json:"error"`
}

func privateDir(dir string) error {
	s, err := os.Lstat(dir)
	if err != nil || !s.IsDir() || s.Mode().Perm() != 0700 {
		return errRuntime
	}
	st, ok := s.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != uint32(os.Geteuid()) {
		return errRuntime
	}
	return nil
}

func mayAct(dir string) error {
	_, err := os.Lstat(filepath.Join(dir, "DISABLED"))
	if err == nil {
		return errDisabled
	}
	if !errors.Is(err, os.ErrNotExist) {
		return errRuntime
	}
	return nil
}

func acquire(dir string) (*os.File, error) {
	fd, err := syscall.Open(filepath.Join(dir, lockName), syscall.O_RDWR|syscall.O_CREAT|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0600)
	if err != nil {
		return nil, errRuntime
	}
	f := os.NewFile(uintptr(fd), lockName)
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, errAlreadyRunning
		}
		return nil, errRuntime
	}
	return f, nil
}

func running(dir string) (bool, error) {
	f, err := acquire(dir)
	if errors.Is(err, errAlreadyRunning) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	_ = f.Close()
	return false, nil
}

func writeStatus(dir string, s status) error {
	f, err := os.CreateTemp(dir, "status-")
	if err != nil {
		return errRuntime
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(s)
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		return errRuntime
	}
	if os.Rename(f.Name(), filepath.Join(dir, statusName)) != nil {
		return errRuntime
	}
	return nil
}

func safeLabel(err error) string {
	if err == nil {
		return "none"
	}
	for _, fixed := range []error{errDisabled, errAlreadyRunning, errRuntime, errUnknownState, errHelperIntegrity, errHelperOutput, errHelperTimeout, errHelperFailed} {
		if errors.Is(err, fixed) {
			return fixed.Error()
		}
	}
	return errRuntime.Error()
}

func readStatus(dir string) (status, error) {
	if err := privateDir(dir); err != nil {
		return status{Error: safeLabel(err)}, err
	}
	active, err := running(dir)
	if err != nil {
		return status{Error: safeLabel(err)}, err
	}
	gate := mayAct(dir)
	s := status{Running: active, Disabled: gate != nil, Error: safeLabel(gate)}
	if !active || gate != nil {
		return s, nil
	}
	f, err := os.Open(filepath.Join(dir, statusName))
	if err != nil {
		return status{Running: true, Error: "bluez_unknown"}, nil
	}
	defer f.Close()
	if json.NewDecoder(io.LimitReader(f, 4096)).Decode(&s) != nil || !s.Running {
		return status{Running: true, Error: "bluez_unknown"}, nil
	}
	switch s.Error {
	case "none", "bluez_unknown", "disabled", "runtime_failed", "helper_integrity", "helper_output", "helper_timeout", "helper_failed":
	default:
		s.Error = errRuntime.Error()
	}
	return s, nil
}

func serve(parent context.Context, dir, busSocket string, ready func()) error {
	if err := privateDir(dir); err != nil {
		return err
	}
	if err := mayAct(dir); err != nil {
		return err
	}
	lock, err := acquire(dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := mayAct(dir); err != nil {
		return err
	}
	addr := filepath.Join(dir, controlName)
	if err := os.Remove(addr); err != nil && !errors.Is(err, os.ErrNotExist) {
		return errRuntime
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: addr, Net: "unix"})
	if err != nil {
		return errRuntime
	}
	defer listener.Close()
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	go func() {
		c, e := listener.AcceptUnix()
		cancel()
		if e == nil {
			_ = c.Close()
		}
	}()
	go func() {
		t := time.NewTicker(200 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if mayAct(dir) != nil {
					cancel()
					return
				}
			}
		}
	}()
	current := status{Running: true, Error: errUnknownState.Error()}
	if err := writeStatus(dir, current); err != nil {
		return err
	}
	defer func() {
		gate := mayAct(dir)
		_ = writeStatus(dir, status{Disabled: gate != nil, Error: safeLabel(gate)})
	}()
	if ready != nil {
		ready()
	}
	return watch(ctx, dir, busSocket, current)
}

func watch(ctx context.Context, dir, socket string, last status) error {
	var w *blueZBus
	defer func() {
		if w != nil {
			w.close()
		}
	}()
	var p policy
	var retryAfter time.Time
	var previousFailure error
	ticker := time.NewTicker(resyncPeriod)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if w != nil && !w.conn.Connected() {
			w.close()
			w = nil
		}
		if w == nil {
			w, _ = openBlueZ(ctx, socket)
		}
		s := status{Running: true, Error: errUnknownState.Error()}
		if w != nil {
			count := w.snapshot(ctx)
			if count >= 0 && ctx.Err() == nil {
				s.SnapshotValid = true
				s.ConnectedSources = count
				actionErr := p.observe(count, func(mute bool) error {
					if time.Now().Before(retryAfter) {
						return previousFailure
					}
					err := invokeHelper(ctx, filepath.Join(dir, "mic-control"), mute, func() error {
						if ctx.Err() != nil || !w.conn.Connected() || len(w.events) > 0 {
							return errUnknownState
						}
						return mayAct(dir)
					})
					previousFailure = err
					if err != nil && !errors.Is(err, errUnknownState) {
						retryAfter = time.Now().Add(resyncPeriod)
					}
					return err
				})
				s.Error = safeLabel(actionErr)
				if errors.Is(actionErr, errUnknownState) {
					s.SnapshotValid = false
					s.ConnectedSources = 0
				}
			}
		}
		s.AppliedKnown = p.applied
		s.LastAppliedMuted = p.applied && p.muted
		if s != last {
			if err := writeStatus(dir, s); err != nil {
				return err
			}
			last = s
		}
		var events eventQueue
		var lost <-chan struct{}
		if w != nil {
			events = w.events
			lost = w.conn.Context().Done()
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		case <-lost:
		case <-events:
			timer := time.NewTimer(125 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil
			case <-timer.C:
			}
		}
	}
	return nil
}

func stopDaemon(dir string) error {
	if err := privateDir(dir); err != nil {
		return err
	}
	deadline := time.Now().Add(5 * time.Second)
	sent := false
	for time.Now().Before(deadline) {
		live, err := running(dir)
		if err != nil || !live {
			return err
		}
		if !sent {
			c, err := net.DialTimeout("unix", filepath.Join(dir, controlName), 150*time.Millisecond)
			if err == nil {
				sent = true
				_ = c.Close()
			}
		}
		time.Sleep(40 * time.Millisecond)
	}
	return errRuntime
}
