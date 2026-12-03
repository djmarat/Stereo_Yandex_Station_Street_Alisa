package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	durable     = "/bkupgrade/data/street-stereo-v1"
	control     = "/run/street-stereo-control-v1"
	runtimePath = "/run/street-stereo-runtime-v1"
	teePath     = "/run/street-bt-pcm-tee"
	voicePath   = "/bkupgrade/data/street-alisa-port-v1"
	voiceHook   = "/etc/init.d/S99alisa-port"
	mediaExe    = "/system/vendor/quasar/maind"
	streamPort  = 17044
)

type service struct {
	d, r, stage, tee, b, hook, proc, sys, role, boot string
	mediaPath                                        string
	qPath                                            string
	launcherPath                                     string
	stockProbe                                       func() bool
	voiceFixture                                     *voiceProbe // only set by offline fixtures
	filter                                           func(...string) (string, error)
	signalGroup                                      func(int, syscall.Signal) error
	mount, detachMount                               func(string, string) error
}

func actual() *service {
	return &service{d: durable, r: control, stage: runtimePath, tee: teePath, b: voicePath, hook: voiceHook, proc: "/proc", sys: "/sys", mediaPath: mediaExe, qPath: "/system/vendor/quasar/q", launcherPath: "/system/vendor/quasar/quasar_launcher2", filter: liveFilter, signalGroup: syscall.Kill, mount: bind, detachMount: func(_, dst string) error { return unmount(dst) }}
}
func p(parts ...string) string { return filepath.Join(parts...) }
func exists(path string) bool  { _, e := os.Lstat(path); return !os.IsNotExist(e) }
func text(path string) string  { b, _ := read(path, 4096); return strings.TrimSpace(string(b)) }
func require(ok bool, label string) error {
	if !ok {
		return errors.New(label)
	}
	return nil
}
func read(path string, n int64) ([]byte, error) {
	f, e := os.Open(path)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	st, e := f.Stat()
	if e != nil || !st.Mode().IsRegular() {
		return nil, errors.New("not-regular")
	}
	b, e := io.ReadAll(io.LimitReader(f, n+1))
	if int64(len(b)) > n {
		return nil, errors.New("read-limit")
	}
	return b, e
}
func same(a, b string) bool {
	x, e := os.Stat(a)
	y, f := os.Stat(b)
	return e == nil && f == nil && os.SameFile(x, y)
}
func sum(b []byte) string { x := sha256.Sum256(b); return hex.EncodeToString(x[:]) }
func digest(path string) string {
	b, e := read(path, 64<<20)
	if e != nil {
		return ""
	}
	return sum(b)
}
func syncDir(path string) error {
	f, e := os.Open(path)
	if e != nil {
		return e
	}
	defer f.Close()
	return f.Sync()
}
func atomic(path string, data []byte, persist bool) error {
	// There is only one writer per named field, serialized by a lock or phase.
	tmp := path + ".new"
	f, e := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, 0600)
	if e != nil {
		return e
	}
	defer os.Remove(tmp)
	_, e = f.Write(data)
	if e == nil && persist {
		e = f.Sync()
	}
	ce := f.Close()
	if e == nil {
		e = ce
	}
	if e == nil {
		e = os.Rename(tmp, path)
	}
	if e == nil && persist {
		e = syncDir(filepath.Dir(path))
	}
	return e
}
func checkPrivate(path string) error {
	st, e := os.Lstat(path)
	if e != nil {
		return e
	}
	ss, ok := st.Sys().(*syscall.Stat_t)
	return require(ok && st.IsDir() && st.Mode().Perm() == 0700 && int(ss.Uid) == os.Geteuid(), "private-dir")
}
func (s *service) setup(create bool) error {
	if os.Geteuid() != 0 {
		return errors.New("root-required")
	}
	st, e := os.Lstat(s.d)
	if e != nil || !st.IsDir() || st.Mode().Perm()&0022 != 0 || st.Sys().(*syscall.Stat_t).Uid != 0 {
		return errors.New("package-permissions")
	}
	s.role = text(p(s.d, "ROLE"))
	if s.role != "old" && s.role != "right" {
		return errors.New("role")
	}
	s.boot = text(p(s.proc, "sys/kernel/random/boot_id"))
	if !validBoot(s.boot) {
		return errors.New("boot-id")
	}
	if !s.ramSafe() {
		return errors.New("tmpfs-or-swap")
	}
	if !create && !exists(s.r) {
		return nil
	}
	if e := os.Mkdir(s.r, 0700); e != nil && !os.IsExist(e) {
		return errors.New("runtime-create")
	}
	return checkPrivate(s.r)
}
func validBoot(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
		} else if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}
