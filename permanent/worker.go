package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var voiceFiles = map[string]bool{"client.armhf": true, "dispatch": true, "relay": true, "holder": true, "stack.sh": true, "launch.json": true, "commands.txt": true, "loopback.so": true, "focus-0.wav": true, "vqe_tap_mango_dsp.so": true, "native_agent.so": true, "standby-inhibit.sh": true}
var baseFiles = []string{"ROLE", "stereoctl", "run-client", "snapclient", "route-alsa.conf", "lib/libgomp.so.1", "lib/libsoxr.so.0"}
var oldFiles = []string{"fixed-tee.so", "pcm-bridge", "snapserver", "check-alsa-silent"}

func manifest(b []byte, allowed map[string]bool) (map[string]string, error) {
	out := map[string]string{}
	for _, line := range strings.Split(strings.TrimSuffix(string(b), "\n"), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 || len(f[0]) != 64 || !allowed[f[1]] || out[f[1]] != "" {
			return nil, errors.New("manifest-format")
		}
		if _, e := hex.DecodeString(f[0]); e != nil || f[0] != strings.ToLower(f[0]) {
			return nil, errors.New("manifest-hash")
		}
		out[f[1]] = f[0]
	}
	return out, nil
}
func verifyFiles(dir string, m map[string]string) error {
	for name, h := range m {
		if !regular(p(dir, name)) || digest(p(dir, name)) != h {
			return errors.New("digest-mismatch")
		}
	}
	return nil
}
func regular(path string) bool { f, e := os.Lstat(path); return e == nil && f.Mode().IsRegular() }
func (s *service) verifyPkg() error {
	allowed := map[string]bool{}
	for _, n := range baseFiles {
		allowed[n] = true
	}
	if s.role == "old" {
		for _, n := range oldFiles {
			allowed[n] = true
		}
	}
	b, e := read(p(s.d, "MANIFEST"), 8192)
	if e != nil {
		return e
	}
	m, e := manifest(b, allowed)
	if e != nil || len(m) != len(allowed) {
		return errors.New("package-manifest")
	}
	if s.role == "old" && (m["fixed-tee.so"] != teeSHA || m["pcm-bridge"] != bridgeSHA || m["check-alsa-silent"] != routeCheckSHA) {
		return errors.New("pinned-binary")
	}
	return verifyFiles(s.d, m)
}
func (s *service) voiceBaseline() (map[string]string, error) {
	if !regular(p(s.b, "launch.json")) || !regular(p(s.b, "MANIFEST")) {
		return nil, errors.New("voice-pair-type")
	}
	b, e := read(p(s.b, "MANIFEST"), 8192)
	if e != nil {
		return nil, e
	}
	m, e := manifest(b, voiceFiles)
	if e != nil || m["launch.json"] == "" || m["stack.sh"] == "" {
		return nil, errors.New("voice-manifest")
	}
	return m, verifyFiles(s.b, m)
}
func (s *service) ensureBackup() error {
	db := p(s.d, "original")
	if !exists(db) {
		temp := p(s.d, ".original-new")
		if exists(temp) {
			if e := os.RemoveAll(temp); e != nil {
				return e
			}
		}
		if e := os.Mkdir(temp, 0700); e != nil {
			return e
		}
		defer os.RemoveAll(temp)
		var e error
		var index strings.Builder
		for _, n := range []string{"launch.json", "MANIFEST"} {
			b, e := read(p(s.b, n), 4<<20)
			if e != nil {
				return e
			}
			if e = atomic(p(temp, n), b, true); e != nil {
				return e
			}
			fmt.Fprintf(&index, "%s  %s\n", sum(b), n)
		}
		if e = atomic(p(temp, "SHA256SUMS"), []byte(index.String()), true); e != nil {
			return e
		}
		if e = os.Rename(temp, db); e != nil {
			return e
		}
		if e = syncDir(s.d); e != nil {
			return e
		}
	}
	return s.verifyBackup(true)
}
func (s *service) verifyBackup(compare bool) error {
	db := p(s.d, "original")
	if e := checkPrivate(db); e != nil {
		return e
	}
	b, e := read(p(db, "SHA256SUMS"), 1024)
	if e != nil {
		return e
	}
	m, e := manifest(b, map[string]bool{"launch.json": true, "MANIFEST": true})
	if e != nil || len(m) != 2 {
		return errors.New("original-index")
	}
	if e = verifyFiles(db, m); e != nil {
		return e
	}
	if compare {
		return verifyFiles(s.b, m)
	}
	return nil
}
func (s *service) owns(dir string) bool {
	return text(p(dir, ".street-stereo-owner")) == s.boot && s.boot != ""
}
func (s *service) makeOwned(dst string, mode fs.FileMode, init func(string) error) error {
	if exists(dst) {
		return errors.New("runtime-path-conflict")
	}
	// Keep a single fixed staging name, so interruption cannot accumulate files.
	temp := p(s.r, "build-"+filepath.Base(dst))
	if exists(temp) {
		if e := os.RemoveAll(temp); e != nil {
			return e
		}
	}
	if e := os.Mkdir(temp, 0700); e != nil {
		return e
	}
	defer os.RemoveAll(temp)
	if e := init(temp); e != nil {
		return e
	}
	if e := atomic(p(temp, ".street-stereo-owner"), []byte(s.boot+"\n"), false); e != nil {
		return e
	}
	if e := os.Chmod(temp, mode); e != nil {
		return e
	}
	if exists(dst) {
		return errors.New("runtime-path-conflict")
	}
	return os.Rename(temp, dst)
}
func (s *service) stageClient() error {
	return s.makeOwned(s.stage, 0711, func(tmp string) error {
		for _, n := range []string{"snapclient", "lib", "route-alsa.conf"} {
			if e := os.Symlink(p(s.d, n), p(tmp, n)); e != nil {
				return e
			}
		}
		return nil
	})
}
func (s *service) stageTee() error {
	return s.makeOwned(s.tee, 0700, func(tmp string) error {
		for _, n := range []string{"tee.stats", "bridge.stats"} {
			if e := os.WriteFile(p(tmp, n), make([]byte, 256), 0600); e != nil {
				return e
			}
		}
		return nil
	})
}
func (s *service) mountCount(path string, descendants bool) (int, error) {
	canonical, e := filepath.EvalSymlinks(path)
	if e != nil {
		return 0, e
	}
	path = canonical
	b, e := read(p(s.proc, "self/mountinfo"), 512<<10)
	if e != nil {
		return 0, e
	}
	n := 0
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) >= 6 && (f[4] == path || (descendants && strings.HasPrefix(f[4], path+"/"))) {
			n++
		}
	}
	return n, nil
}
func (s *service) clearMounts() error {
	var failure error
	for _, n := range []string{"launch.json", "MANIFEST"} {
		target := p(s.b, n)
		count, e := s.mountCount(target, false)
		if e != nil {
			failure = e
			continue
		}
		if count == 0 {
			continue
		}
		if count != 1 || !same(target, p(s.r, n)) {
			failure = errors.New("foreign-bind")
			continue
		}
		if e = s.detachMount(p(s.r, n), target); e != nil {
			failure = e
			continue
		}
		count, e = s.mountCount(target, false)
		if e != nil || count != 0 {
			failure = errors.New("mount-remains")
		}
	}
	return failure
}
func (s *service) cleanRun() error {
	for _, path := range []string{s.tee, s.stage} {
		if s.owns(path) {
			n, e := s.mountCount(path, true)
			if e != nil || n != 0 {
				return errors.New("foreign-runtime-mount")
			}
			if e = os.RemoveAll(path); e != nil {
				return e
			}
		}
	}
	for _, n := range []string{"build-" + filepath.Base(s.stage), "build-" + filepath.Base(s.tee), "launch.json", "MANIFEST", "mediad-alsa.conf", "alsa-overrides.conf", "server.conf", "state", "pulse"} {
		if e := os.RemoveAll(p(s.r, n)); e != nil {
			return e
		}
	}
	return nil
}
func (s *service) restore() error {
	if !s.hasTxn() {
		if e := s.cleanRun(); e != nil {
			return e
		}
		return s.phase("restored")
	}
	if s.role != "old" || text(p(s.r, "txn")) != s.boot {
		return errors.New("unexpected-journal")
	}
	_ = s.phase("restoring")
	if e := s.verifyBackup(false); e != nil {
		return e
	}
	// Refuse foreign mounts before touching Voice. A partially completed prior
	// rollback may already have proved and started the original configuration.
	unbound := true
	for _, n := range []string{"launch.json", "MANIFEST"} {
		target := p(s.b, n)
		count, e := s.mountCount(target, false)
		if e != nil {
			return e
		}
		if count > 0 {
			unbound = false
			if count != 1 || !same(target, p(s.r, n)) {
				return errors.New("foreign-bind")
			}
		}
	}
	alreadyOriginal := unbound && s.verifyBackup(true) == nil && s.originalVoice()
	if !alreadyOriginal {
		s.pauseBT()
		stopped := command(108*time.Second, nil, p(s.b, "stack.sh"), "stop") == nil
		if !stopped || !s.stockVoice() {
			// q's exit status is not stock readiness. Its last shell command may
			// return nonzero even when the exact vendor launcher is up.
			prior, _ := s.findExact(s.launcherPath)
			if s.qPath == "" {
				return errors.New("stock-restart-unavailable")
			}
			if e := restartStock(s.qPath); e != nil {
				return e
			}
			if e := until(45*time.Second, time.Second, func() (bool, error) {
				next, _ := s.findExact(s.launcherPath)
				return s.stockVoice() && (prior.PID == 0 || prior != next), nil
			}); e != nil {
				return errors.New("stock-restart-not-verified")
			}
		}
		if e := s.clearMounts(); e != nil {
			return e
		}
	}
	if e := s.verifyBackup(true); e != nil {
		return e
	}
	if _, e := s.voiceBaseline(); e != nil {
		return e
	}
	if exists(p(s.b, "DISABLED")) {
		if !s.stockVoice() {
			return errors.New("disabled-stock-not-verified")
		}
	} else if !s.originalVoice() {
		if e := command(10*time.Second, nil, s.hook, "start"); e != nil {
			return e
		}
		if e := until(95*time.Second, 2*time.Second, func() (bool, error) { return s.originalVoice(), nil }); e != nil {
			return errors.New("original-voice-not-ready")
		}
	}
	if e := s.verifyBackup(true); e != nil {
		return e
	}
	if e := s.cleanRun(); e != nil {
		return e
	}
	if e := os.Remove(p(s.r, "txn")); e != nil {
		return e
	}
	return s.phase("restored")
}

