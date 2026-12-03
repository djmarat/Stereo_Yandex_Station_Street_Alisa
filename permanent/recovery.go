package main

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type procGroup struct {
	id                     ident
	parent, group, session int
	dead                   bool
}

// Read the raw identity of zombies too: an unreaped leader still pins its PID.
func (s *service) groupInfo(pid int) (procGroup, error) {
	b, e := read(p(s.proc, strconv.Itoa(pid), "stat"), 8192)
	if e != nil {
		return procGroup{}, e
	}
	i := strings.LastIndexByte(string(b), ')')
	if i < 0 {
		return procGroup{}, errors.New("invalid-proc-stat")
	}
	f := strings.Fields(string(b[i+1:]))
	if len(f) < 20 {
		return procGroup{}, errors.New("invalid-proc-stat")
	}
	pp, a := strconv.Atoi(f[1])
	pg, c := strconv.Atoi(f[2])
	sid, d := strconv.Atoi(f[3])
	tick, g := strconv.ParseUint(f[19], 10, 64)
	if a != nil || c != nil || d != nil || g != nil {
		return procGroup{}, errors.New("invalid-proc-stat")
	}
	return procGroup{ident{s.boot, pid, tick}, pp, pg, sid, f[0] == "Z" || f[0] == "X" || f[0] == "x"}, nil
}
func removeID(s *service, name string) error {
	e := os.Remove(p(s.r, name+".id"))
	if os.IsNotExist(e) {
		return nil
	}
	return e
}
func (s *service) startRescue() error {
	me := s.pid(os.Getpid())
	g, e := s.groupInfo(me.PID)
	if e != nil || g.group != me.PID || g.session != me.PID {
		return errors.New("watchdog-session")
	}
	if e = s.saveID("watchdog", me); e != nil {
		return e
	}
	c := withEnv(exec.Command(p(s.d, "stereoctl"), "_rescue"), nil)
	if e = c.Start(); e != nil {
		return e
	}
	id := s.pid(c.Process.Pid)
	go func() { _ = c.Wait() }()
	return until(4*time.Second, 50*time.Millisecond, func() (bool, error) {
		if !s.alive(id) {
			return false, errors.New("rescue-died")
		}
		return s.loadID("rescue") == id && s.validExe(id, p(s.d, "stereoctl")), nil
	})
}
func (s *service) rescue() error {
	guard := s.loadID("watchdog")
	exe := p(s.d, "stereoctl")
	me := s.pid(os.Getpid())
	info, e := s.groupInfo(me.PID)
	if e != nil || guard.PID != os.Getppid() || info.session != guard.PID || info.group != guard.PID || !s.validExe(guard, exe) {
		return errors.New("rescue-parent")
	}
	if e = s.saveID("rescue", me); e != nil {
		return e
	}
	for s.alive(guard) && s.loadID("watchdog") == guard {
		time.Sleep(500 * time.Millisecond)
	}
	// The normal path clears watchdog.id only after verified cleanup. Expect
	// the old identity again under the lease to avoid touching a new attempt.
	if s.loadID("watchdog") != guard {
		return nil
	}
	return s.watchFor(true, guard)
}

func (s *service) groupPending(leader, guard ident) (bool, error) {
	var pending, anchored bool
	ctl := p(s.d, "stereoctl")
	if g, e := s.groupInfo(leader.PID); e == nil && g.id == leader {
		if g.group != leader.PID || g.session != guard.PID || (!g.dead && !s.validExe(leader, ctl)) {
			return false, errors.New("controller-group-identity")
		}
		anchored = true
	} else if e != nil && !os.IsNotExist(e) {
		return false, e
	}
	for i, item := range []struct {
		id   ident
		path string
	}{
		{guard, ctl}, {s.loadID("rescue"), ctl}, {s.loadID("server"), p(s.d, "snapserver")},
		{s.loadID("bridge"), p(s.d, "pcm-bridge")}, {s.loadID("client"), p(s.d, "snapclient")},
	} {
		if item.id.PID <= 1 {
			continue
		}
		if i >= 2 {
			g, e := s.groupInfo(item.id.PID)
			if e != nil && !os.IsNotExist(e) {
				return false, e
			}
			if e == nil && !g.dead {
				inGroup := g.session == guard.PID && g.group == leader.PID
				if g.id == item.id {
					if !inGroup {
						return false, errors.New("worker-escaped-group")
					}
					// During startup these two exact executables legitimately exec in
					// place. An arbitrary executable at the same PID is not an anchor
					// or a safe target for a controller group signal.
					if !s.validExe(item.id, item.path) &&
						!(i == 2 && s.validExe(item.id, ctl)) &&
						!(i == 4 && s.validExe(item.id, p(s.d, "run-client"))) {
						if gone, ge := s.processGone(item.id); ge != nil || !gone {
							return false, errors.New("worker-executable-identity")
						}
					}
				} else if inGroup {
					return false, errors.New("worker-pid-reused")
				}
			}
		}
		if !s.validExe(item.id, item.path) {
			continue
		}
		g, e := s.groupInfo(item.id.PID)
		if e == nil && g.id == item.id && g.session == guard.PID && (g.group == guard.PID || g.group == leader.PID) {
			anchored = true
		}
	}
	entries, e := os.ReadDir(s.proc)
	if e != nil {
		return false, e
	}
	for _, de := range entries {
		pid, e := strconv.Atoi(de.Name())
		if e != nil || !de.IsDir() || pid <= 1 {
			continue
		}
		g, e := s.groupInfo(pid)
		if os.IsNotExist(e) {
			continue
		}
		if e != nil {
			return false, e
		}
		if g.group != leader.PID || g.dead {
			continue
		}
		if g.session != guard.PID {
			continue
		} // Possibly a recycled PGID; not ours.
		if pid == leader.PID && g.id != leader {
			return false, errors.New("controller-pid-reused")
		}
		pending = true
	}
	if pending && !anchored {
		return false, errors.New("unverified-orphan-group")
	}
	return pending, nil
}
func (s *service) stopOwnedGroup() error {
	if !exists(p(s.r, "controller.id")) {
		if s.hasTxn() || exists(p(s.r, "acl")) || s.owns(s.stage) || s.owns(s.tee) {
			return errors.New("missing-controller-identity")
		}
		return nil
	}
	leader, guard := s.loadID("controller"), s.loadID("watchdog")
	if leader.PID <= 1 || leader.Tick == 0 || leader.Boot != s.boot || guard.PID <= 1 || guard.Tick == 0 || guard.Boot != s.boot || guard.PID == leader.PID {
		return errors.New("unverified-orphan-identity")
	}
	for _, step := range []struct {
		sig  syscall.Signal
		wait time.Duration
	}{{syscall.SIGTERM, 2 * time.Second}, {syscall.SIGKILL, 5 * time.Second}} {
		pending, e := s.groupPending(leader, guard)
		if e != nil {
			return e
		}
		if !pending {
			return nil
		}
		if s.signalGroup == nil {
			return errors.New("group-signal-unavailable")
		}
		if e = s.signalGroup(-leader.PID, step.sig); e != nil && e != syscall.ESRCH {
			return e
		}
		e = until(step.wait, 100*time.Millisecond, func() (bool, error) { live, e := s.groupPending(leader, guard); return !live, e })
		if e == nil {
			return nil
		}
	}
	return errors.New("owned-process-group-remains")
}
