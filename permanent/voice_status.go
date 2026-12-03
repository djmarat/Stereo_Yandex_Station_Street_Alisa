package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// Native equivalent of the compatible Voice status gate.
// The platform listener is a presence check in that script; ownership is
// mandatory for the client control and relay listeners, not accepted sockets.
type voiceProbe struct {
	proc, base, launcher, platform, agentExe string
	app                                      func(context.Context, int) string
	readStat                                 func(context.Context, string, int64) ([]byte, error) // offline errno injection
}

type voiceSnapshot struct {
	boot                                                         string
	supervisor, launcher, platform, holder, client, agent, relay voicePID
	controlInode, relayInode                                     string
	ready, relaySocket                                           os.FileInfo
	executables                                                  [7]os.FileInfo
}

type voicePID struct {
	pid  int
	tick uint64
}

func (id voicePID) dir(proc string) string { return p(proc, strconv.Itoa(id.pid)) }

// Only regular proc pseudo-files and known runtime files are read. In
// particular, don't block opening a substituted FIFO or follow a symlink.
func voiceRead(ctx context.Context, path string, limit int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, errors.New("voice-file")
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, errors.New("voice-size")
	}
	return b, ctx.Err()
}

func voiceNumber(s string) uint64 {
	if s == "" || strings.Trim(s, "0123456789") != "" {
		return 0
	}
	n, e := strconv.ParseUint(s, 10, 64)
	if e != nil {
		return 0
	}
	return n
}
func voicePIDNumber(s string) int {
	n := voiceNumber(s)
	if n <= 1 || n > 1<<22 || s != strconv.FormatUint(n, 10) {
		return 0
	}
	return int(n)
}
func (v voiceProbe) process(ctx context.Context, pid int) (voicePID, string, error) {
	id := voicePID{pid: pid}
	read := v.readStat
	if read == nil {
		read = voiceRead
	}
	b, e := read(ctx, p(id.dir(v.proc), "stat"), 8192)
	if e != nil {
		return voicePID{}, "", e
	}
	left, right := bytes.Index(b, []byte(" (")), bytes.LastIndex(b, []byte(") "))
	if left < 0 || right <= left+2 || string(b[:left]) != strconv.Itoa(pid) {
		return voicePID{}, "", errors.New("voice-stat")
	}
	f := bytes.Fields(b[right+2:])
	// Reject zombies/dead tasks, unknown states and missing/invalid ticks.
	if len(f) >= 20 && len(f[0]) == 1 && strings.ContainsRune("RSDTtWPIK", rune(f[0][0])) {
		id.tick = voiceNumber(string(f[19]))
	}
	return id, string(b[left+2 : right]), nil
}

