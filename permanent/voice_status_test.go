package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const fixtureBoot = "cccccccc-1111-2222-3333-444444444444"
const fixtureIdentity = "Uid:\t48261 48261 48261 48261\nGid:\t29 29 29 29\nGroups:\t29 104 \nCapEff:\t0000000000000000\nNoNewPrivs:\t1\n"
const fixtureTCP = "  sl  local_address rem_address st tx_queue rx_queue tr tm->when retrnsmt uid timeout inode\n   0: 0100007F:2693 00000000:0000 0A 00000000:00000000 00:00000000 00000000 0 0 444\n   1: 0100007F:46A0 00000000:0000 0A 00000000:00000000 00:00000000 00000000 48261 0 555\n"
const fixtureUnix = "Num RefCount Protocol Flags Type St Inode Path\n"

func voiceWrite(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}
func voiceLink(t *testing.T, path, target string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}
func voiceStat(pid int, name string, tick int) string {
	return fmt.Sprintf("%d (%s) S %s%d 0\n", pid, name, strings.Repeat("1 ", 18), tick)
}
func voiceFixture(t *testing.T) (voiceProbe, *int) {
	t.Helper()
	// Keep the UNIX socket pathname under sockaddr_un's platform limit.
	dir, e := os.MkdirTemp(os.Getenv("TMPDIR"), "v-")
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	dir, e = filepath.EvalSymlinks(dir)
	if e != nil {
		t.Fatal(e)
	}
	q := p(dir, "q")
	v := voiceProbe{proc: p(dir, "p"), base: p(dir, "b"), launcher: p(q, "quasar_launcher2"), platform: p(q, "maind"), agentExe: p(q, "aplay")}
	calls := 0
	v.app = func(_ context.Context, pid int) string {
		calls++
		if pid != 40 {
			t.Errorf("app pid %d", pid)
		}
		return "ready"
	}
	r := p(v.base, "run")
	voiceWrite(t, p(v.proc, "sys/kernel/random/boot_id"), fixtureBoot+"\n")
	voiceWrite(t, p(r, "READY"), "")
	voiceWrite(t, p(r, "TAKEOVER"), fixtureBoot+" 10 1010\n")
	for name, pid := range map[string]int{"supervisor": 10, "holder": 30, "client": 40, "relay": 50} {
		voiceWrite(t, p(r, name+".pid"), fmt.Sprintln(pid))
	}
	voiceWrite(t, p(r, "holder.state"), "rc=+0000000000 opens=0000000001 losses=0000000000\n")
	voiceWrite(t, p(v.proc, "sysvipc/sem"), "key semid perms nsems uid gid cuid cgid otime ctime\n 1028 0 600 1 48261 29 48261 29 0 0\n")
	voiceWrite(t, p(v.proc, "net/tcp"), fixtureTCP)
	voiceWrite(t, p(v.proc, "net/tcp6"), "sl local_address remote_address st tx_queue rx_queue tr tm->when retrnsmt uid timeout inode\n")
	sock := p(r, "relay.sock")
	// The proc fixture names the same real socket node checked by Lstat.
	bindPath := sock
	if len(bindPath) >= 100 {
		cwd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		bindPath, err = filepath.Rel(cwd, sock)
		if err != nil || len(bindPath) >= 100 {
			t.Fatalf("fixture socket path too long: %d", len(bindPath))
		}
	}
	l, e := net.Listen("unix", bindPath)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = l.Close() })
	voiceWrite(t, p(v.proc, "net/unix"), fixtureUnix+"0: 00000002 00000000 00010000 0001 01 666 "+sock+"\n0: 00000003 00000000 00000000 0001 03 667 "+sock+"\n")
	for _, process := range []struct {
		pid, parent int
		exe, args   string
	}{
		{10, 1, p(q, "sh"), "/bin/sh\x00" + p(v.base, "stack.sh") + "\x00supervise\x00"},
		{20, 10, v.launcher, v.launcher + "\x00" + p(v.base, "launch.json") + "\x00"},
		{21, 20, v.platform, v.platform + "\x00--platformd\x00"},
		{30, 10, p(v.base, "holder"), p(v.base, "holder") + "\x00"},
		{40, 10, p(v.base, "client.armhf"), p(v.base, "client.armhf") + "\x00serve\x00" + p(v.base, "state") + "\x00"},
		{50, 10, p(v.base, "relay"), p(v.base, "relay") + "\x00serve\x00"},
		{60, 40, p(q, "aplay"), "aplay\x00--version\x00--alice-native-agent\x00" + p(v.base, "native_agent.so") + "\x00"},
	} {
		a := p(v.proc, fmt.Sprint(process.pid))
		n := filepath.Base(process.exe)
		if len(n) > 15 {
			n = n[:15]
		}
		voiceWrite(t, process.exe, "")
		voiceLink(t, p(a, "exe"), process.exe)
		voiceWrite(t, p(a, "stat"), voiceStat(process.pid, n, 1000+process.pid))
		voiceWrite(t, p(a, "cmdline"), process.args)
		voiceWrite(t, p(a, "status"), fmt.Sprintf("Name:\t%s\nPPid:\t%d\n", n, process.parent)+fixtureIdentity)
	}
	voiceLink(t, p(v.proc, "40/fd/3"), "socket:[555]")
	voiceLink(t, p(v.proc, "50/fd/3"), "socket:[666]")
	voiceWrite(t, p(v.proc, "21/maps"), "1000-2000 r-xp 00000000 00:01 1 /quasar/libyandex_evil.so\n2000-3000 r-xp 00000000 00:01 2 "+p(v.base, "vqe_tap_mango_dsp.so")+"\n")
	voiceWrite(t, p(v.proc, "60/maps"), "2000-3000 r-xp 00000000 00:01 2 "+p(v.base, "native_agent.so")+"\n")
	return v, &calls
}