// Bound the vendor call as in the existing Voice stack. If the call times
// out, do not proceed to unbind/start: vendor descendants may still be in flight.
func restartStock(q string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 18*time.Second)
	defer cancel()
	c := withEnv(exec.CommandContext(ctx, q, "restart"), nil)
	if e := c.Start(); e != nil {
		return errors.New("stock-restart-launch")
	}
	_ = c.Wait()
	if ctx.Err() != nil {
		return errors.New("stock-restart-timeout")
	}
	return nil
}
func (s *service) findExact(path string, args ...string) (ident, bool) {
	if path == "" {
		return ident{}, false
	}
	entries, e := os.ReadDir(s.proc)
	if e != nil {
		return ident{}, false
	}
	var found ident
	want := append([]string{path}, args...)
	for _, de := range entries {
		pid, e := strconv.Atoi(de.Name())
		if e != nil || !de.IsDir() {
			continue
		}
		id := s.pid(pid)
		if !s.validExe(id, path) {
			continue
		}
		if len(args) > 0 {
			b, e := read(p(s.proc, de.Name(), "cmdline"), 4096)
			if e != nil || !bytes.Equal(b, []byte(strings.Join(want, "\x00")+"\x00")) {
				continue
			}
		}
		if found.PID != 0 {
			return ident{}, false
		}
		found = id
	}
	return found, s.alive(found)
}
func (s *service) stockVoice() bool {
	if s.stockProbe != nil {
		return s.stockProbe()
	}
	launcher, ok := s.findExact(s.launcherPath)
	if !ok {
		return false
	}
	exact, ok := s.findExact(s.launcherPath, "/system/vendor/quasar/launch.json")
	if !ok || exact != launcher {
		return false
	}
	platform, ok := s.findExact(s.mediaPath, "--platformd")
	if !ok {
		return false
	}
	proc, e := s.groupInfo(platform.PID)
	if e != nil || proc.id != platform || proc.parent != launcher.PID {
		return false
	}
	b, e := read(p(s.proc, strconv.Itoa(platform.PID), "maps"), 2<<20)
	if e != nil || !bytes.Contains(b, []byte("libyandex_evil.so")) {
		return false
	}
	for _, m := range []string{"street-alisa-port", "vqe_tap", "native_agent", "fixed-tee.so"} {
		if bytes.Contains(b, []byte(m)) {
			return false
		}
	}
	media, ok := s.mediad()
	if !ok {
		return false
	}
	mm, e := s.hasMap(media, p(s.d, "fixed-tee.so"))
	if e != nil || mm {
		return false
	}
	tcp, e := read(p(s.proc, "net/tcp"), 256<<10)
	if e != nil {
		return false
	}
	n := 0
	for _, row := range strings.Split(string(tcp), "\n") {
		f := strings.Fields(row)
		if len(f) >= 10 && f[1] == "0100007F:2693" && f[3] == "0A" {
			n++
		}
	}
	if n != 1 || !s.alive(launcher) || !s.alive(platform) {
		return false
	}
	// A q restart is insufficient if the existing Voice supervisor still owns
	// its lease and can take over again. Do not remove or rewrite its journals.
	f, e := os.OpenFile(p(s.b, "run", "service.lock"), os.O_RDWR|syscall.O_NOFOLLOW, 0)
	if e != nil {
		return false
	}
	defer f.Close()
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil
}
func (s *service) pauseBT() {
	if s.b != voicePath {
		return
	}
	for _, path := range []string{"/usr/bin/gdbus", "/bin/gdbus"} {
		if exists(path) {
			_ = command(4*time.Second, nil, path, "call", "--system", "--dest", "org.bluez", "--object-path", "/org/bluez/hci0/dev_"+strings.ReplaceAll(peerMAC, ":", "_"), "--method", "org.bluez.MediaControl1.Pause")
			return
		}
	}
}
func (s *service) originalVoice() bool {
	if !s.voiceReady() {
		return false
	}
	id, ok := s.mediad()
	if !ok {
		return false
	}
	has, e := s.hasMap(id, p(s.d, "fixed-tee.so"))
	return e == nil && !has
}
func (s *service) mapped(id ident, path string) bool {
	has, e := s.hasMapPath(id, path, true)
	return e == nil && has
}
func (s *service) hasMap(id ident, path string) (bool, error) {
	return s.hasMapPath(id, path, false)
}
func (s *service) hasMapPath(id ident, path string, intact bool) (bool, error) {
	if !s.alive(id) {
		return false, errors.New("mediad-not-live")
	}
	b, e := read(p(s.proc, strconv.Itoa(id.PID), "maps"), 2<<20)
	if e != nil || len(b) == 0 || !s.alive(id) {
		return false, errors.New("mediad-maps")
	}
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) >= 6 && f[5] == path && (!intact || len(f) == 6) {
			return true, nil
		}
	}
	return false, nil
}
func (s *service) mediad() (ident, bool) {
	entries, e := os.ReadDir(s.proc)
	if e != nil {
		return ident{}, false
	}
	var id ident
	for _, de := range entries {
		pid, e := strconv.Atoi(de.Name())
		if e != nil || !de.IsDir() {
			continue
		}
		d := p(s.proc, de.Name())
		if !same(p(d, "exe"), s.mediaPath) {
			continue
		}
		b, e := read(p(d, "cmdline"), 4096)
		if e != nil || !bytes.Equal(b, []byte(s.mediaPath+"\x00--mediad\x00")) {
			continue
		}
		next := s.pid(pid)
		if next.PID == 0 {
			continue
		}
		if id.PID != 0 {
			return ident{}, false
		}
		id = next
	}
	return id, id.PID != 0
}
func (s *service) validClient(id ident) bool {
	if !s.validExe(id, p(s.d, "snapclient")) {
		return false
	}
	b, e := read(p(s.proc, strconv.Itoa(id.PID), "status"), 32<<10)
	if e != nil {
		return false
	}
	want := map[string]string{"Uid:": "48261 48261 48261 48261", "Gid:": "29 29 29 29", "Groups:": "29", "NoNewPrivs:": "1"}
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) > 1 && want[f[0]] == strings.Join(f[1:], " ") {
			delete(want, f[0])
		}
	}
	return len(want) == 0
}
func addressHex(addr string) string {
	ip := net.ParseIP(addr).To4()
	if ip == nil {
		return ""
	}
	return fmt.Sprintf("%02X%02X%02X%02X", ip[3], ip[2], ip[1], ip[0])
}
func selectTCP(b []byte, local, remote, state string, inodes map[string]bool) bool {
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) < 10 || f[3] != state || !inodes[f[9]] {
			continue
		}
		if local != "" && f[1] != local {
			continue
		}
		if remote != "" && !strings.HasPrefix(f[2], remote) {
			continue
		}
		return true
	}
	return false
}
func (s *service) tcp(id ident, local, remote, state string) bool {
	if !s.alive(id) {
		return false
	}
	fd := p(s.proc, strconv.Itoa(id.PID), "fd")
	entries, e := os.ReadDir(fd)
	if e != nil || len(entries) > 512 {
		return false
	}
	owned := map[string]bool{}
	for _, f := range entries {
		link, e := os.Readlink(p(fd, f.Name()))
		if e == nil && strings.HasPrefix(link, "socket:[") && strings.HasSuffix(link, "]") {
			owned[link[8:len(link)-1]] = true
		}
	}
	b, e := read(p(s.proc, "net/tcp"), 256<<10)
	return e == nil && selectTCP(b, local, remote, state, owned) && s.alive(id)
}
func endpoint(ip string) string { return fmt.Sprintf("%s:%04X", addressHex(ip), streamPort) }
func (s *service) peer(id ident) bool {
	return s.tcp(id, endpoint(sourceIP), addressHex(rightIP)+":", "01")
}
func (s *service) clientLink(id ident) bool { return s.tcp(id, "", endpoint(sourceIP), "01") }

