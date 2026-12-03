package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const durable = "/bkupgrade/data/street-bt-ready-v1"
const runtimeDir = "/run/street-bt-ready-v1"
const stereo = "/bkupgrade/data/street-stereo-v1"
const match = "type='signal',sender='org.bluez',interface='org.freedesktop.DBus.Properties',member='PropertiesChanged',arg0='org.bluez.Device1'"

func privateDir(dir string) error {
	if e := os.Mkdir(dir, 0700); e != nil && !os.IsExist(e) {
		return e
	}
	f, e := os.Lstat(dir)
	if e != nil {
		return e
	}
	st, ok := f.Sys().(*syscall.Stat_t)
	if !ok || !f.IsDir() || f.Mode().Perm() != 0700 || st.Uid != 0 {
		return errors.New("unsafe-dir")
	}
	return nil
}
func verifySelf() error {
	b, e := os.ReadFile(filepath.Join(durable, "MANIFEST"))
	if e != nil {
		return e
	}
	f := strings.Fields(string(b))
	if len(f) != 2 || f[1] != "bt-ready" {
		return errors.New("manifest")
	}
	path := filepath.Join(durable, "bt-ready")
	st, e := os.Lstat(path)
	if e != nil || !st.Mode().IsRegular() {
		return errors.New("binary-type")
	}
	file, e := os.Open(path)
	if e != nil {
		return e
	}
	defer file.Close()
	h := sha256.New()
	if _, e = io.Copy(h, file); e != nil {
		return e
	}
	if hex.EncodeToString(h.Sum(nil)) != f[0] {
		return errors.New("binary-hash")
	}
	return nil
}
func text(path string) string {
	b, e := os.ReadFile(path)
	if e != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// All child output is small, trusted local metadata, never DBus payload.
func cli(ctx context.Context, arg string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, filepath.Join(stereo, "stereoctl"), arg)
	b, e := c.Output()
	if len(b) > 4096 {
		return "", errors.New("output-size")
	}
	return string(b), e
}
func probe(ctx context.Context) (pairState, error) {
	b, err := cli(ctx, "status")
	if ctx.Err() != nil {
		return pairState{}, ctx.Err()
	}
	return parsePairStatus(b, err)
}

func parsePairStatus(b string, err error) (pairState, error) {
	// status rc=1 legitimately reports stopped/waiting. Reject other failures,
	// including a killed/timed-out command that produced partial output.
	if err != nil {
		var x *exec.ExitError
		if !errors.As(err, &x) || x.ExitCode() != 1 {
			return pairState{}, err
		}
	}
	v := map[string]string{}
	invalid := errors.New("status")
	for _, f := range strings.Fields(b) {
		k, val, ok := strings.Cut(f, "=")
		if !ok || k == "" || val == "" || v[k] != "" {
			return pairState{}, invalid
		}
		v[k] = val
	}
	switch v["intent"] {
	case "ENABLED", "STOP", "DISABLED":
	default:
		return pairState{}, invalid
	}
	switch v["phase"] {
	case "idle", "stale", "waiting", "source-linked", "renderer-linked", "restoring", "restored", "failed", "restore-failed", "restore-failed-intent-error", "failed-intent-error", "recovery-exhausted":
	default:
		return pairState{}, invalid
	}
	w, we := strconv.Atoi(v["watchdog"])
	c, ce := strconv.Atoi(v["controller"])
	if we != nil || ce != nil || w < 0 || c < 0 || v["stage"] == "" {
		return pairState{}, invalid
	}
	return pairState{Intent: v["intent"], Phase: v["phase"], Stage: v["stage"], Active: w > 1 || c > 1}, nil
}

func enabled() bool {
	_, err := os.Lstat(filepath.Join(durable, "DISABLED"))
	return os.IsNotExist(err)
}