func voiceNames(ctx context.Context, path string, visit func(string) bool) bool {
	if ctx.Err() != nil {
		return false
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	for n := 0; n < 32768 && ctx.Err() == nil; {
		names, e := f.Readdirnames(128)
		n += len(names)
		for _, name := range names {
			if !visit(name) {
				return false
			}
		}
		if e == io.EOF {
			return n <= 32768 && ctx.Err() == nil
		}
		if e != nil {
			return false
		}
	}
	return false
}

func (v voiceProbe) candidates(ctx context.Context) (launchers, platforms, agents []voicePID, ok bool) {
	names := []string{filepath.Base(v.launcher), filepath.Base(v.platform), "aplay"}
	kernelName := func(s string) string {
		if len(s) > 15 {
			return s[:15]
		}
		return s
	}
	ok = voiceNames(ctx, v.proc, func(name string) bool {
		pid := voicePIDNumber(name)
		if pid == 0 {
			return true
		}
		id, comm, e := v.process(ctx, pid)
		if e != nil {
			// A task can exit after enumeration or even after its stat
			// file was opened. Only discovery may skip vanished tasks;
			// required identities still have to be found and rechecked.
			return errors.Is(e, syscall.ENOENT) || errors.Is(e, syscall.ESRCH)
		}
		if id.tick == 0 {
			return true
		}
		switch comm {
		case kernelName(names[0]):
			// Linux truncates quasar_launcher2 in /proc/<pid>/stat.
			exe, _ := os.Readlink(p(id.dir(v.proc), "exe"))
			args, _ := voiceRead(ctx, p(id.dir(v.proc), "cmdline"), 8192)
			arg0, _, _ := strings.Cut(string(args), "\x00")
			if filepath.Base(exe) == names[0] || filepath.Base(arg0) == names[0] {
				launchers = append(launchers, id)
			}
		case kernelName(names[1]):
			platforms = append(platforms, id)
		case kernelName(names[2]):
			agents = append(agents, id)
		}
		return true
	})
	return
}

func voiceFields(b []byte, key string) []string {
	var out []string
	for _, line := range bytes.Split(b, []byte{'\n'}) {
		if !bytes.HasPrefix(line, []byte(key)) {
			continue
		}
		f := strings.Fields(string(line))
		if len(f) == 0 || f[0] != key {
			continue
		}
		if out != nil {
			return nil
		}
		out = f[1:]
	}
	return out
}
func (id voicePID) status(ctx context.Context, proc string, parent int, restricted bool) bool {
	b, e := voiceRead(ctx, p(id.dir(proc), "status"), 32<<10)
	if e != nil {
		return false
	}
	if parent > 0 && strings.Join(voiceFields(b, "PPid:"), " ") != strconv.Itoa(parent) {
		return false
	}
	if !restricted {
		return true
	}
	for key, want := range map[string]string{"Uid:": "48261 48261 48261 48261", "Gid:": "29 29 29 29", "Groups:": "29 104", "NoNewPrivs:": "1"} {
		if strings.Join(voiceFields(b, key), " ") != want {
			return false
		}
	}
	cap := voiceFields(b, "CapEff:")
	return len(cap) == 1 && strings.Trim(cap[0], "0") == ""
}
func (id voicePID) exe(proc, path string) bool {
	got, e := os.Readlink(p(id.dir(proc), "exe"))
	return e == nil && got == path && same(p(id.dir(proc), "exe"), path)
}
func (id voicePID) args(ctx context.Context, proc string, args ...string) bool {
	b, e := voiceRead(ctx, p(id.dir(proc), "cmdline"), 8192)
	return e == nil && string(b) == strings.Join(args, "\x00")+"\x00"
}
func (id voicePID) owns(ctx context.Context, proc, inode string) bool {
	found := false
	want := "socket:[" + inode + "]"
	ok := voiceNames(ctx, p(id.dir(proc), "fd"), func(fd string) bool {
		if found {
			return true
		}
		if fd == "" || strings.Trim(fd, "0123456789") != "" {
			return false
		}
		got, e := os.Readlink(p(id.dir(proc), "fd", fd))
		if e != nil {
			return os.IsNotExist(e)
		}
		found = got == want
		return true
	})
	return ok && found
}

func voiceMaps(ctx context.Context, proc string, id voicePID, vendor bool, path string) bool {
	b, e := voiceRead(ctx, p(id.dir(proc), "maps"), 4<<20)
	if e != nil {
		return false
	}
	exact, dsp := false, false
	for _, row := range bytes.Split(b, []byte{'\n'}) {
		f := strings.Fields(string(row))
		if len(f) != 6 || len(f[1]) != 4 {
			continue
		}
		if f[5] == path && f[1][0] == 'r' && f[1][2] == 'x' {
			exact = true
		}
		if filepath.Base(f[5]) == "libyandex_evil.so" {
			dsp = true
		}
	}
	return exact && (!vendor || dsp)
}

func voiceTCP(ctx context.Context, proc string) (platform bool, control string) {
	count := 0
	for _, name := range []string{"tcp", "tcp6"} {
		b, e := voiceRead(ctx, p(proc, "net", name), 4<<20)
		if e != nil {
			return false, ""
		}
		for i, row := range bytes.Split(b, []byte{'\n'}) {
			f := strings.Fields(string(row))
			if i == 0 {
				if len(f) < 4 || f[0] != "sl" || f[1] != "local_address" || f[3] != "st" {
					return false, ""
				}
				continue
			}
			if len(f) == 0 {
				continue
			}
			if len(f) < 10 || !strings.HasSuffix(f[0], ":") {
				return false, ""
			}
			if f[3] != "0A" {
				continue
			}
			if name == "tcp" && f[1] == "0100007F:2693" {
				platform = true
			}
			if strings.HasSuffix(f[1], ":46A0") {
				count++
				if name == "tcp" && f[1] == "0100007F:46A0" && voiceNumber(f[9]) > 0 {
					control = f[9]
				}
			}
		}
	}
	if count != 1 {
		control = ""
	}
	return
}

func voiceRelay(ctx context.Context, proc, path string, id voicePID) (string, os.FileInfo) {
	st, e := os.Lstat(path)
	if e != nil || st.Mode()&os.ModeSocket == 0 {
		return "", nil
	}
	b, e := voiceRead(ctx, p(proc, "net/unix"), 4<<20)
	if e != nil {
		return "", nil
	}
	inode := ""
	for i, row := range bytes.Split(b, []byte{'\n'}) {
		f := strings.Fields(string(row))
		if i == 0 {
			if len(f) != 8 || f[6] != "Inode" || f[7] != "Path" {
				return "", nil
			}
			continue
		}
		if len(f) == 0 {
			continue
		}
		if len(f) < 7 {
			return "", nil
		}
		if len(f) == 8 && f[7] == path && f[3] == "00010000" && f[4] == "0001" && f[5] == "01" {
			if inode != "" || voiceNumber(f[6]) == 0 {
				return "", nil
			}
			inode = f[6]
		}
	}
	if inode == "" || !id.owns(ctx, proc, inode) {
		return "", nil
	}
	return inode, st
}

func (v voiceProbe) holderOK(ctx context.Context, r string, id voicePID) bool {
	if !id.exe(v.proc, p(v.base, "holder")) || !id.status(ctx, v.proc, 0, true) {
		return false
	}
	b, e := voiceRead(ctx, p(r, "holder.state"), 4096)
	if e != nil {
		return false
	}
	marker := false
	for _, line := range bytes.Split(b, []byte{'\n'}) {
		if bytes.HasPrefix(line, []byte("rc=+0000000000 ")) {
			marker = true
			break
		}
	}
	if !marker {
		return false
	}
	b, e = voiceRead(ctx, p(v.proc, "sysvipc/sem"), 256<<10)
	if e != nil {
		return false
	}
	found := false
	for i, line := range bytes.Split(b, []byte{'\n'}) {
		f := strings.Fields(string(line))
		if i == 0 {
			if len(f) < 6 || strings.Join(f[:6], " ") != "key semid perms nsems uid gid" {
				return false
			}
			continue
		}
		if len(f) == 0 {
			continue
		}
		if len(f) < 6 {
			return false
		}
		if f[0] == "1028" {
			if f[2] != "600" || f[4] != "48261" || f[5] != "29" {
				return false
			}
			found = true
		}
	}
	return found
}

func (v voiceProbe) snapshot(ctx context.Context) (s voiceSnapshot, verdict string) {
	r := p(v.base, "run")
	for _, path := range []string{p(v.base, "DISABLED"), p(r, "STOP")} {
		if _, e := os.Lstat(path); !os.IsNotExist(e) {
			return s, "disabled"
		}
	}
	st, e := os.Lstat(r)
	if e != nil || !st.IsDir() {
		return s, "marker"
	}
	s.ready, e = os.Lstat(p(r, "READY"))
	if e != nil || !s.ready.Mode().IsRegular() {
		return s, "marker"
	}
	b, e := voiceRead(ctx, p(v.proc, "sys/kernel/random/boot_id"), 128)
	if e != nil {
		return s, "supervisor"
	}
	s.boot = strings.TrimSpace(string(b))
	if !validBoot(s.boot) {
		return s, "supervisor"
	}
	getPID := func(name string) voicePID {
		raw, e := voiceRead(ctx, p(r, name+".pid"), 32)
		if e != nil {
			return voicePID{}
		}
		pid := voicePIDNumber(strings.TrimSpace(string(raw)))
		if pid == 0 {
			return voicePID{}
		}
		id, _, _ := v.process(ctx, pid)
		return id
	}
	s.supervisor = getPID("supervisor")
	b, e = voiceRead(ctx, p(r, "TAKEOVER"), 256)
	f := strings.Fields(string(b))
	if e != nil || s.supervisor.tick == 0 || len(f) != 3 || f[0] != s.boot || voicePIDNumber(f[1]) != s.supervisor.pid || voiceNumber(f[2]) != s.supervisor.tick || !s.supervisor.args(ctx, v.proc, "/bin/sh", p(v.base, "stack.sh"), "supervise") {
		return s, "supervisor"
	}
	l, pm, a, ok := v.candidates(ctx)
	if !ok || len(l) != 1 {
		return s, "pair"
	}
	s.launcher = l[0]
	if !s.launcher.exe(v.proc, v.launcher) || !s.launcher.args(ctx, v.proc, v.launcher, p(v.base, "launch.json")) {
		return s, "pair"
	}
	for _, id := range pm {
		if id.args(ctx, v.proc, v.platform, "--platformd") {
			if s.platform.pid != 0 {
				return s, "pair"
			}
			s.platform = id
		}
	}
	if s.platform.pid == 0 || !s.platform.exe(v.proc, v.platform) || !s.platform.status(ctx, v.proc, s.launcher.pid, false) || !voiceMaps(ctx, v.proc, s.platform, true, p(v.base, "vqe_tap_mango_dsp.so")) {
		return s, "pair"
	}
	upstream, control := voiceTCP(ctx, v.proc)
	if !upstream {
		return s, "pair"
	}
	s.holder = getPID("holder")
	if s.holder.tick == 0 || !s.holder.status(ctx, v.proc, s.supervisor.pid, false) || !v.holderOK(ctx, r, s.holder) {
		return s, "holder"
	}
	s.client = getPID("client")
	client := p(v.base, "client.armhf")
	if s.client.tick == 0 || !s.client.exe(v.proc, client) || !s.client.args(ctx, v.proc, client, "serve", p(v.base, "state")) || !s.client.status(ctx, v.proc, s.supervisor.pid, true) {
		return s, "client"
	}
	if control == "" || !s.client.owns(ctx, v.proc, control) {
		return s, "control"
	}
	s.controlInode = control
	agentExe, e := filepath.EvalSymlinks(v.agentExe)
	if e != nil {
		return s, "agent"
	}
	path := p(v.base, "native_agent.so")
	for _, id := range a {
		if id.exe(v.proc, agentExe) && id.args(ctx, v.proc, "aplay", "--version", "--alice-native-agent", path) && id.status(ctx, v.proc, s.client.pid, true) && voiceMaps(ctx, v.proc, id, false, path) {
			if s.agent.pid != 0 {
				return s, "agent"
			}
			s.agent = id
		}
	}
	if s.agent.pid == 0 {
		return s, "agent"
	}
	s.relay = getPID("relay")
	relay := p(v.base, "relay")
	if s.relay.tick == 0 || !s.relay.exe(v.proc, relay) || !s.relay.args(ctx, v.proc, relay, "serve") || !s.relay.status(ctx, v.proc, s.supervisor.pid, false) {
		return s, "relay"
	}
	s.relayInode, s.relaySocket = voiceRelay(ctx, v.proc, p(r, "relay.sock"), s.relay)
	if s.relayInode == "" {
		return s, "relay"
	}
	for i, id := range []voicePID{s.supervisor, s.launcher, s.platform, s.holder, s.client, s.agent, s.relay} {
		s.executables[i], e = os.Stat(p(id.dir(v.proc), "exe"))
		after, _, _ := v.process(ctx, id.pid)
		if e != nil || !s.executables[i].Mode().IsRegular() || after != id {
			return s, "changed"
		}
	}
	return s, "ready"
}

func (v voiceProbe) check(ctx context.Context) string {
	if ctx.Err() != nil {
		return "timeout"
	}
	first, status := v.snapshot(ctx)
	if ctx.Err() != nil {
		return "timeout"
	}
	if status != "ready" {
		return status
	}
	if v.app == nil {
		return "app-unavailable"
	}
	status = v.app(ctx, first.client.pid)
	if ctx.Err() != nil {
		return "timeout"
	}
	if status != "ready" {
		return status
	}
	second, status := v.snapshot(ctx)
	if ctx.Err() != nil {
		return "timeout"
	}
	if status != "ready" {
		return "changed"
	}
	stable := os.SameFile(first.ready, second.ready) && os.SameFile(first.relaySocket, second.relaySocket)
	for i, info := range first.executables {
		stable = stable && os.SameFile(info, second.executables[i])
	}
	first.executables, second.executables = [7]os.FileInfo{}, [7]os.FileInfo{}
	first.ready, first.relaySocket, second.ready, second.relaySocket = nil, nil, nil, nil
	if !stable || first != second {
		return "changed"
	}
	return "ready"
}