type stats [64]uint32

func readStats(path string, magic uint32) (stats, error) {
	var a stats
	b, e := read(path, 256)
	if e != nil || len(b) != 256 {
		return a, errors.New("stats-size")
	}
	for i := range a {
		a[i] = binary.LittleEndian.Uint32(b[i*4 : i*4+4])
	}
	if a[0] != magic {
		return a, errors.New("stats-magic")
	}
	return a, nil
}

var errRetry = errors.New("new-attempt-required")

func retryCause(label string) error { return fmt.Errorf("%s: %w", label, errRetry) }

// The bridge alone authorizes transitions, using the session nonce, the
// complete packet shape, the configured rate and a monotonic 24-bit tag.
// These files are sampled independently: tee attempt/config/send tags may
// lead the bridge, and its cumulative stale-tag rejects are not faults.
func bridgeSessionOK(b stats) bool {
	return b[50] == 1 && b[4] >= 1 && b[4] <= 0xffffff && b[8] == 0
}

func generation(t, b stats) error {
	if t[36] != 0 {
		return errors.New("capture-disabled")
	}
	if !bridgeSessionOK(b) {
		return errors.New("generation-or-session")
	}
	// The tee publishes config generation before rate. A zero rate still
	// being published is not a mismatch; the bridge validates every packet.
	if t[12] != 0 && t[13] != 0 && t[13] != 48000 {
		return errors.New("bad-capture-rate")
	}
	return nil
}

