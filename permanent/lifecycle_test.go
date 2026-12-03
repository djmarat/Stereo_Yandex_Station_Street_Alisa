package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const bootA = "aaaaaaaa-1111-2222-3333-444444444444"
const bootB = "bbbbbbbb-1111-2222-3333-444444444444"

func put(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if e := os.WriteFile(path, []byte(body), mode); e != nil {
		t.Fatal(e)
	}
}
func dir(t *testing.T, path string) {
	t.Helper()
	if e := os.MkdirAll(path, 0700); e != nil {
		t.Fatal(e)
	}
}
func fixture(t *testing.T) *service {
	root, e := filepath.EvalSymlinks(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	s := &service{d: p(root, "durable"), r: p(root, "run", "private"), stage: p(root, "run", "runtime"), tee: p(root, "run", "tee"), b: p(root, "voice"), hook: p(root, "rcS"), proc: p(root, "proc"), mediaPath: p(root, "maind"), role: "old", boot: bootA}
	for _, d := range []string{s.d, s.r, s.b, p(s.proc, "self"), p(s.proc, "sys/kernel/random")} {
		dir(t, d)
	}
	put(t, p(s.proc, "mounts"), "ubi0:rootfs / ubifs ro 0 0\ntmpfs /run tmpfs rw 0 0\n", 0600)
	put(t, p(s.proc, "swaps"), "Filename Type Size Used Priority\n", 0600)
	put(t, p(s.proc, "sys/kernel/random/boot_id"), bootA, 0600)
	put(t, p(s.proc, "self/mountinfo"), "", 0600)
	return s
}
func TestFlockPreventsDuplicateAndReleases(t *testing.T) {
	s := fixture(t)
	lock, e := s.lock("service", false)
	if e != nil {
		t.Fatal(e)
	}
	if second, e := s.lock("service", false); e == nil {
		second.Close()
		t.Fatal("duplicate lease")
	}
	lock.Close()
	lock, e = s.lock("service", false)
	if e != nil {
		t.Fatal(e)
	}
	lock.Close()
}
func TestBootRecreatesRuntimeButPersistsIntent(t *testing.T) {
	s := fixture(t)
	if e := s.setIntent("ENABLED"); e != nil {
		t.Fatal(e)
	}
	if e := s.stageClient(); e != nil {
		t.Fatal(e)
	}
	if e := s.stageTee(); e != nil {
		t.Fatal(e)
	}
	oldNonce, e := nonce()
	if e != nil {
		t.Fatal(e)
	}
	if e = os.RemoveAll(p(s.r, "..")); e != nil {
		t.Fatal(e)
	}
	if s.intent() != "ENABLED" || exists(s.stage) || exists(s.tee) {
		t.Fatal("durability boundary violated")
	}
	s.boot = bootB
	dir(t, s.r)
	if e = s.stageClient(); e != nil {
		t.Fatal(e)
	}
	if e = s.stageTee(); e != nil {
		t.Fatal(e)
	}
	nextNonce, e := nonce()
	if e != nil || oldNonce == nextNonce {
		t.Fatal("no new session")
	}
	v, e := strconv.ParseUint(nextNonce, 10, 64)
	if e != nil || v == 0 || strconv.FormatUint(v, 10) != nextNonce {
		t.Fatal("nonce not canonical")
	}
	if !s.owns(s.stage) || !s.owns(s.tee) {
		t.Fatal("runtime not recreated for new boot")
	}
	for _, intent := range []string{"STOP", "DISABLED"} {
		if e = s.setIntent(intent); e != nil || s.intent() != intent {
			t.Fatal("durable inhibit failed")
		}
	}
}
func TestIdentityPinsBootPidAndTick(t *testing.T) {
	s := fixture(t)
	d := p(s.proc, "42")
	dir(t, d)
	makeStat := func(tick int, state string) {
		put(t, p(d, "stat"), fmt.Sprintf("42 (a weird ) name) %s %s%d 0", state, strings.Repeat("0 ", 18), tick), 0600)
	}
	makeStat(121, "S")
	id := s.pid(42)
	if !s.alive(id) || id.Tick != 121 {
		t.Fatal(id)
	}
	makeStat(122, "S")
	if s.alive(id) {
		t.Fatal("adopted recycled pid")
	}
	id = s.pid(42)
	s.boot = bootB
	if s.alive(id) {
		t.Fatal("adopted prior boot")
	}
	makeStat(122, "Z")
	if s.pid(42).PID != 0 {
		t.Fatal("adopted zombie")
	}
}
func TestGenerationAdvanceAndStaleRejectsDoNotRestartSource(t *testing.T) {
	var a, b stats
	b[4], b[50] = 1, 1
	if err := generation(a, b); err != nil {
		t.Fatalf("idle generation 1: %v", err)
	}
	a[12], a[13], a[34], a[39] = 2, 48000, 3, 2
	b[4], b[9], b[44] = 2, 7, 1
	if err := generation(a, b); err != nil {
		t.Fatalf("same-session reconnect faulted: %v", err)
	}
	a[13] = 44100
	if err := generation(a, b); err == nil || err.Error() != "bad-capture-rate" {
		t.Fatalf("ignored bad rate on later capture configuration: %v", err)
	}
}
func TestFaultLatchPreservesExplicitDisable(t *testing.T) {
	s := fixture(t)
	for _, c := range []struct{ prior, want string }{{"ENABLED", "STOP"}, {"STOP", "STOP"}, {"DISABLED", "DISABLED"}} {
		if e := s.setIntent(c.prior); e != nil {
			t.Fatal(e)
		}
		if e := s.intentFault(); e != nil {
			t.Fatal(e)
		}
		if got := s.intent(); got != c.want {
			t.Fatalf("%s -> %s, want %s", c.prior, got, c.want)
		}
	}
}
func TestSocketProbeRequiresExactProcessAndPeer(t *testing.T) {
	b := []byte("0: 330200C0:4294 070200C0:A888 01 0:0 00:0 0 0 0 291\n1: 330200C0:4294 090200C0:A888 01 0:0 00:0 0 0 0 292\n")
	if !selectTCP(b, endpoint(sourceIP), addressHex(rightIP)+":", "01", map[string]bool{"291": true}) {
		t.Fatal("lost owned socket")
	}
	if selectTCP(b, endpoint(sourceIP), addressHex(rightIP)+":", "01", map[string]bool{"292": true}) {
		t.Fatal("accepted another IP or unowned fd")
	}
}
func TestLaunchOnlyTouchesMediadAndPreservesNativePlayback(t *testing.T) {
	in := `{"nodes":[{"tasks":[{"name":"maind","arg":["--platformd"],"envs":["LD_PRELOAD=VOICE"]},{"name":"mediad","arg":["--mediad"],"envs":["ONE=1"]}]}]}`
	b, e := overlayLaunch([]byte(in), []string{"LD_PRELOAD=TEE", "BT_PCM_TEE_SESSION=9223372036854775808"})
	if e != nil {
		t.Fatal(e)
	}
	v := string(b)
	for _, want := range []string{`"envs":["LD_PRELOAD=VOICE"],"name":"maind"`, `"envs":["ONE=1","LD_PRELOAD=TEE","BT_PCM_TEE_SESSION=9223372036854775808"],"name":"mediad"`} {
		if !strings.Contains(v, want) {
			t.Fatal(v)
		}
	}
	if _, e = overlayLaunch([]byte(strings.Replace(in, "ONE=1", "ALSA_CONFIG_PATH=stock", 1)), nil); e == nil {
		t.Fatal("overwrote pre-existing mediad override")
	}
	if strings.Count(overrides, `type route slave.pcm "speakers" slave.channels 2 ttable.0.0 1 ttable.1.1 1`) != 2 || strings.Contains(overrides, "type null") {
		t.Fatal("native Alice playback must pass through; suppress only captured A2DP buffers")
	}
}
func TestStopRollsBackPartialBindAndOriginalVoice(t *testing.T) { exerciseRestore(t, false, false) }
func TestFailedStackStopRestartsVerifiedStockBeforeUnbind(t *testing.T) {
	exerciseRestore(t, true, false)
}
func TestFailedStockLaunchRetainsJournalAndBind(t *testing.T) { exerciseRestore(t, true, true) }
func exerciseRestore(t *testing.T, failStop, failQ bool) {
	s := fixture(t)
	v, _ := voiceFixture(t)
	s.b, s.proc, s.mediaPath, s.launcherPath, s.voiceFixture = v.base, v.proc, v.platform, v.launcher, &v
	dir(t, p(s.proc, "self"))
	put(t, s.mediaPath, "media", 0700)
	media := p(s.proc, "42")
	dir(t, media)
	if e := os.Symlink(s.mediaPath, p(media, "exe")); e != nil {
		t.Fatal(e)
	}
	put(t, p(media, "cmdline"), s.mediaPath+"\x00--mediad\x00", 0600)
	put(t, p(media, "stat"), "42 (maind) S "+strings.Repeat("0 ", 18)+"900 0", 0600)
	put(t, p(media, "maps"), "1000-2000 r-xp 0 00:00 1 /vendor/voice.so\n", 0600)
	ready := p(s.b, "run", "READY")
	if e := os.Remove(ready); e != nil {
		t.Fatal(e)
	}
	stock := p(s.r, "fake-stock")
	stopAction := fmt.Sprintf("touch '%s'", stock)
	if failStop {
		stopAction = "exit 71"
	}
	voice := fmt.Sprintf("#!/bin/sh\ncase $1 in\nstop) rm -f '%s'; %s;;\n*) exit 64;;\nesac\n", ready, stopAction)
	s.stockProbe = func() bool { return exists(stock) }
	s.qPath = p(s.r, "fake-q")
	if !failQ {
		put(t, s.qPath, fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = restart ]; then touch '%s'; printf '%%s' '%s' > '%s'; fi\nexit 1\n", stock, voiceStat(20, "quasar_launcher", 2020), p(s.proc, "20/stat")), 0700)
	}
	put(t, p(s.b, "stack.sh"), voice, 0700)
	put(t, s.hook, fmt.Sprintf("#!/bin/sh\n[ \"$1\" = start ] && touch '%s'\n", ready), 0500)
	orig := "{\"original\":true}\n"
	put(t, p(s.b, "launch.json"), orig, 0600)
	put(t, p(s.b, "MANIFEST"), fmt.Sprintf("%s  launch.json\n%s  stack.sh\n", sum([]byte(orig)), sum([]byte(voice))), 0600)
	if _, e := s.voiceBaseline(); e != nil {
		t.Fatal(e)
	}
	if e := s.ensureBackup(); e != nil {
		t.Fatal(e)
	}
	if e := s.setIntent("STOP"); e != nil {
		t.Fatal(e)
	}
	put(t, p(s.r, "txn"), bootA, 0600)
	put(t, p(s.r, "launch.json"), "temporary", 0600)
	target := p(s.b, "launch.json")
	origInode := target + ".mock-hidden"
	if e := os.Rename(target, origInode); e != nil {
		t.Fatal(e)
	}
	if e := os.Link(p(s.r, "launch.json"), target); e != nil {
		t.Fatal(e)
	}
	put(t, p(s.proc, "self/mountinfo"), "22 21 0:10 /x "+target+" rw - tmpfs tmpfs rw\n", 0600)
	unmounts := 0
	s.detachMount = func(_, dst string) error {
		if !exists(stock) {
			t.Error("unmounted before verified stock")
		}
		unmounts++
		if e := os.Remove(dst); e != nil {
			return e
		}
		put(t, p(s.proc, "self/mountinfo"), "", 0600)
		return os.Rename(origInode, dst)
	}
	e := s.restore()
	if failQ {
		if e == nil || unmounts != 0 || !s.hasTxn() || text(target) != "temporary" || exists(ready) {
			t.Fatal("failed fallback should preserve rollback journal and leave bind untouched")
		}
		return
	}
	if e != nil {
		t.Fatal(e)
	}
	if unmounts != 1 || text(target) != strings.TrimSpace(orig) || s.hasTxn() || s.intent() != "STOP" || !s.originalVoice() || text(p(s.r, "phase")) != "restored" {
		t.Fatal("original Voice not restored")
	}
}
func TestNeverUnmountsForeignBind(t *testing.T) {
	s := fixture(t)
	target := p(s.b, "launch.json")
	put(t, target, "foreign", 0600)
	put(t, p(s.r, "launch.json"), "mine", 0600)
	put(t, p(s.proc, "self/mountinfo"), "22 21 0:10 /x "+target+" rw - tmpfs tmpfs rw\n", 0600)
	s.detachMount = func(_, dst string) error { t.Fatalf("attempted to unmount foreign %s", dst); return nil }
	if s.clearMounts() == nil {
		t.Fatal("treated foreign as owned")
	}
}
func TestKillingControllerTriggersGroupCleanup(t *testing.T) {
	temp := t.TempDir()
	ready := p(temp, "ready")
	child := p(temp, "child")
	gone := p(temp, "gone")
	// The shell holds FD3. Its managed child deliberately closes it on exec,
	// exactly as controller() arranges, but is still in the anchored group.
	script := `trap '' HUP
 /bin/sh -c 'trap "touch \"$1\"; exit 0" TERM; touch "$2"; while :; do sleep 0.05; done' sh "$3" "$2" 3>&- &
 printf '%s\n' "$!" > "$4"
 while [ ! -f "$2" ]; do sleep 0.01 3>&-; done
 printf '%s\n' "$$" > "$1"
 while :; do sleep 0.05 3>&-; done`
	c := exec.Command("/bin/sh", "-c", script, "sh", ready, p(temp, "childReady"), gone, child)
	done := make(chan error, 1)
	go func() {
		e, ok := supervise(c, 10*time.Millisecond, 200*time.Millisecond, func() bool { return true })
		if !ok {
			done <- fmt.Errorf("group leader not reaped: %v", e)
			return
		}
		done <- nil
	}()
	if e := until(3*time.Second, 10*time.Millisecond, func() (bool, error) { return text(ready) != "", nil }); e != nil {
		t.Fatal(e)
	}
	pid, e := strconv.Atoi(text(ready))
	if e != nil {
		t.Fatal(e)
	}
	if e = syscall.Kill(pid, syscall.SIGKILL); e != nil {
		t.Fatal(e)
	}
	select {
	case e = <-done:
		if e != nil {
			t.Fatal(e)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("watchdog did not detect controller SIGKILL")
	}
	if !exists(gone) || text(child) == "" {
		t.Fatal("managed group not terminated")
	}
}
func TestHookNonBlockingAndDoesNotWriteRoot(t *testing.T) {
	s := fixture(t)
	rom := p(s.d, "rom")
	dir(t, rom)
	ctl := p(s.d, "fake-stereoctl")
	fired := p(s.r, "boot-called")
	shutdown := p(s.r, "shutdown-called")
	put(t, ctl, fmt.Sprintf("#!/bin/sh\ncase $1 in shutdown) touch '%s';; boot-start) sleep 1; printf started > '%s';; *) exit 7;; esac\n", shutdown, fired), 0500)
	h, e := os.ReadFile("S99streetstereo")
	if e != nil {
		t.Fatal(e)
	}
	script := strings.Replace(string(h), durable+"/stereoctl", ctl, 1)
	hook := p(rom, "S99streetstereo")
	put(t, hook, script, 0500)
	if e = os.Chmod(rom, 0500); e != nil {
		t.Fatal(e)
	}
	defer os.Chmod(rom, 0700)
	start := time.Now()
	if e = exec.Command("/bin/sh", hook, "start").Run(); e != nil {
		t.Fatal(e)
	}
	if time.Since(start) > 750*time.Millisecond || exists(fired) {
		t.Fatal("blocked rcS")
	}
	if e = until(3*time.Second, 20*time.Millisecond, func() (bool, error) { return text(fired) == "started", nil }); e != nil {
		t.Fatal(e)
	}
	if e = exec.Command("/bin/sh", hook, "stop").Run(); e != nil {
		t.Fatal(e)
	}
	if !exists(shutdown) {
		t.Fatal("hook did not invoke explicit shutdown")
	}
	files, e := os.ReadDir(rom)
	if e != nil || len(files) != 1 || text(hook) != strings.TrimSpace(script) {
		t.Fatal("hook changed rootfs")
	}
}

func TestConcurrentStopDoesNotEraseOriginalControllerIdentity(t *testing.T) {
	s := fixture(t)
	put(t, p(s.r, "controller.id"), "owned", 0600)
	l, e := s.lock("service", false)
	if e != nil {
		t.Fatal(e)
	}
	defer l.Close()
	done := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() { done <- s.watch(true) }()
	}
	for i := 0; i < 2; i++ {
		if e := <-done; e != nil {
			t.Fatal(e)
		}
	}
	if text(p(s.r, "controller.id")) != "owned" {
		t.Fatal("concurrent stop erased controller identity")
	}
}

func TestRecoveryRetainsUnverifiedOrphanIdentity(t *testing.T) {
	s := fixture(t)
	me := p(s.proc, strconv.Itoa(os.Getpid()))
	dir(t, me)
	put(t, p(me, "stat"), "100 (stereoctl) S "+strings.Repeat("0 ", 18)+"123 0", 0600)
	orphan := p(s.proc, "4242")
	dir(t, orphan)
	put(t, p(orphan, "stat"), "4242 (maybe ours) S "+strings.Repeat("0 ", 18)+"567 0", 0600)
	if e := s.saveID("controller", s.pid(4242)); e != nil {
		t.Fatal(e)
	}
	if e := s.watch(true); e == nil {
		t.Fatal("unverified orphan accepted")
	}
	if s.loadID("controller").PID != 4242 {
		t.Fatal("recovery erased live orphan identity")
	}
}

func TestOrphanLeaderGoneGroupStopsBeforeCleanup(t *testing.T) {
	s := fixture(t)
	put(t, p(s.d, "stereoctl"), "controller", 0700)
	proc := func(pid, pg, sid, tick int) ident {
		d := p(s.proc, strconv.Itoa(pid))
		dir(t, d)
		put(t, p(d, "stat"), fmt.Sprintf("%d (worker) S 1 %d %d %s%d 0", pid, pg, sid, strings.Repeat("0 ", 15), tick), 0600)
		if e := os.Symlink(p(s.d, "stereoctl"), p(d, "exe")); e != nil {
			t.Fatal(e)
		}
		return s.pid(pid)
	}
	guard := proc(4200, 4200, 4200, 10)
	leader := proc(4201, 4201, 4200, 11)
	rescue := proc(4202, 4200, 4200, 12)
	_ = proc(4203, 4201, 4200, 13)
	for name, id := range map[string]ident{"watchdog": guard, "controller": leader, "rescue": rescue} {
		if e := s.saveID(name, id); e != nil {
			t.Fatal(e)
		}
	}
	for _, pid := range []string{"4200", "4201"} {
		if e := os.RemoveAll(p(s.proc, pid)); e != nil {
			t.Fatal(e)
		}
	}
	if e := s.stageClient(); e != nil {
		t.Fatal(e)
	}
	var signals []syscall.Signal
	s.signalGroup = func(pid int, sig syscall.Signal) error {
		if pid != -4201 || !s.owns(s.stage) || !exists(p(s.r, "controller.id")) {
			t.Fatal("signaled wrong group or cleaned before transport stopped")
		}
		signals = append(signals, sig)
		if sig == syscall.SIGTERM {
			return os.RemoveAll(p(s.proc, "4203"))
		}
		return nil
	}
	if e := s.watch(true); e != nil {
		t.Fatal(e)
	}
	if len(signals) != 1 || signals[0] != syscall.SIGTERM || exists(s.stage) || exists(p(s.r, "controller.id")) {
		t.Fatal("orphan cleanup incomplete")
	}
}

func TestCaptureDisabledIsFatalEvenWithoutPublishedGeneration(t *testing.T) {
	var a, b stats
	b[4], b[50] = 1, 1
	a[36] = 1
	if generation(a, b) == nil {
		t.Fatal("accepted permanent capture-off state")
	}
}
