package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func recoveryProc(t *testing.T, s *service, pid int, exe string) ident {
	t.Helper()
	d := p(s.proc, strconv.Itoa(pid))
	dir(t, d)
	put(t, p(d, "stat"), fmt.Sprintf("%d (worker) S 1 4201 4200 %s123 0", pid, strings.Repeat("0 ", 15)), 0600)
	if err := os.Symlink(exe, p(d, "exe")); err != nil {
		t.Fatal(err)
	}
	return s.pid(pid)
}

func TestSourceHealthClassifiesDisappearanceButNeverRetriesWrongExecutable(t *testing.T) {
	for _, name := range []string{"server", "bridge", "media"} {
		t.Run(name, func(t *testing.T) {
			s := fixture(t)
			server, bridge := p(s.d, "snapserver"), p(s.d, "pcm-bridge")
			for _, path := range []string{server, bridge, s.mediaPath} {
				put(t, path, "fixture", 0700)
			}
			r := &running{s: s, server: recoveryProc(t, s, 4301, server), bridge: recoveryProc(t, s, 4302, bridge), media: recoveryProc(t, s, 4303, s.mediaPath)}
			put(t, p(s.proc, "4303", "maps"), "10-20 r-xp 0 00:00 1 "+p(s.d, "fixed-tee.so")+"\n", 0600)
			pid := map[string]string{"server": "4301", "bridge": "4302", "media": "4303"}[name]
			exe := p(s.proc, pid, "exe")
			if err := os.Remove(exe); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(p(s.d, "unrelated"), exe); err != nil {
				t.Fatal(err)
			}
			err := r.sourceHealth()
			if err == nil || err.Error() != "source-"+name+"-identity" || errors.Is(err, errRetry) {
				t.Fatalf("wrong executable: %v", err)
			}
			if err := os.RemoveAll(p(s.proc, pid)); err != nil {
				t.Fatal(err)
			}
			err = r.sourceHealth()
			if err == nil || !strings.HasPrefix(err.Error(), "source-"+name+"-absent:") || !errors.Is(err, errRetry) {
				t.Fatalf("disappearance: %v", err)
			}
		})
	}
}

func TestSourceFailureRecordSurvivesCleanup(t *testing.T) {
	s := fixture(t)
	r := &running{s: s}
	err := r.recordHealth(retryCause("source-bridge-absent"))
	if !errors.Is(err, errRetry) {
		t.Fatalf("lost retry signal: %v", err)
	}
	if err := s.cleanRun(); err != nil {
		t.Fatal(err)
	}
	if got := text(p(s.r, "failure")); got != "source-bridge-absent" {
		t.Fatalf("failure record: %q", got)
	}
	_ = r.recordHealth(errors.New("unrecognized token-and-address fixture"))
	if got := text(p(s.r, "failure")); got != "health" {
		t.Fatalf("non-allowlisted metadata: %q", got)
	}
}

func TestSourceRetriesExhaustWithoutChangingManualOrEnabledIntent(t *testing.T) {
	s := fixture(t)
	put(t, p(s.r, "stage"), "source-media-absent", 0600)
	retries := 0
	for _, intent := range []string{"STOP", "DISABLED", "ENABLED"} {
		if err := s.setIntent(intent); err != nil {
			t.Fatal(err)
		}
		if intent != "ENABLED" {
			if s.prepareRetry(0, &retries) || retries != 0 || s.intent() != intent {
				t.Fatal("manual inhibit was overridden")
			}
			continue
		}
		for i := 0; i < 3; i++ {
			if !s.prepareRetry(i, &retries) {
				t.Fatalf("retry %d refused", i)
			}
		}
		if s.prepareRetry(3, &retries) || s.intent() != "ENABLED" || text(p(s.r, "phase")) != "recovery-exhausted" {
			t.Fatal("unsafe retry exhaustion")
		}
	}
}