func bridgeStatsInitialized(b stats) bool {
	return b[2] == 5 && b[3] == 48000 && b[50] == 1
}

func (s *service) bridgeReady() bool {
	b, e := readStats(p(s.tee, "bridge.stats"), 0x31475242)
	return e == nil && bridgeStatsInitialized(b) && bridgeSessionOK(b)
}
func (s *service) teeHealth() error {
	t, e := readStats(p(s.tee, "tee.stats"), 0x31544554)
	if e != nil || t[2] != 6 || t[54] == 0 || t[58] != 1 {
		return errors.New("source-tee-stats")
	}
	b, e := readStats(p(s.tee, "bridge.stats"), 0x31475242)
	if e != nil || !bridgeStatsInitialized(b) {
		return errors.New("source-bridge-stats")
	}
	return generation(t, b)
}

const overrides = `pcm.!bluetooth-capture {
 type route
 slave.pcm "bluealsa:DEV=%s,PROFILE=a2dp"
 ttable.0.0 0.501187
 ttable.1.1 0.501187
}
pcm.!bluetooth { type route slave.pcm "speakers" slave.channels 2 ttable.0.0 1 ttable.1.1 1 }
pcm.!default { type route slave.pcm "speakers" slave.channels 2 ttable.0.0 1 ttable.1.1 1 }
`