func (s *service) ramSafe() bool {
	mounts, e := read(p(s.proc, "mounts"), 128<<10)
	if e != nil {
		return false
	}
	run := false
	for _, line := range strings.Split(string(mounts), "\n") {
		f := strings.Fields(line)
		if len(f) >= 3 && f[1] == "/run" {
			run = f[2] == "tmpfs"
		}
	}
	swaps, e := read(p(s.proc, "swaps"), 16<<10)
	return run && e == nil && len(strings.Split(strings.TrimSpace(string(swaps)), "\n")) == 1 && bytes.HasPrefix(swaps, []byte("Filename"))
}
func takeLock(path string, blocking bool) (*os.File, error) {
	f, e := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if e != nil {
		return nil, e
	}
	opt := syscall.LOCK_EX
	if !blocking {
		opt |= syscall.LOCK_NB
	}
	if e = syscall.Flock(int(f.Fd()), opt); e != nil {
		f.Close()
		return nil, e
	}
	return f, nil
}
func (s *service) lock(name string, blocking bool) (*os.File, error) {
	return takeLock(p(s.r, name+".lock"), blocking)
}
func (s *service) intent() string {
	switch text(p(s.d, "intent")) {
	case "ENABLED":
		return "ENABLED"
	case "STOP":
		return "STOP"
	default:
		return "DISABLED"
	}
}
func (s *service) setIntent(v string) error { return atomic(p(s.d, "intent"), []byte(v+"\n"), true) }
func (s *service) phase(v string) error     { return atomic(p(s.r, "phase"), []byte(v+"\n"), false) }
func (s *service) intentFault() error {
	l, e := s.lock("intent", true)
	if e != nil {
		return e
	}
	defer l.Close()
	if s.intent() == "ENABLED" && !s.shuttingDown() {
		return s.setIntent("STOP")
	}
	return nil
}
func (s *service) hasTxn() bool { return exists(p(s.r, "txn")) }
func (s *service) latchPhase(label string) error {
	if e := s.intentFault(); e != nil {
		label += "-intent-error"
	}
	return s.phase(label)
}

type ident struct {
	Boot string
	PID  int
	Tick uint64
}

func procTick(b []byte) uint64 {
	i := bytes.LastIndexByte(b, ')')
	if i < 0 {
		return 0
	}
	f := strings.Fields(string(b[i+1:]))
	if len(f) < 20 || f[0] == "Z" || f[0] == "X" {
		return 0
	}
	n, _ := strconv.ParseUint(f[19], 10, 64)
	return n
}
func (s *service) pid(pid int) ident {
	if pid <= 1 {
		return ident{}
	}
	b, e := read(p(s.proc, strconv.Itoa(pid), "stat"), 8192)
	if e != nil {
		return ident{}
	}
	n := procTick(b)
	if n == 0 {
		return ident{}
	}
	return ident{s.boot, pid, n}
}
func (s *service) alive(id ident) bool {
	return id.PID > 1 && id.Tick != 0 && id.Boot == s.boot && s.pid(id.PID) == id
}
func (s *service) saveID(name string, id ident) error {
	if !s.alive(id) {
		return errors.New("identity")
	}
	b, _ := json.Marshal(id)
	return atomic(p(s.r, name+".id"), b, false)
}
func (s *service) loadID(name string) ident {
	var id ident
	b, e := read(p(s.r, name+".id"), 1024)
	if e == nil {
		_ = json.Unmarshal(b, &id)
	}
	return id
}
func (s *service) validExe(id ident, path string) bool {
	return s.alive(id) && same(p(s.proc, strconv.Itoa(id.PID), "exe"), path)
}
func command(limit time.Duration, env []string, path string, args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	return withEnv(exec.CommandContext(ctx, path, args...), env).Run()
}