func TestClientDeathRestartsOnlyOwnedClientWithinBudget(t *testing.T) {
	s := fixture(t)
	if err := s.setIntent("ENABLED"); err != nil {
		t.Fatal(err)
	}
	snap, unrelated := p(s.d, "snapclient"), p(s.d, "unrelated")
	put(t, snap, "snapclient", 0700)
	put(t, unrelated, "foreign", 0700)
	makeClient := func(pid int) ident {
		id := recoveryProc(t, s, pid, snap)
		put(t, p(s.proc, strconv.Itoa(pid), "status"), "Uid: 48261 48261 48261 48261\nGid: 29 29 29 29\nGroups: 29\nNoNewPrivs: 1\n", 0600)
		if err := s.saveID("client", id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	c := exec.Command("/bin/sleep", "60")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Process.Kill(); _ = c.Wait() })
	r := &running{s: s, client: makeClient(c.Process.Pid)}
	gates, launches := 0, 0
	gate := func() error { gates++; return nil }
	launch := func() (ident, error) { launches++; return makeClient(5200 + launches), nil }
	now := time.Now()
	procDir := func() string { return p(s.proc, strconv.Itoa(r.client.PID)) }
	if err := r.monitorClient(now, gate, launch); err != nil || gates != 0 || launches != 0 {
		t.Fatalf("healthy client activated a recovery: %v", err)
	}
	exe := p(procDir(), "exe")
	if err := os.Remove(exe); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(unrelated, exe); err != nil {
		t.Fatal(err)
	}
	if err := r.monitorClient(now, gate, launch); err == nil || err.Error() != "client-identity" || gates != 0 || launches != 0 {
		t.Fatalf("wrong executable was not terminal: %v", err)
	}
	if err := c.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = c.Wait()
	for n := 0; n < 3; n++ {
		if err := os.RemoveAll(procDir()); err != nil {
			t.Fatal(err)
		}
		if err := r.monitorClient(now.Add(time.Duration(n)*time.Second), gate, launch); err != nil || launches != n+1 || r.client != s.loadID("client") {
			t.Fatalf("attempt %d: client identity did not refresh: %v", n, err)
		}
	}
	if err := os.RemoveAll(procDir()); err != nil {
		t.Fatal(err)
	}
	if err := r.monitorClient(now.Add(3*time.Second), gate, launch); err == nil || !errors.Is(err, errRecoveryExhausted) || launches != 3 {
		t.Fatalf("quota bypass: %v", err)
	}
	if err := r.monitorClient(now.Add(6*time.Minute), gate, launch); err != nil || launches != 4 {
		t.Fatalf("rolling quota did not expire: %v", err)
	}
	if gates != 4 {
		t.Fatalf("gates=%d launches=%d", gates, launches)
	}
	if err := os.RemoveAll(procDir()); err != nil {
		t.Fatal(err)
	}
	if err := r.monitorClient(now.Add(6*time.Minute+time.Second), func() error { return errors.New("client-integrity") }, launch); err == nil || err.Error() != "client-integrity" || launches != 4 {
		t.Fatalf("integrity failure bypassed: %v", err)
	}
	if err := s.setIntent("STOP"); err != nil {
		t.Fatal(err)
	}
	if err := r.monitorClient(now.Add(7*time.Minute), gate, launch); err != nil || launches != 4 || s.intent() != "STOP" {
		t.Fatalf("manual stop bypass: %v", err)
	}
}

func TestCleanupRefusesToSignalLiveTrackedWrongExecutable(t *testing.T) {
	s := fixture(t)
	ctl, snap := p(s.d, "stereoctl"), p(s.d, "snapclient")
	put(t, ctl, "control", 0700)
	put(t, snap, "renderer", 0700)
	guard := recoveryProc(t, s, 4200, ctl)
	leader := recoveryProc(t, s, 4201, ctl)
	client := recoveryProc(t, s, 4204, ctl)
	for name, id := range map[string]ident{"watchdog": guard, "controller": leader, "client": client} {
		if err := s.saveID(name, id); err != nil {
			t.Fatal(err)
		}
	}
	s.signalGroup = func(int, syscall.Signal) error {
		t.Error("signaled a group with an unverified live member")
		return errors.New("test invariant violated")
	}
	if err := s.stopOwnedGroup(); err == nil || err.Error() != "worker-executable-identity" {
		t.Fatalf("unsafe cleanup result: %v", err)
	}
}

func TestRecoveryIntegrityRejectsStagedRouteSubstitution(t *testing.T) {
	s := fixture(t)
	s.role = "right"
	dir(t, p(s.d, "lib"))
	var mf strings.Builder
	for _, name := range baseFiles {
		put(t, p(s.d, name), name, 0600)
		fmt.Fprintf(&mf, "%s  %s\n", sum([]byte(name)), name)
	}
	put(t, p(s.d, "MANIFEST"), mf.String(), 0600)
	if err := s.stageClient(); err != nil {
		t.Fatal(err)
	}
	r := &running{s: s, manifestHash: digest(p(s.d, "MANIFEST"))}
	if !r.recoveryIntegrity() {
		t.Fatal("intact staged manifest rejected")
	}
	dest := p(s.stage, "route-alsa.conf")
	if err := os.Remove(dest); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(p(s.d, "run-client"), dest); err != nil {
		t.Fatal(err)
	}
	if r.recoveryIntegrity() {
		t.Fatal("retargeted ALSA route was accepted")
	}
}