func TestNativeVoiceReadyVerifiesLiveTopologyAndApp(t *testing.T) {
	v, calls := voiceFixture(t)
	if got := v.check(context.Background()); got != "ready" || *calls != 1 {
		t.Fatalf("verdict=%s status calls=%d", got, *calls)
	}
}

func TestNativeVoiceRejectsUnsafeOrUnknownEvidenceBeforeStatus(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		change     func(*testing.T, voiceProbe)
	}{
		{"disabled", "disabled", func(t *testing.T, v voiceProbe) { voiceWrite(t, p(v.base, "DISABLED"), "") }},
		{"stop", "disabled", func(t *testing.T, v voiceProbe) { voiceWrite(t, p(v.base, "run/STOP"), "") }},
		{"missing-ready", "marker", func(t *testing.T, v voiceProbe) {
			if e := os.Remove(p(v.base, "run/READY")); e != nil {
				t.Fatal(e)
			}
		}},
		{"stale-takeover", "supervisor", func(t *testing.T, v voiceProbe) { voiceWrite(t, p(v.base, "run/TAKEOVER"), fixtureBoot+" 10 1011\n") }},
		{"bad-pid", "holder", func(t *testing.T, v voiceProbe) { voiceWrite(t, p(v.base, "run/holder.pid"), "30 40\n") }},
		{"bad-launcher-argv", "pair", func(t *testing.T, v voiceProbe) {
			voiceWrite(t, p(v.proc, "20/cmdline"), v.launcher+"\x00"+p(v.base, "launch.json")+" \x00")
		}},
		{"deleted-tap-map", "pair", func(t *testing.T, v voiceProbe) {
			voiceWrite(t, p(v.proc, "21/maps"), "1000-2000 r-xp 0 00:01 1 /lib/libyandex_evil.so\n2000-3000 r-xp 0 00:01 2 "+p(v.base, "vqe_tap_mango_dsp.so")+" (deleted)\n")
		}},
		{"no-platform-listener", "pair", func(t *testing.T, v voiceProbe) {
			voiceWrite(t, p(v.proc, "net/tcp"), strings.ReplaceAll(fixtureTCP, "2693", "2694"))
		}},
		{"no-new-privs-unknown", "client", func(t *testing.T, v voiceProbe) {
			voiceWrite(t, p(v.proc, "40/status"), "PPid:\t10\n"+strings.ReplaceAll(fixtureIdentity, "NoNewPrivs:\t1\n", ""))
		}},
		{"extra-group", "holder", func(t *testing.T, v voiceProbe) {
			voiceWrite(t, p(v.proc, "30/status"), "PPid:\t10\n"+strings.ReplaceAll(fixtureIdentity, "29 104 ", "29 104 105"))
		}},
		{"foreign-key", "holder", func(t *testing.T, v voiceProbe) {
			voiceWrite(t, p(v.proc, "sysvipc/sem"), "key semid perms nsems uid gid\n1028 0 600 1 48261 29\n1028 1 600 1 0 0\n")
		}},
		{"ipv6-control-listener", "control", func(t *testing.T, v voiceProbe) {
			voiceWrite(t, p(v.proc, "net/tcp6"), "sl local_address remote_address st\n0: 00000000000000000000000000000000:46A0 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000 0 0 999\n")
		}},
		{"wrong-control-fd", "control", func(t *testing.T, v voiceProbe) {
			if e := os.Remove(p(v.proc, "40/fd/3")); e != nil {
				t.Fatal(e)
			}
			voiceLink(t, p(v.proc, "40/fd/3"), "socket:[5550]")
		}},
		{"wrong-child", "agent", func(t *testing.T, v voiceProbe) { voiceWrite(t, p(v.proc, "60/status"), "PPid:\t4\n"+fixtureIdentity) }},
		{"wrong-agent-map", "agent", func(t *testing.T, v voiceProbe) {
			voiceWrite(t, p(v.proc, "60/maps"), "2000-3000 r-xp 0 00:01 2 "+p(v.base, "native_agent.so.backup")+"\n")
		}},
		{"wrong-relay-fd", "relay", func(t *testing.T, v voiceProbe) {
			if e := os.Remove(p(v.proc, "50/fd/3")); e != nil {
				t.Fatal(e)
			}
			voiceLink(t, p(v.proc, "50/fd/3"), "socket:[667]")
		}},
		{"duplicate-relay-listener", "relay", func(t *testing.T, v voiceProbe) {
			sock := p(v.base, "run/relay.sock")
			voiceWrite(t, p(v.proc, "net/unix"), fixtureUnix+"0: 00000002 00000000 00010000 0001 01 666 "+sock+"\n0: 00000002 00000000 00010000 0001 01 777 "+sock+"\n")
		}},
		{"symlink-relay", "relay", func(t *testing.T, v voiceProbe) {
			sock := p(v.base, "run/relay.sock")
			if e := os.Rename(sock, sock+"2"); e != nil {
				t.Fatal(e)
			}
			voiceLink(t, sock, sock+"2")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, calls := voiceFixture(t)
			tc.change(t, v)
			if got := v.check(context.Background()); got != tc.want || *calls != 0 {
				t.Fatalf("verdict=%s want=%s calls=%d", got, tc.want, *calls)
			}
		})
	}
}

