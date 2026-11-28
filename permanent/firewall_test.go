package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// A deterministic xtables fixture. The production code still runs its real
// journal/install/verify/removal logic against successive -S snapshots.
func fakeFilter(t *testing.T, s *service) (*[]string, *[]string) {
	t.Helper()
	dir(t, p(s.proc, "net"))
	put(t, p(s.proc, "net/tcp"), "sl local_address rem_address st\n", 0600)
	rows := slices.Clone(stockFilter)
	var mutations []string
	s.filter = func(args ...string) (string, error) {
		if args[0] == "--version" {
			return "iptables v1.8.9 (legacy)", nil
		}
		if args[0] == "-S" {
			return strings.Join(rows, "\n"), nil
		}
		mutations = append(mutations, strings.Join(args, " "))
		switch args[0] {
		case "-N":
			rows = append(rows, "-N "+args[1])
			return "", nil
		case "-A":
			rows = append(rows, strings.Join(args, " "))
			return "", nil
		case "-I":
			rows = slices.Insert(rows, len(stockFilter)+1, "-A "+args[1]+" "+strings.Join(args[3:], " "))
			return "", nil
		case "-D", "-X":
			line := "-A " + strings.Join(args[1:], " ")
			if args[0] == "-X" {
				line = "-N " + args[1]
			}
			i := slices.Index(rows, line)
			if i < 0 {
				return "", fmt.Errorf("missing %s", line)
			}
			rows = slices.Delete(rows, i, i+1)
			return "", nil
		default:
			t.Fatalf("unrecognized or unsafe iptables mutation: %v", args)
		}
		return "", nil
	}
	return &rows, &mutations
}

func TestACLExactRulesAndConservativeCleanup(t *testing.T) {
	s := fixture(t)
	rows, mutations := fakeFilter(t, s)
	if s.verifyACL() == nil {
		t.Fatal("unarmed ACL accepted")
	}
	if e := s.installACL(); e != nil {
		t.Fatal(e)
	}
	chain, e := s.aclJournal()
	if e != nil {
		t.Fatal(e)
	}
	want := append(slices.Clone(stockFilter), "-N "+chain,
		"-A INPUT -d 192.0.2.51/32 -p tcp -m tcp --dport 17044 -j "+chain,
		"-A "+chain+" -s 192.0.2.51/32 -i lo -j ACCEPT",
		"-A "+chain+" -s 192.0.2.7/32 -i wlan0 -j ACCEPT",
		"-A "+chain+" -j DROP")
	if !slices.Equal(want, *rows) || len(*mutations) != 5 {
		t.Fatal(*rows, *mutations)
	}
	if e = s.verifyACL(); e != nil {
		t.Fatal(e)
	}
	foreign := "-A INPUT -p udp -j ACCEPT"
	*rows = slices.Insert(*rows, 4, foreign)
	if s.verifyACL() == nil {
		t.Fatal("accepted displaced INPUT jump")
	}
	if e = s.removeACL(); e != nil {
		t.Fatal(e)
	}
	if !slices.Equal(*rows, append(slices.Clone(stockFilter), foreign)) || exists(p(s.r, "acl")) {
		t.Fatal("changed foreign rule or retained recovered journal")
	}
}

func TestACLRefusesForeignAndTamperedOwnedChain(t *testing.T) {
	s := fixture(t)
	rows, mutations := fakeFilter(t, s)
	*rows = append(*rows, "-N STREET_STEREO_foreign")
	if e := s.installACL(); e == nil || len(*mutations) != 0 || exists(p(s.r, "acl")) {
		t.Fatal("touched foreign filter table")
	}
	*rows = slices.Clone(stockFilter)
	if e := s.installACL(); e != nil {
		t.Fatal(e)
	}
	chain, e := s.aclJournal()
	if e != nil {
		t.Fatal(e)
	}
	*rows = append(*rows, "-A FORWARD -j "+chain)
	if e = s.removeACL(); e == nil || len(*mutations) != 5 || !exists(p(s.r, "acl")) {
		t.Fatal("deleted rule despite foreign reference")
	}
}

func TestPartialInstallCleanupLeavesNoRules(t *testing.T) {
	s := fixture(t)
	rows, _ := fakeFilter(t, s)
	real := s.filter
	s.filter = func(args ...string) (string, error) {
		if args[0] == "-I" {
			return "", fmt.Errorf("injected fault")
		}
		return real(args...)
	}
	if e := s.installACL(); e == nil || !exists(p(s.r, "acl")) {
		t.Fatal("lost partial journal")
	}
	if e := s.removeACL(); e != nil {
		t.Fatal(e)
	}
	if !slices.Equal(*rows, stockFilter) || exists(p(s.r, "acl")) {
		t.Fatal("partial ACL not removed")
	}
}