// exec.Cmd has no environment setter; return the same command for easy use.
func withEnv(cmd *exec.Cmd, env []string) *exec.Cmd {
	cmd.Env = append([]string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "LC_ALL=C", "HOME=/nonexistent", "TMPDIR=/run"}, env...)
	return cmd
}
func (s *service) voiceReady() bool {
	return s.voiceStatus() == "ready"
}

var errDeadline = errors.New("deadline")

func until(timeout, interval time.Duration, fn func() (bool, error)) error {
	deadline := time.Now().Add(timeout)
	for {
		ok, e := fn()
		if e != nil {
			return e
		}
		if ok {
			return nil
		}
		if !time.Now().Before(deadline) {
			return errDeadline
		}
		time.Sleep(interval)
	}
}
func (s *service) memSafe() bool {
	b, e := read(p(s.proc, "meminfo"), 32<<10)
	if e != nil {
		return false
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) == 3 && f[0] == "MemAvailable:" {
			n, e := strconv.Atoi(f[1])
			return e == nil && n > 16000 && f[2] == "kB"
		}
	}
	return false
}
func (s *service) network() bool {
	mac, ip := sourceMAC, sourceIP
	if s.role == "right" {
		mac, ip = rightMAC, rightIP
	}
	if text(p(s.sys, "class/net/wlan0/address")) != mac {
		return false
	}
	it, e := net.InterfaceByName("wlan0")
	if e != nil || it.Flags&net.FlagUp == 0 {
		return false
	}
	a, e := it.Addrs()
	if e != nil {
		return false
	}
	n := 0
	for _, v := range a {
		addr, _, e := net.ParseCIDR(v.String())
		if e == nil && addr.To4() != nil {
			if addr.String() != ip {
				return false
			}
			n++
		}
	}
	return n == 1
}
func nonce() (string, error) {
	f, e := os.Open("/dev/urandom")
	if e != nil {
		return "", e
	}
	defer f.Close()
	var b [8]byte
	for i := 0; i < 4; i++ {
		if _, e = io.ReadFull(f, b[:]); e != nil {
			return "", e
		}
		v := binary.LittleEndian.Uint64(b[:])
		if v != 0 {
			return strconv.FormatUint(v, 10), nil
		}
	}
	return "", errors.New("nonce")
}

type steps interface{ Do(string) error }

func startup(role string, s steps) error {
	seq := []string{"voice", "prepare", "client", "ready"}
	if role == "old" {
		seq = []string{"voice", "prepare", "server", "bridge", "peer", "takeover", "changed-voice", "client", "ready"}
	}
	for _, step := range seq {
		if e := s.Do(step); e != nil {
			return fmt.Errorf("%s: %w", step, e)
		}
	}
	return nil
}