func TestNativeVoiceRejectsChangesAcrossAppQuery(t *testing.T) {
	for _, tc := range []struct {
		name   string
		update func(*testing.T, voiceProbe)
	}{
		{"pid-reuse", func(t *testing.T, v voiceProbe) {
			voiceWrite(t, p(v.proc, "40/stat"), voiceStat(40, "client.armhf", 9999))
		}},
		{"same-PID-exec", func(t *testing.T, v voiceProbe) {
			path := p(v.proc, "50/exe")
			if e := os.Remove(path); e != nil {
				t.Fatal(e)
			}
			voiceLink(t, path, p(v.base, "holder"))
		}},
		{"same-path-exec", func(t *testing.T, v voiceProbe) {
			path := p(v.base, "client.armhf")
			if e := os.Rename(path, path+".previous"); e != nil {
				t.Fatal(e)
			}
			voiceWrite(t, path, "replacement")
		}},
		{"pid-file-change", func(t *testing.T, v voiceProbe) { voiceWrite(t, p(v.base, "run/client.pid"), "41\n") }},
		{"stop-during-query", func(t *testing.T, v voiceProbe) { voiceWrite(t, p(v.base, "run/STOP"), "") }},
		{"socket-change", func(t *testing.T, v voiceProbe) {
			voiceWrite(t, p(v.proc, "net/tcp"), strings.ReplaceAll(fixtureTCP, "555", "556"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, _ := voiceFixture(t)
			v.app = func(context.Context, int) string { tc.update(t, v); return "ready" }
			if got := v.check(context.Background()); got != "changed" {
				t.Fatalf("verdict=%s", got)
			}
		})
	}
}

func TestNativeVoiceHonorsExpiredObservation(t *testing.T) {
	v, calls := voiceFixture(t)
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if got := v.check(ctx); got != "timeout" || *calls != 0 {
		t.Fatalf("verdict=%s calls=%d", got, *calls)
	}
}

func TestNativeVoiceRejectsUnknownProcessState(t *testing.T) {
	v, calls := voiceFixture(t)
	voiceWrite(t, p(v.proc, "40/stat"), strings.Replace(voiceStat(40, "client.armhf", 1040), ") S ", ") ? ", 1))
	if got := v.check(context.Background()); got != "client" || *calls != 0 {
		t.Fatalf("verdict=%s calls=%d", got, *calls)
	}
}

func TestNativeVoiceRejectsSpoofedAplayExecutable(t *testing.T) {
	v, calls := voiceFixture(t)
	spoof := p(v.base, "aplay")
	voiceWrite(t, spoof, "not the vendor aplay")
	if e := os.Remove(p(v.proc, "60/exe")); e != nil {
		t.Fatal(e)
	}
	voiceLink(t, p(v.proc, "60/exe"), spoof)
	if got := v.check(context.Background()); got != "agent" || *calls != 0 {
		t.Fatalf("verdict=%s calls=%d", got, *calls)
	}
}

func TestNativeVoiceRejectsOverflowingRelayInode(t *testing.T) {
	v, calls := voiceFixture(t)
	sock := p(v.base, "run/relay.sock")
	const inode = "18446744073709551616"
	voiceWrite(t, p(v.proc, "net/unix"), fixtureUnix+"0: 00000002 00000000 00010000 0001 01 "+inode+" "+sock+"\n")
	if e := os.Remove(p(v.proc, "50/fd/3")); e != nil {
		t.Fatal(e)
	}
	voiceLink(t, p(v.proc, "50/fd/3"), "socket:["+inode+"]")
	if got := v.check(context.Background()); got != "relay" || *calls != 0 {
		t.Fatalf("verdict=%s calls=%d", got, *calls)
	}
}

func TestNativeVoiceDiscoveryToleratesOnlyVanishedUnrelatedPID(t *testing.T) {
	for _, tc := range []struct {
		name, pid, want string
		err             error
		calls           int
	}{
		{"unrelated-ESRCH", "99", "ready", syscall.ESRCH, 1},
		{"unrelated-ENOENT", "99", "ready", syscall.ENOENT, 1},
		{"unrelated-EACCES", "99", "pair", syscall.EACCES, 0},
		{"unrelated-EIO", "99", "pair", syscall.EIO, 0},
		{"unrelated-deadline", "99", "pair", context.DeadlineExceeded, 0},
		{"missing-client-ESRCH", "40", "client", syscall.ESRCH, 0},
		{"missing-launcher-ESRCH", "20", "pair", syscall.ESRCH, 0},
		{"missing-launcher-ENOENT", "20", "pair", syscall.ENOENT, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, calls := voiceFixture(t)
			voiceWrite(t, p(v.proc, "99/stat"), voiceStat(99, "unrelated", 1099))
			target := p(v.proc, tc.pid, "stat")
			hits := 0
			v.readStat = func(ctx context.Context, path string, limit int64) ([]byte, error) {
				if path == target {
					hits++
					return nil, &os.PathError{Op: "read", Path: path, Err: tc.err}
				}
				return voiceRead(ctx, path, limit)
			}
			if got := v.check(context.Background()); got != tc.want || *calls != tc.calls || hits == 0 {
				t.Fatalf("verdict=%s want=%s calls=%d want=%d injection hits=%d", got, tc.want, *calls, tc.calls, hits)
			}
		})
	}
}