func wait(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
func monitor(ctx context.Context, events chan<- string) {
	for ctx.Err() == nil {
		c := exec.CommandContext(ctx, "/usr/bin/dbus-monitor", "--system", match)
		pipe, e := c.StdoutPipe()
		if e != nil {
			return
		}
		if e = c.Start(); e != nil {
			if !wait(ctx, 30*time.Second) {
				return
			}
			continue
		}
		scan := bufio.NewScanner(pipe)
		scan.Buffer(make([]byte, 4096), 16384)
		p := new(connectionParser)
		for scan.Scan() {
			if p.line(scan.Text()) {
				select {
				case events <- "connect":
				default:
				}
			}
		}
		// Scanner overflow must not leave the monitor orphaned.
		_ = c.Process.Kill()
		_ = c.Wait()
		if !wait(ctx, 5*time.Second) {
			return
		}
	}
}
func save(r result) error {
	b, e := json.Marshal(r)
	if e != nil {
		return e
	}
	f, e := os.CreateTemp(runtimeDir, ".status-")
	if e != nil {
		return e
	}
	name := f.Name()
	defer os.Remove(name)
	if _, e = f.Write(append(b, '\n')); e != nil {
		f.Close()
		return e
	}
	if e = f.Close(); e != nil {
		return e
	}
	return os.Rename(name, filepath.Join(runtimeDir, "status.json"))
}
func run() error {
	if e := privateDir(runtimeDir); e != nil {
		return e
	}
	f, e := os.OpenFile(filepath.Join(runtimeDir, "lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if e != nil {
		return e
	}
	defer f.Close()
	if e = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); e != nil {
		if e == syscall.EWOULDBLOCK {
			return nil
		}
		return e
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	if e = verifySelf(); e != nil {
		return e
	}
	if _, e = os.Lstat(filepath.Join(runtimeDir, "stop")); !enabled() || !os.IsNotExist(e) {
		return nil
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer cancel()
	if e = os.WriteFile(filepath.Join(runtimeDir, "pid"), []byte(strconv.Itoa(os.Getpid())+"\n"), 0600); e != nil {
		return e
	}
	defer os.Remove(filepath.Join(runtimeDir, "pid"))
	go func() {
		for wait(ctx, time.Second) {
			if _, e := os.Lstat(filepath.Join(runtimeDir, "stop")); !enabled() || !os.IsNotExist(e) {
				cancel()
				return
			}
		}
	}()
	events := make(chan string, 1)
	monitorDone := make(chan struct{})
	go func() { defer close(monitorDone); monitor(ctx, events) }()
	defer func() { cancel(); <-monitorDone }()
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	role := text(filepath.Join(stereo, "ROLE"))
	b := new(startBudget)
	var count uint64
	_ = save(result{State: "listening"})
	ops := probeOps{probe: probe, start: func(ctx context.Context) error {
		if !enabled() {
			return errors.New("disabled")
		}
		_, e := cli(ctx, "boot-start")
		return e
	}, wait: func(ctx context.Context) bool { return wait(ctx, 250*time.Millisecond) }}
	for {
		var trigger string
		select {
		case <-ctx.Done():
			return nil
		case trigger = <-events:
			count++
		case <-ticker.C:
			// Renderer has no BT connection of its own. Re-arm only absent renderer
			// controllers, with the same bounded budget; never restart source/Voice.
			if role != "right" {
				continue
			}
			s, e := probe(ctx)
			if e != nil || s.Intent != "ENABLED" || s.Active {
				continue
			}
			trigger = "renderer-idle"
		}
		c, cancelCheck := context.WithTimeout(ctx, 10*time.Second)
		r := checkPair(c, trigger, ops, b)
		cancelCheck()
		r.Events = count
		if e = save(r); e != nil {
			return e
		}
	}
}
func main() {
	if len(os.Args) != 2 {
		os.Exit(64)
	}
	var e error
	switch os.Args[1] {
	case "_run":
		e = run()
	case "start":
		if !enabled() {
			return
		}
		if e = privateDir(runtimeDir); e == nil {
			e = verifySelf()
		}
		if e == nil {
			e = os.Remove(filepath.Join(runtimeDir, "stop"))
			if os.IsNotExist(e) {
				e = nil
			}
		}
		if e == nil {
			c := exec.Command(filepath.Join(durable, "bt-ready"), "_run")
			c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			e = c.Start()
			if e == nil {
				e = c.Process.Release()
			}
		}
	case "stop":
		if e = privateDir(runtimeDir); e == nil {
			e = os.WriteFile(filepath.Join(runtimeDir, "stop"), []byte("1\n"), 0600)
		}
	case "status":
		fmt.Println(text(filepath.Join(runtimeDir, "status.json")))
		if text(filepath.Join(runtimeDir, "pid")) == "" {
			e = errors.New("not-running")
		}
	default:
		e = errors.New("usage")
	}
	if e != nil {
		fmt.Fprintln(os.Stderr, "bt-ready operation failed")
		os.Exit(1)
	}
}