func (s *service) runCLI(op string) error {
	if op == "voice-status-native" {
		verdict := s.voiceStatus()
		fmt.Println(verdict)
		return require(verdict == "ready", "voice-not-ready")
	}
	if op == "boot-start" && s.intent() != "ENABLED" {
		return nil
	}
	if e := s.setup(op != "status"); e != nil {
		return e
	}
	switch op {
	case "boot-start":
		if s.shuttingDown() {
			return nil
		}
		return s.detach("_watch")
	case "shutdown":
		return s.shutdown()
	case "enable", "start", "stop", "disable":
		l, e := s.lock("intent", true)
		if e != nil {
			return e
		}
		if op == "stop" || op == "disable" {
			v := "STOP"
			if op == "disable" || s.intent() == "DISABLED" {
				v = "DISABLED"
			}
			e = s.setIntent(v)
			l.Close()
			if e != nil {
				return e
			}
			// If the watchdog itself died, explicit stop can attempt recovery.
			return s.detach("_recover")
		}
		guard, ge := s.lock("service", false)
		if ge == nil {
			guard.Close()
		} else if ge != syscall.EWOULDBLOCK && ge != syscall.EAGAIN {
			l.Close()
			return ge
		}
		if ge != nil {
			l.Close()
			if s.intent() != "ENABLED" {
				return errors.New("cleanup-in-progress")
			}
			return nil
		}
		if op == "start" && s.intent() == "DISABLED" {
			l.Close()
			return errors.New("disabled-use-enable")
		}
		if s.shuttingDown() {
			l.Close()
			return errors.New("shutdown-in-progress")
		}
		if e = s.preflightACL(); e != nil {
			l.Close()
			return e
		}
		if op == "enable" {
			e = s.setIntent("ENABLED")
			l.Close()
			return e
		}
		e = s.setIntent("ENABLED")
		l.Close()
		if e != nil {
			return e
		}
		return s.detach("_watch")
	case "status":
		phase := text(p(s.r, "phase"))
		switch phase {
		case "waiting", "source-linked", "renderer-linked", "restoring", "restored", "failed", "restore-failed", "restore-failed-intent-error", "failed-intent-error", "recovery-exhausted":
		default:
			phase = "idle"
		}
		g, w := s.loadID("watchdog"), s.loadID("controller")
		ga, wa := s.alive(g), s.alive(w)
		if linked(phase) && s.shuttingDown() {
			phase = "restoring"
		} else if linked(phase) && !(ga && wa) {
			phase = "stale"
		}
		if !ga {
			g = ident{}
		}
		if !wa {
			w = ident{}
		}
		stage := text(p(s.r, "stage"))
		switch stage {
		case "voice", "prepare", "server", "bridge", "peer", "takeover", "changed-voice", "client", "ready", "monitor", "client-reconnecting", "generation-or-session", "bad-capture-rate", "source-health", "voice-not-ready", "link-loss", "health", "stats-not-ready", "capture-disabled", "peer-wait", "acl-health":
		default:
			stage = failureLabel(stage)
		}
		fmt.Printf("role=%s intent=%s phase=%s stage=%s boot=%s watchdog=%d watchdog_tick=%d controller=%d controller_tick=%d transaction=%t failure=%s\n", s.role, s.intent(), phase, stage, s.boot, g.PID, g.Tick, w.PID, w.Tick, s.hasTxn(), failureLabel(text(p(s.r, "failure"))))
		if linked(phase) && s.intent() == "ENABLED" {
			return nil
		}
		return errors.New("not-ready")
	default:
		return errors.New("usage: stereoctl enable|start|status|stop|disable")
	}
}
func (s *service) detach(op string) error {
	c := withEnv(exec.Command(p(s.d, "stereoctl"), op), nil)
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if e := c.Start(); e != nil {
		return e
	}
	return c.Process.Release()
}
func stopGroup(pid int, grace time.Duration) {
	if pid <= 1 {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	time.Sleep(grace)
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}
func supervise(c *exec.Cmd, interval, grace time.Duration, check func() bool) (error, bool) {
	return superviseRegistered(c, interval, grace, check, nil, nil)
}
func superviseRegistered(c *exec.Cmd, interval, grace time.Duration, check func() bool, register func(int) error, stopRegistered func() error) (error, bool) {
	// The read end indicates controller exit even after SIGKILL. The unreaped
	// controller remains a PID/PGID anchor until after both group signals.
	r, w, e := os.Pipe()
	if e != nil {
		return e, true
	}
	defer r.Close()
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.ExtraFiles = []*os.File{w}
	var gateRead, gateWrite *os.File
	if register != nil {
		gateRead, gateWrite, e = os.Pipe()
		if e != nil {
			_ = w.Close()
			return e, true
		}
		defer gateRead.Close()
		defer gateWrite.Close()
		c.ExtraFiles = append(c.ExtraFiles, gateRead)
	}
	e = c.Start()
	_ = w.Close()
	if e != nil {
		return e, true
	}
	var regErr error
	if register != nil {
		_ = gateRead.Close()
		regErr = register(c.Process.Pid)
		if regErr == nil {
			_, regErr = gateWrite.Write([]byte{1})
		}
		_ = gateWrite.Close()
	}
	done := make(chan struct{})
	go func() { _, _ = io.Copy(io.Discard, r); close(done) }()
	t := time.NewTicker(interval)
	defer t.Stop()
wait:
	for {
		select {
		case <-done:
			break wait
		case <-t.C:
			if !check() {
				break wait
			}
		}
	}
	var stopErr error
	if register == nil {
		stopGroup(c.Process.Pid, grace)
	} else if regErr == nil {
		// The committed group must pass the same identity checks as crash
		// recovery before either TERM or KILL. An uncommitted child closed
		// the gate without starting any workers and exits on its own.
		stopErr = stopRegistered()
	}
	waited := make(chan error, 1)
	go func() { waited <- c.Wait() }()
	select {
	case e = <-waited:
		if regErr != nil {
			return regErr, true
		}
		if stopErr != nil {
			return stopErr, true
		}
		return e, true
	case <-time.After(5 * time.Second):
		return errors.New("controller-reap"), false
	}
}
func linked(phase string) bool { return phase == "source-linked" || phase == "renderer-linked" }

func (s *service) shuttingDown() bool { return text(p(s.r, "shutdown")) == s.boot }
func (s *service) markShutdown() error {
	l, e := s.lock("intent", true)
	if e != nil {
		return e
	}
	defer l.Close()
	return atomic(p(s.r, "shutdown"), []byte(s.boot+"\n"), false)
}
func (s *service) shutdown() error {
	if e := s.markShutdown(); e != nil {
		return e
	}
	// A synchronous shutdown hook gives the current lease time to finish rollback.
	return until(350*time.Second, time.Second, func() (bool, error) {
		l, e := s.lock("service", false)
		if lockBusy(e) {
			return false, nil
		}
		if e != nil {
			return false, e
		}
		defer l.Close()
		return true, s.recoverTransportAndVoice()
	})
}
func lockBusy(e error) bool { return e == syscall.EWOULDBLOCK || e == syscall.EAGAIN }

func (s *service) watch(recoverOnly bool) error { return s.watchFor(recoverOnly, ident{}) }
func (s *service) watchFor(recoverOnly bool, expected ident) error {
	lease, e := s.lock("service", expected.PID != 0)
	if lockBusy(e) {
		return nil
	}
	if e != nil {
		return e
	}
	defer lease.Close()
	if expected.PID != 0 {
		if s.loadID("watchdog") != expected {
			return nil
		}
		if !s.shuttingDown() {
			_ = s.intentFault()
		}
	}
	if recoverOnly || s.dirty() {
		wasDirty := s.dirty()
		if e = s.recoverTransportAndVoice(); e != nil {
			return e
		}
		if recoverOnly {
			return nil
		}
		if wasDirty && !s.shuttingDown() {
			_ = s.latchPhase("failed")
			return errors.New("recovered-stale-attempt")
		}
	}
	if s.intent() != "ENABLED" || s.shuttingDown() {
		return nil
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer signal.Stop(sig)
	stopping := false
	keepRunning := func() bool {
		select {
		case <-sig:
			stopping = true
			_ = s.markShutdown()
		default:
		}
		return !stopping && !s.shuttingDown() && s.intent() == "ENABLED"
	}
	if e = s.startRescue(); e != nil {
		_ = s.latchPhase("failed")
		return e
	}
	// The rescue stays in this session (outside the controller PGID) across retries.
	sourceRetries := 0
	for attempt := 0; keepRunning(); attempt++ {
		if e = s.phase("waiting"); e != nil {
			return e
		}
		_ = os.Remove(p(s.r, "stage"))
		began := time.Now()
		lastPulse := began
		pulse := ""
		c := withEnv(exec.Command(p(s.d, "stereoctl"), "_controller"), nil)
		e, reaped := superviseRegistered(c, time.Second, 2*time.Second, func() bool {
			if !keepRunning() || !s.validExe(s.loadID("rescue"), p(s.d, "stereoctl")) {
				return false
			}
			if !linked(text(p(s.r, "phase"))) {
				return time.Since(began) < 480*time.Second
			}
			next := text(p(s.r, "pulse"))
			if next != "" && next != pulse {
				pulse = next
				lastPulse = time.Now()
			}
			return time.Since(lastPulse) < 40*time.Second
		}, func(pid int) error {
			g, e := s.groupInfo(pid)
			if e != nil || g.parent != os.Getpid() || g.group != pid || g.session != os.Getpid() {
				return errors.New("child-group-registration")
			}
			return s.saveID("controller", g.id)
		}, s.stopOwnedGroup)
		if !reaped {
			_ = s.latchPhase("restore-failed")
			return errors.New("process-group-stuck")
		}
		retry := retryableExit(e)
		if re := s.recoverAttempt(); re != nil {
			_ = s.phase("restore-failed")
			if keepRunning() {
				_ = s.latchPhase("restore-failed")
			}
			return re
		}
		if !keepRunning() {
			break
		}
		if exhaustedExit(e) {
			_ = s.phase("recovery-exhausted")
			break
		}
		if !retry {
			_ = s.latchPhase("failed")
			_ = s.clearWatchIDs()
			return errors.New("controller-failed")
		}
		if !s.prepareRetry(attempt, &sourceRetries) {
			break
		}
		for n := 0; n < retrySeconds(attempt) && keepRunning(); n++ {
			time.Sleep(time.Second)
		}
	}
	return s.clearWatchIDs()
}

// A source disappearance can use the existing retryable exit channel, but
// never consumes more than three retries per activation (and still subject
// to the pre-existing total of six full attempts).
func (s *service) prepareRetry(attempt int, sourceRetries *int) bool {
	if s.intent() != "ENABLED" || s.shuttingDown() {
		return false
	}
	source := sourceDisappearance(text(p(s.r, "stage")))
	if attempt >= 5 || (source && *sourceRetries >= 3) {
		_ = s.phase("recovery-exhausted")
		return false
	}
	if s.phase("waiting") != nil {
		return false
	}
	if source {
		(*sourceRetries)++
	} else {
		_ = atomic(p(s.r, "stage"), []byte("peer-wait"), false)
	}
	return true
}

func retrySeconds(attempt int) int { return min(120, 15<<min(3, attempt)) }
func controllerExit(e error, code int) bool {
	var x *exec.ExitError
	return errors.As(e, &x) && x.ExitCode() == code
}
func retryableExit(e error) bool { return controllerExit(e, 75) }
func exhaustedExit(e error) bool { return controllerExit(e, 76) }
func (s *service) dirty() bool {
	return s.hasTxn() || exists(p(s.r, "acl")) || exists(p(s.r, "controller.id")) || s.owns(s.stage) || s.owns(s.tee)
}
func (s *service) recoverAttempt() error {
	if e := s.stopOwnedGroup(); e != nil {
		return e
	}
	if e := s.removeACL(); e != nil {
		// The transport is gone; still restore Voice, but keep the ACL journal and
		// forbid another attempt. No tampered/foreign rule is removed.
		return errors.Join(e, s.restore())
	}
	if e := s.restore(); e != nil {
		return e
	}
	for _, name := range []string{"client", "bridge", "server", "controller"} {
		if e := removeID(s, name); e != nil {
			return e
		}
	}
	return nil
}
func (s *service) clearWatchIDs() error {
	// Clear the watchdog identity last: a surviving rescue can still match it.
	return errors.Join(removeID(s, "rescue"), removeID(s, "watchdog"))
}
func (s *service) recoverTransportAndVoice() error {
	if e := s.recoverAttempt(); e != nil {
		if s.shuttingDown() {
			_ = s.phase("restore-failed")
		} else {
			_ = s.latchPhase("restore-failed")
		}
		return e
	}
	return s.clearWatchIDs()
}
func main() {
	if !liveConfigured() {
		fmt.Fprintln(os.Stderr, "stereoctl: local station configuration required; see permanent/README.md")
		os.Exit(78)
	}
	syscall.Umask(0077)
	if e := syscall.Setrlimit(syscall.RLIMIT_CORE, &syscall.Rlimit{}); e != nil {
		os.Exit(1)
	}
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: stereoctl enable|start|status|stop|disable|voice-status-native")
		os.Exit(64)
	}
	s := actual()
	op := os.Args[1]
	var e error
	switch op {
	case "_watch", "_recover", "_controller", "_rescue":
		if e = s.setup(true); e == nil {
			switch op {
			case "_watch":
				e = s.watch(false)
			case "_recover":
				e = s.watch(true)
			case "_controller":
				e = s.controller()
			case "_rescue":
				e = s.rescue()
			}
		}
	case "_server":
		if e = s.setup(true); e == nil {
			e = s.asServer()
		}
	default:
		e = s.runCLI(op)
	}
	if e != nil { // Never expose paths, commands, process output, or the session nonce.
		switch op {
		case "status", "voice-status-native", "_watch", "_recover", "_controller", "_server", "_rescue":
		default:
			fmt.Fprintln(os.Stderr, "stereoctl:", e)
		}
		if op == "_controller" {
			if errors.Is(e, errRetry) {
				os.Exit(75)
			}
			if errors.Is(e, errRecoveryExhausted) {
				os.Exit(76)
			}
		}
		os.Exit(1)
	}
}