func overlayLaunch(original []byte, env []string) ([]byte, error) {
	var root map[string]any
	d := json.NewDecoder(bytes.NewReader(original))
	d.UseNumber()
	if e := d.Decode(&root); e != nil || !json.Valid(original) {
		return nil, errors.New("launch-format")
	}
	nodes, ok := root["nodes"].([]any)
	if !ok {
		return nil, errors.New("launch-nodes")
	}
	n := 0
	for _, v := range nodes {
		node, ok := v.(map[string]any)
		if !ok {
			return nil, errors.New("launch-node")
		}
		tasks, ok := node["tasks"].([]any)
		if !ok {
			return nil, errors.New("launch-tasks")
		}
		for _, w := range tasks {
			task, ok := w.(map[string]any)
			if !ok {
				return nil, errors.New("launch-task")
			}
			if task["name"] != "mediad" {
				continue
			}
			n++
			arg, ok := task["arg"].([]any)
			if !ok || len(arg) != 1 || arg[0] != "--mediad" {
				return nil, errors.New("mediad-argv")
			}
			old, _ := task["envs"].([]any)
			if task["envs"] != nil && old == nil {
				return nil, errors.New("mediad-envs")
			}
			for _, o := range old {
				str, ok := o.(string)
				if !ok {
					return nil, errors.New("mediad-env")
				}
				k, _, _ := strings.Cut(str, "=")
				if k == "LD_PRELOAD" || k == "ALSA_CONFIG_PATH" || strings.HasPrefix(k, "BT_PCM_TEE_") {
					return nil, errors.New("mediad-env-conflict")
				}
			}
			for _, str := range env {
				old = append(old, str)
			}
			task["envs"] = old
		}
	}
	if n != 1 {
		return nil, errors.New("mediad-count")
	}
	return json.Marshal(root)
}
func (s *service) generate(session string, m map[string]string) error {
	conf := p(s.r, "mediad-alsa.conf")
	if e := atomic(conf, []byte(fmt.Sprintf("</usr/share/alsa/alsa.conf>\n@hooks.1 { func load files [ %q ] errors false }\n", p(s.r, "alsa-overrides.conf"))), false); e != nil {
		return e
	}
	if e := atomic(p(s.r, "alsa-overrides.conf"), []byte(fmt.Sprintf(overrides, peerMAC)), false); e != nil {
		return e
	}
	// A separately pinned helper validates the effective ALSA tree without opening PCM.
	if e := command(8*time.Second, []string{"ALSA_CONFIG_PATH=" + conf, "STEREO_PEER_MAC=" + peerMAC}, p(s.d, "check-alsa-silent")); e != nil {
		return errors.New("private-route-validation")
	}
	original, e := read(p(s.b, "launch.json"), 4<<20)
	if e != nil || sum(original) != m["launch.json"] {
		return errors.New("original-launch-changed")
	}
	b, e := overlayLaunch(original, []string{"LD_PRELOAD=" + p(s.d, "fixed-tee.so"), "ALSA_CONFIG_PATH=" + conf, "BT_PCM_TEE_A2DP=1", "BT_PCM_TEE_SUPPRESS_LOCAL=1", "BT_PCM_TEE_STATS=1", "BT_PCM_TEE_PLAYBACK_ROUTE=1", "BT_PCM_TEE_SESSION=" + session})
	if e != nil {
		return e
	}
	if e = atomic(p(s.r, "launch.json"), b, false); e != nil {
		return e
	}
	orig, e := read(p(s.b, "MANIFEST"), 8192)
	if e != nil {
		return e
	}
	old := m["launch.json"]
	var out strings.Builder
	for _, l := range strings.Split(strings.TrimSuffix(string(orig), "\n"), "\n") {
		f := strings.Fields(l)
		if len(f) != 2 {
			return errors.New("manifest-line")
		}
		if f[1] == "launch.json" {
			if f[0] != old {
				return errors.New("manifest-changed")
			}
			l = sum(b) + "  launch.json"
		}
		fmt.Fprintln(&out, l)
	}
	return atomic(p(s.r, "MANIFEST"), []byte(out.String()), false)
}

type running struct {
	s                               *service
	session                         string
	server, bridge, client, media   ident
	pulse                           int
	linkLoss                        int
	clientAttempts                  []time.Time
	reconnectDeadline, execDeadline time.Time
	manifestHash                    string
}

