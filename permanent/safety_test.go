package main

import (
	"errors"
	"testing"
)

func TestShutdownKeepsEnabledForNextBoot(t *testing.T) {
	s := fixture(t)
	if e := s.setIntent("ENABLED"); e != nil {
		t.Fatal(e)
	}
	if e := s.shutdown(); e != nil {
		t.Fatal(e)
	}
	if e := s.intentFault(); e != nil {
		t.Fatal(e)
	}
	if !s.shuttingDown() || s.intent() != "ENABLED" {
		t.Fatal("shutdown latched the durable intent")
	}
	s.boot = bootB
	if s.shuttingDown() || s.intent() != "ENABLED" {
		t.Fatal("old shutdown marker inhibited next boot")
	}
}

func TestGenerationSessionAndContinuityFaultsAreTerminal(t *testing.T) {
	var a, b stats
	b[4], b[50] = 2, 1
	a[34] = 2
	b[8] = 1
	if err := generation(a, b); err == nil || err.Error() != "generation-or-session" || errors.Is(err, errRetry) {
		t.Fatalf("wrong session not terminal: %v", err)
	}
	b[8], a[36] = 0, 1
	if err := generation(a, b); err == nil || err.Error() != "capture-disabled" || errors.Is(err, errRetry) {
		t.Fatalf("continuity loss not terminal: %v", err)
	}
}

func TestACLIsRetainedWhileListenerRemains(t *testing.T) {
	s := fixture(t)
	_, mutations := fakeFilter(t, s)
	if e := s.installACL(); e != nil {
		t.Fatal(e)
	}
	put(t, p(s.proc, "net/tcp"), "0: 330200C0:4294 00000000:0000 0A 0:0 00:0 0 0 0 291\n", 0600)
	if s.removeACL() == nil || len(*mutations) != 5 || !exists(p(s.r, "acl")) {
		t.Fatal("removed ACL before listener shutdown")
	}
}
