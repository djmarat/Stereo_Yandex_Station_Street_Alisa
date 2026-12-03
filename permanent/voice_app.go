package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

const voiceAppOutputLimit = 128 << 10
const streetSetpriv = "/bin/setpriv" // confirmed vendor BusyBox applet

// The authenticated app protocol is deliberately delegated to the same
// installed client as stack.sh: setpriv -> dispatch -> client, by exec (one
// child). dispatch also refuses to exec the client unless NoNewPrivs is set.
// Only the Voice client reads its own auth; stereoctl has no auth-file access.
func voiceAppCommand(ctx context.Context, setpriv, dispatch string) *exec.Cmd {
	c := withEnv(exec.CommandContext(ctx, setpriv, "--no-new-privs", dispatch, "status"), nil)
	c.WaitDelay = 100 * time.Millisecond
	return c
}

func voiceRootOwned(st os.FileInfo) bool {
	info, ok := st.Sys().(*syscall.Stat_t)
	return ok && info.Uid == 0 && st.Mode().Perm()&0022 == 0
}

func voiceTrustedDir(path string) bool {
	st, e := os.Lstat(path)
	return e == nil && st.IsDir() && voiceRootOwned(st)
}

// The dispatcher, its hardcoded client, and its hardcoded preload must be
// direct root-controlled files, not symlinks or shell scripts. The vendor
// setpriv applet can be a symlink to its BusyBox ELF.
func voiceTrustedELF(path string, executable bool) bool {
	f, e := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if e != nil {
		return false
	}
	defer f.Close()
	st, e := f.Stat()
	if e != nil || !st.Mode().IsRegular() || !voiceRootOwned(st) || (executable && st.Mode().Perm()&0100 == 0) {
		return false
	}
	var magic [4]byte
	_, e = io.ReadFull(f, magic[:])
	return e == nil && string(magic[:]) == "\x7fELF"
}

func (v voiceProbe) query(ctx context.Context, pid int) string {
	// Resolve only the fixed vendor helper, never search PATH. Execute the
	// original path so a BusyBox symlink still gets the setpriv argv[0].
	helper, e := filepath.EvalSymlinks(streetSetpriv)
	dispatch := p(v.base, "dispatch")
	if ctx.Err() != nil || e != nil || !voiceTrustedELF(helper, true) || !voiceTrustedDir(v.base) ||
		!voiceTrustedELF(dispatch, true) || !voiceTrustedELF(p(v.base, "client.armhf"), true) || !voiceTrustedELF(p(v.base, "loopback.so"), false) {
		return "app-untrusted"
	}
	return runVoiceApp(voiceAppCommand(ctx, streetSetpriv, dispatch), pid)
}

type voiceAppOutput struct {
	buf      bytes.Buffer // Do not expose Buffer.ReadFrom; it would bypass Write's limit.
	overflow bool
}

func (b *voiceAppOutput) Write(p []byte) (int, error) {
	if len(p) > voiceAppOutputLimit-b.buf.Len() {
		b.overflow = true
		return 0, errors.New("voice-output-limit")
	}
	return b.buf.Write(p)
}

func runVoiceApp(cmd *exec.Cmd, pid int) string {
	// Keep stderr/stdin at /dev/null. Never expose the child's errors or raw JSON.
	out := new(voiceAppOutput)
	cmd.Stdout = out
	err := cmd.Run()
	if out.overflow {
		return "app-invalid"
	}
	if err != nil {
		return "app-unavailable"
	}
	return voiceAppVerdict(out.buf.Bytes(), pid)
}

func voiceAppVerdict(raw []byte, pid int) string {
	// Exact JSON keys and types, no ambiguity from encoding/json's case folding
	// or duplicate-key overwrites. Other fields (including any user content) are
	// ignored and never leave this bounded response buffer.
	d := json.NewDecoder(bytes.NewReader(raw))
	if tok, e := d.Token(); e != nil || tok != json.Delim('{') {
		return "app-invalid"
	}
	var gotPID int
	var agent, login bool
	seen := map[string]bool{}
	for d.More() {
		key, e := d.Token()
		if e != nil {
			return "app-invalid"
		}
		name, ok := key.(string)
		if !ok {
			return "app-invalid"
		}
		var value any
		switch name {
		case "pid":
			value = &gotPID
		case "agent_connected":
			value = &agent
		case "login_saved":
			value = &login
		default:
			value = new(json.RawMessage)
		}
		switch name {
		case "pid", "agent_connected", "login_saved":
			if seen[name] {
				return "app-invalid"
			}
			seen[name] = true
		}
		if d.Decode(value) != nil {
			return "app-invalid"
		}
	}
	if tok, e := d.Token(); e != nil || tok != json.Delim('}') {
		return "app-invalid"
	}
	if _, e := d.Token(); e != io.EOF {
		return "app-invalid"
	}
	if gotPID != pid || !agent || !login {
		return "app-not-ready"
	}
	return "ready"
}

func (s *service) voiceStatus() string {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	if s.voiceFixture != nil {
		return s.voiceFixture.check(ctx)
	}
	if os.Geteuid() != 0 {
		return "privilege"
	}
	v := voiceProbe{proc: s.proc, base: s.b, launcher: s.launcherPath, platform: s.mediaPath, agentExe: "/usr/bin/aplay"}
	v.app = v.query
	return v.check(ctx)
}