func (r *running) spawn(name, path string, env []string, args ...string) (ident, error) {
	c := withEnv(exec.Command(path, args...), env)
	if e := c.Start(); e != nil {
		return ident{}, e
	}
	id := r.s.pid(c.Process.Pid)
	go func() { _ = c.Wait() }()
	if e := r.s.saveID(name, id); e != nil {
		return ident{}, e
	}
	return id, nil
}
func (r *running) pulseIt() error {
	r.pulse++
	return atomic(p(r.s.r, "pulse"), []byte(strconv.Itoa(r.pulse)), false)
}
func (s *service) controller() error {
	// Must be a committed watchdog child; FD3 signals exit to that watchdog only.
	syscall.CloseOnExec(3)
	guard := s.loadID("watchdog")
	if guard.PID != os.Getppid() || !s.validExe(guard, p(s.d, "stereoctl")) || s.intent() != "ENABLED" || s.shuttingDown() {
		return errors.New("orphan")
	}
	// The parent records this PGID before opening the gate. If it dies
	// before then, EOF prevents *all* controller writes and execs.
	gate := os.NewFile(4, "controller-start-gate")
	if gate == nil {
		return errors.New("orphan-start-gate")
	}
	var permit [1]byte
	_, e := io.ReadFull(gate, permit[:])
	_ = gate.Close()
	if e != nil || permit[0] != 1 || s.loadID("controller") != s.pid(os.Getpid()) || !s.alive(guard) || s.shuttingDown() {
		return errors.New("orphan")
	}

	r := &running{s: s}
	if e := startup(s.role, r); e != nil {
		return e
	}
	_ = atomic(p(s.r, "stage"), []byte("monitor"), false)
	nextHealth := time.Now().Add(5 * time.Second)
	for {
		time.Sleep(time.Second)
		if s.intent() != "ENABLED" || s.shuttingDown() {
			return nil
		}
		now := time.Now()
		previous := r.client
		if e := r.monitorClient(now, func() error { return r.clientRecoveryGate(guard) }, func() (ident, error) {
			if !s.ownsWatchdog(guard) {
				return ident{}, errors.New("client-identity")
			}
			return r.spawnClient()
		}); e != nil {
			return r.recordHealth(e)
		}
		if previous != r.client {
			// The launch gate just ran the full health prerequisites. Publish
			// a pulse before waiting for the replacement client to connect.
			if e := r.pulseIt(); e != nil {
				return e
			}
			nextHealth = time.Now().Add(5 * time.Second)
			continue
		}
		if now.Before(nextHealth) {
			continue
		}
		nextHealth = now.Add(5 * time.Second)
		if e := r.health(guard); e != nil {
			e = r.recordHealth(e)
			if !s.holdCaptureFault(healthLabel(e)) {
				return e
			}
		}
		if e := r.pulseIt(); e != nil {
			return e
		}
	}
}
func (r *running) Do(step string) error {
	s := r.s
	if e := atomic(p(s.r, "stage"), []byte(step), false); e != nil {
		return e
	}
	if s.intent() != "ENABLED" || s.shuttingDown() || !s.alive(s.loadID("watchdog")) {
		return errors.New("stop-or-orphan")
	}
	var e error
	switch step {
	case "voice":
		r.manifestHash = digest(p(s.d, "MANIFEST"))
		if e = s.verifyPkg(); e != nil {
			return e
		}
		if r.manifestHash == "" || r.manifestHash != digest(p(s.d, "MANIFEST")) {
			return errors.New("package-manifest-changed")
		}
		if text("/system/vendor/quasar/version_full") != "0.376.1.20.4861173338.20261116.100" {
			return errors.New("firmware-version")
		}
		return until(120*time.Second, 2*time.Second, func() (bool, error) { return s.network() && s.memSafe() && s.voiceReady(), nil })
	case "prepare":
		if e = s.stageClient(); e != nil {
			return e
		}
		if e = command(5*time.Second, nil, p(s.d, "run-client"), "--identity"); e != nil {
			return e
		}
		if s.role == "right" {
			return nil
		}
		for _, n := range []string{"launch.json", "MANIFEST"} {
			count, e := s.mountCount(p(s.b, n), false)
			if e != nil || count != 0 {
				return errors.New("voice-already-mounted")
			}
		}
		m, e := s.voiceBaseline()
		if e != nil {
			return e
		}
		if e = s.ensureBackup(); e != nil {
			return e
		}
		r.session, e = nonce()
		if e != nil {
			return e
		}
		if e = s.generate(r.session, m); e != nil {
			return e
		}
		return s.stageTee()
	case "server":
		if e = s.installACL(); e != nil {
			return e
		}
		if e = os.Mkdir(p(s.r, "state"), 0700); e != nil {
			return e
		}
		conf := p(s.r, "server.conf")
		if e = atomic(conf, []byte(fmt.Sprintf("[server]\ndatadir = %s\nmdns_enabled = false\nthreads = 1\n[http]\nenabled = false\n[tcp-control]\nenabled = false\n[tcp-streaming]\nbind_to_address = %s\nport = %d\n[logging]\nsink = null\n[stream]\nbuffer = 400\nsource = tcp://127.0.0.1:4953?name=bluetooth_stereo&mode=server&codec=pcm&sampleformat=48000:16:2&chunk_ms=20\n", p(s.r, "state"), sourceIP, streamPort)), false); e != nil {
			return e
		}
		r.server, e = r.spawn("server", p(s.d, "stereoctl"), nil, "_server")
		return e
	case "bridge":
		r.bridge, e = r.spawn("bridge", p(s.d, "pcm-bridge"), []string{"BT_PCM_BRIDGE_STATS=1", "BT_PCM_BRIDGE_GENERATIONS=1"}, "48000", "4953", r.session, "1")
		r.session = ""
		return e
	case "peer":
		e = until(90*time.Second, time.Second, func() (bool, error) {
			if !s.alive(r.server) || !s.alive(r.bridge) || !s.network() || s.verifyACL() != nil {
				return false, errors.New("transport-not-live")
			}
			return s.bridgeReady() && s.validExe(r.server, p(s.d, "snapserver")) && s.tcp(r.server, endpoint(sourceIP), "", "0A") && s.peer(r.server), nil
		})
		if errors.Is(e, errDeadline) && s.bridgeReady() && s.validExe(r.server, p(s.d, "snapserver")) && s.tcp(r.server, endpoint(sourceIP), "", "0A") && !s.peer(r.server) {
			return retryCause("peer-wait")
		}
		return e
	case "takeover":
		if !s.network() || !s.memSafe() || !s.ramSafe() || !s.originalVoice() || !s.bridgeReady() || s.verifyACL() != nil {
			return errors.New("pre-takeover-gate")
		}
		if !s.peer(r.server) {
			return retryCause("peer-wait")
		}
		if e = s.verifyBackup(true); e != nil {
			return e
		}
		if e = atomic(p(s.r, "txn"), []byte(s.boot+"\n"), false); e != nil {
			return e
		}
		s.pauseBT()
		if e = command(108*time.Second, nil, p(s.b, "stack.sh"), "stop"); e != nil {
			return errors.New("voice-stop")
		}
		if s.intent() != "ENABLED" || s.shuttingDown() || !s.network() || !s.ramSafe() || !s.bridgeReady() || s.verifyACL() != nil {
			return errors.New("pre-bind-gate")
		}
		if !s.peer(r.server) {
			return retryCause("peer-wait")
		}
		for _, n := range []string{"launch.json", "MANIFEST"} {
			if e = s.mount(p(s.r, n), p(s.b, n)); e != nil {
				return e
			}
			if !same(p(s.r, n), p(s.b, n)) {
				return errors.New("bind-readback")
			}
		}
		if _, e = s.voiceBaseline(); e != nil {
			return e
		}
		return command(10*time.Second, nil, s.hook, "start")
	case "changed-voice":
		return until(changedVoiceWait, 2*time.Second, func() (bool, error) {
			if !s.alive(r.server) || !s.alive(r.bridge) || s.verifyACL() != nil {
				return false, errors.New("transport-not-live")
			}
			if !s.peer(r.server) {
				return false, retryCause("peer-wait")
			}
			if !s.voiceReady() {
				return false, nil
			}
			id, ok := s.mediad()
			if !ok || !s.mapped(id, p(s.d, "fixed-tee.so")) {
				return false, nil
			}
			if !s.bridgeReady() {
				return false, errors.New("bridge-down")
			}
			if e := s.teeHealth(); e != nil {
				return false, r.recordHealth(e)
			}
			r.media = id
			return true, nil
		})
	case "client":
		r.client, e = r.spawnClient()
		return e
	case "ready":
		span := 25 * time.Second
		if s.role == "right" {
			span = 150 * time.Second
		}
		e = until(span, time.Second, func() (bool, error) {
			if !s.alive(r.client) {
				return false, errors.New("client-down")
			}
			return s.validClient(r.client) && s.clientLink(r.client), nil
		})
		if e != nil {
			if errors.Is(e, errDeadline) && s.role == "right" && s.validClient(r.client) {
				return retryCause("peer-wait")
			}
			return e
		}
		if e = r.health(s.loadID("watchdog")); e != nil {
			return r.recordHealth(e)
		}
		if e = r.pulseIt(); e != nil {
			return e
		}
		if s.role == "old" {
			return s.phase("source-linked")
		}
		return s.phase("renderer-linked")
	}
	return errors.New("unknown-stage")
}