func TestClientReconnectTimeoutKeepsEnabledWithoutFullRetry(t *testing.T) {
	s := fixture(t)
	if err := s.setIntent("ENABLED"); err != nil {
		t.Fatal(err)
	}
	snap := p(s.d, "snapclient")
	put(t, snap, "snapclient", 0700)
	id := recoveryProc(t, s, 4301, snap)
	put(t, p(s.proc, "4301", "status"), "Uid: 48261 48261 48261 48261\nGid: 29 29 29 29\nGroups: 29\nNoNewPrivs: 1\n", 0600)
	if err := s.saveID("client", id); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	r := &running{s: s, client: id, reconnectDeadline: now.Add(8 * time.Second)}
	noGate := func() error { t.Fatal("verified live client re-entered launch gate"); return nil }
	err := r.monitorClient(now.Add(8*time.Second), noGate, nil)
	if healthLabel(err) != "client-reconnect-timeout" || !errors.Is(err, errRecoveryExhausted) || errors.Is(err, errRetry) {
		t.Fatalf("bad reconnect timeout classification: %v", err)
	}
	dir(t, p(s.proc, "4301", "fd"))
	dir(t, p(s.proc, "net"))
	if err := os.Symlink("socket:[291]", p(s.proc, "4301", "fd", "3")); err != nil {
		t.Fatal(err)
	}
	put(t, p(s.proc, "net", "tcp"), "0: 070200C0:1234 "+endpoint(sourceIP)+" 01 0:0 00:0 0 0 0 291\n", 0600)
	if err := r.monitorClient(now.Add(time.Second), noGate, nil); err != nil || !r.reconnectDeadline.IsZero() || text(p(s.r, "stage")) != "monitor" {
		t.Fatalf("owned link was not recognized: %v", err)
	}
}

func TestSourceHealthRejectsDeletedMapAndDistinguishesStatsFiles(t *testing.T) {
	s := fixture(t)
	server, bridge := p(s.d, "snapserver"), p(s.d, "pcm-bridge")
	for _, path := range []string{server, bridge, s.mediaPath} {
		put(t, path, "fixture", 0700)
	}
	r := &running{s: s, server: recoveryProc(t, s, 4301, server), bridge: recoveryProc(t, s, 4302, bridge), media: recoveryProc(t, s, 4303, s.mediaPath)}
	maps := p(s.proc, "4303", "maps")
	line := "10-20 r-xp 0 00:00 1 " + p(s.d, "fixed-tee.so")
	put(t, maps, line+" (deleted)\n", 0600)
	if err := r.sourceHealth(); err == nil || healthLabel(err) != "source-tee-map" || errors.Is(err, errRetry) {
		t.Fatalf("accepted deleted mapping: %v", err)
	}
	put(t, maps, line+"\n", 0600)
	if err := r.sourceHealth(); err == nil || healthLabel(err) != "source-tee-stats" || errors.Is(err, errRetry) {
		t.Fatalf("tee stats: %v", err)
	}
	dir(t, s.tee)
	data := make([]byte, 256)
	for i, v := range map[int]uint32{0: 0x31544554, 2: 6, 54: 1, 58: 1} {
		binary.LittleEndian.PutUint32(data[i*4:], v)
	}
	if err := os.WriteFile(p(s.tee, "tee.stats"), data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := r.sourceHealth(); err == nil || healthLabel(err) != "source-bridge-stats" || errors.Is(err, errRetry) {
		t.Fatalf("bridge stats: %v", err)
	}
}

func TestBridgeReadinessRequiresMultiGenerationModeAndValidGeneration(t *testing.T) {
	s := fixture(t)
	dir(t, s.tee)
	putStats := func(name string, values map[int]uint32) {
		data := make([]byte, 256)
		for i, v := range values {
			binary.LittleEndian.PutUint32(data[i*4:], v)
		}
		if err := os.WriteFile(p(s.tee, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	putStats("tee.stats", map[int]uint32{0: 0x31544554, 2: 6, 54: 1, 58: 1})
	for _, tc := range []struct {
		init, rate, gen, mode uint32
		ready                 bool
	}{
		{5, 48000, 1, 0, false}, {5, 48000, 1, 2, false}, {5, 48000, 1, 1, true},
		{5, 48000, 2, 1, true}, {5, 48000, 0xffffff, 1, true},
		{5, 48000, 0, 1, false}, {5, 48000, 0x1000000, 1, false},
		{4, 48000, 1, 1, false}, {5, 44100, 1, 1, false},
	} {
		putStats("bridge.stats", map[int]uint32{0: 0x31475242, 2: tc.init, 3: tc.rate, 4: tc.gen, 50: tc.mode})
		err := s.teeHealth()
		if ready := s.bridgeReady(); ready != tc.ready || (err == nil) != tc.ready || errors.Is(err, errRetry) {
			t.Fatalf("stats %+v: bridge ready=%t, tee health=%v", tc, ready, err)
		}
	}
}

func TestFullAttemptCapPublishesExhaustionForWatcher(t *testing.T) {
	s := fixture(t)
	if err := s.setIntent("ENABLED"); err != nil {
		t.Fatal(err)
	}
	put(t, p(s.r, "stage"), "peer-wait", 0600)
	retries := 0
	if s.prepareRetry(5, &retries) || s.intent() != "ENABLED" || text(p(s.r, "phase")) != "recovery-exhausted" {
		t.Fatalf("full-attempt cap hidden from watcher: %q", text(p(s.r, "phase")))
	}
}