func (r *running) spawnClient() (ident, error) {
	s := r.s
	side, host := "left", "old"
	if s.role == "right" {
		side, host = "right", "new"
	}
	return r.spawn("client", p(s.d, "run-client"), []string{"ALSA_CONFIG_PATH=" + p(s.stage, "route-alsa.conf")}, "--", fmt.Sprintf("tcp://%s:%d", sourceIP, streamPort), "--hostID", "street-stereo-"+host, "--player=alsa", "--soundcard=street_"+side, "--sampleformat=48000:16:*", "--mixer=none")
}

var errRecoveryExhausted = errors.New("client-recovery-exhausted")

func (r *running) monitorClient(now time.Time, verify func() error, launch func() (ident, error)) error {
	s := r.s
	if s.intent() != "ENABLED" || s.shuttingDown() {
		return nil
	}
	if s.loadID("client") != r.client {
		return errors.New("client-identity")
	}
	if s.validClient(r.client) {
		if !r.reconnectDeadline.IsZero() {
			if s.clientLink(r.client) {
				r.reconnectDeadline, r.execDeadline = time.Time{}, time.Time{}
				r.linkLoss = 0
				return atomic(p(s.r, "stage"), []byte("monitor"), false)
			}
			if !now.Before(r.reconnectDeadline) {
				return fmt.Errorf("client-reconnect-timeout: %w", errRecoveryExhausted)
			}
		}
		return nil
	}
	if now.Before(r.execDeadline) && s.validExe(r.client, p(s.d, "run-client")) {
		return nil
	}
	gone, e := s.processGone(r.client)
	if e != nil || !gone {
		return errors.New("client-identity")
	}
	if e = r.recordHealth(errors.New("client-absent")); healthLabel(e) != "client-absent" {
		return e
	}
	for len(r.clientAttempts) > 0 && now.Sub(r.clientAttempts[0]) >= 5*time.Minute {
		r.clientAttempts = r.clientAttempts[1:]
	}
	if len(r.clientAttempts) >= 3 {
		return errRecoveryExhausted
	}
	if e = verify(); e != nil {
		return e
	}
	// Serialize the last intent check with STOP/DISABLED and the actual fork;
	// never keep the intent lock across expensive probes or socket readiness.
	lock, e := s.lock("intent", true)
	if e != nil {
		return e
	}
	defer lock.Close()
	if s.intent() != "ENABLED" || s.shuttingDown() {
		return nil
	}
	gone, e = s.processGone(r.client)
	if e != nil || !gone || s.loadID("client") != r.client {
		return errors.New("client-identity")
	}
	r.clientAttempts = append(r.clientAttempts, now)
	id, e := launch()
	if e != nil {
		return errors.New("client-spawn")
	}
	if id.PID <= 1 || id.Tick == 0 || s.loadID("client") != id {
		return errors.New("client-identity")
	}
	r.client = id
	started := time.Now()
	r.execDeadline, r.reconnectDeadline = started.Add(2*time.Second), started.Add(8*time.Second)
	return atomic(p(s.r, "stage"), []byte("client-reconnecting"), false)
}

func (s *service) ownsWatchdog(guard ident) bool {
	return guard.PID == os.Getppid() && s.loadID("watchdog") == guard && s.validExe(guard, p(s.d, "stereoctl")) && s.loadID("controller") == s.pid(os.Getpid())
}

func (r *running) recoveryIntegrity() bool {
	s := r.s
	if r.manifestHash == "" || r.manifestHash != digest(p(s.d, "MANIFEST")) || s.verifyPkg() != nil || !s.stagedClientIntact() {
		return false
	}
	if s.role == "right" {
		return !s.hasTxn()
	}
	if text(p(s.r, "txn")) != s.boot || !s.owns(s.tee) || s.verifyBackup(false) != nil {
		return false
	}
	for _, n := range []string{"launch.json", "MANIFEST"} {
		target := p(s.b, n)
		count, e := s.mountCount(target, false)
		if e != nil || count != 1 || !same(target, p(s.r, n)) {
			return false
		}
	}
	_, e := s.voiceBaseline()
	return e == nil
}

func (s *service) stagedClientIntact() bool {
	st, e := os.Lstat(s.stage)
	if e != nil || !st.IsDir() || st.Mode().Perm() != 0711 || int(st.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() || !s.owns(s.stage) {
		return false
	}
	if count, e := s.mountCount(s.stage, true); e != nil || count != 0 {
		return false
	}
	for _, name := range []string{"snapclient", "lib", "route-alsa.conf"} {
		if target, e := os.Readlink(p(s.stage, name)); e != nil || target != p(s.d, name) {
			return false
		}
	}
	return true
}

func (r *running) clientRecoveryGate(guard ident) error {
	s := r.s
	if !s.ownsWatchdog(guard) || !s.validExe(s.loadID("rescue"), p(s.d, "stereoctl")) || !s.network() || !s.memSafe() || !s.ramSafe() {
		return errors.New("health")
	}
	if !r.recoveryIntegrity() {
		return errors.New("client-integrity")
	}
	if s.role == "old" {
		if e := s.verifyACL(); e != nil {
			return e
		}
		if e := r.sourceHealth(); e != nil {
			// Only an independently confirmed source disappearance may escalate
			// a concurrent client loss to a full retry. No other client recovery
			// prerequisite failure should restart the entire service.
			if sourceDisappearance(healthLabel(e)) {
				return e
			}
			return errors.New(healthLabel(e))
		}
		if !s.tcp(r.server, endpoint(sourceIP), "", "0A") {
			return errors.New("source-server-listener")
		}
	}
	if !s.voiceReady() {
		return errors.New("voice-not-ready")
	}
	return nil
}

// These are the only source faults eligible for a full retry. They are
// also the only labels that consume the source-specific watchdog budget.
func sourceDisappearance(label string) bool {
	switch label {
	case "source-server-absent", "source-bridge-absent", "source-media-absent":
		return true
	default:
		return false
	}
}

func healthLabel(e error) string { return failureLabel(strings.SplitN(e.Error(), ":", 2)[0]) }
func failureLabel(label string) string {
	switch label {
	case "source-server-absent", "source-bridge-absent", "source-media-absent",
		"source-server-identity", "source-bridge-identity", "source-media-identity", "source-tee-map", "source-integrity", "source-server-listener", "source-tee-stats", "source-bridge-stats",
		"source-health", "stats-size", "stats-magic", "stats-not-ready", "generation-or-session",
		"bad-capture-rate", "capture-disabled", "voice-not-ready", "link-loss", "acl-health", "acl-journal",
		"client-absent", "client-identity", "client-integrity", "client-spawn", "client-recovery-exhausted", "client-reconnect-timeout", "health":
		return label
	default:
		return "none"
	}
}

func (r *running) recordHealth(e error) error {
	label := healthLabel(e)
	if label == "none" {
		label = "health"
	}
	// Fixed-size allowlisted metadata; untouched by transport and Voice cleanup.
	if atomic(p(r.s.r, "failure"), []byte(label+"\n"), false) != nil || atomic(p(r.s.r, "stage"), []byte(label+"\n"), false) != nil {
		return errors.New("failure-record-write")
	}
	return e
}

// A missing /proc entry or matching zombie is evidence of disappearance;
// bad reads and reused PIDs are not permission to start a second worker.
func (s *service) processGone(id ident) (bool, error) {
	if id.PID <= 1 || id.Tick == 0 || id.Boot != s.boot {
		return false, errors.New("process-identity")
	}
	g, e := s.groupInfo(id.PID)
	if os.IsNotExist(e) {
		if _, e = os.Lstat(p(s.proc, strconv.Itoa(id.PID))); os.IsNotExist(e) && text(p(s.proc, "sys/kernel/random/boot_id")) == s.boot {
			return true, nil
		}
		// The directory may have still existed during an exiting process's stat read.
		g, e = s.groupInfo(id.PID)
	}
	if e != nil || g.id != id {
		return false, errors.New("process-identity")
	}
	return g.dead, nil
}

func (r *running) sourceHealth() error {
	s := r.s
	var absent error
	for _, item := range []struct {
		name, exe string
		id        ident
	}{
		{"server", p(s.d, "snapserver"), r.server},
		{"bridge", p(s.d, "pcm-bridge"), r.bridge},
		{"media", s.mediaPath, r.media},
	} {
		valid := s.validExe(item.id, item.exe)
		if valid && item.name == "media" {
			if !s.mapped(item.id, p(s.d, "fixed-tee.so")) {
				if gone, e := s.processGone(item.id); e == nil && gone {
					valid = false
				} else {
					return errors.New("source-tee-map")
				}
			}
		}
		if valid {
			continue
		}
		gone, e := s.processGone(item.id)
		if e != nil || !gone {
			return errors.New("source-" + item.name + "-identity")
		}
		if absent == nil {
			absent = retryCause("source-" + item.name + "-absent")
		}
	}
	if absent != nil {
		return absent
	}
	return s.teeHealth()
}

func (r *running) checkedSourceHealth() error {
	e := r.sourceHealth()
	if e != nil && sourceDisappearance(healthLabel(e)) && !r.recoveryIntegrity() {
		return errors.New("source-integrity")
	}
	return e
}

func (r *running) health(guard ident) error {
	s := r.s
	if !s.alive(guard) || !s.network() || !s.memSafe() || !s.ramSafe() {
		return errors.New("health")
	}
	pending := !r.reconnectDeadline.IsZero()
	if !pending && !s.validClient(r.client) {
		if gone, e := s.processGone(r.client); e == nil && gone {
			return nil
		} // fast monitor owns this transition
		return errors.New("client-identity")
	}
	links := pending || s.clientLink(r.client)
	if s.role == "old" {
		if e := s.verifyACL(); e != nil {
			return e
		}
		if e := r.checkedSourceHealth(); e != nil {
			return e
		}
		links = links && s.peer(r.server)
	}
	if links {
		r.linkLoss = 0
	} else {
		r.linkLoss++
		if r.linkLoss >= 3 {
			return retryCause("link-loss")
		}
	}
	if !s.voiceReady() {
		// Voice probes can take several seconds. A tracked source may have
		// disappeared after the first check while the probe was in flight.
		if s.role == "old" {
			if e := r.checkedSourceHealth(); e != nil {
				return e
			}
		}
		return errors.New("voice-not-ready")
	}
	return nil
}
func (s *service) asServer() error {
	w := s.loadID("controller")
	if !s.alive(w) || w.PID != os.Getppid() || s.role != "old" || s.intent() != "ENABLED" || s.shuttingDown() {
		return errors.New("orphan-server")
	}
	if e := s.verifyACL(); e != nil {
		return e
	}
	// Snapserver may save client metadata, never PCM; cap the only regular file
	// it can write in its private tmpfs datadir. stdout/stderr are /dev/null.
	if e := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: 256 << 10, Max: 256 << 10}); e != nil {
		return e
	}
	path := p(s.d, "snapserver")
	return syscall.Exec(path, []string{path, "-c", p(s.r, "server.conf")}, withEnv(&exec.Cmd{}, []string{"LD_LIBRARY_PATH=" + p(s.d, "lib"), "OMP_NUM_THREADS=1"}).Env)
}
