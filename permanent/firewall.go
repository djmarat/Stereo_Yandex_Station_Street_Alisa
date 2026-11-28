package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
)

const aclPrefix = "STREET_STEREO_"

var stockFilter = []string{"-P INPUT ACCEPT", "-P FORWARD ACCEPT", "-P OUTPUT ACCEPT"}

func liveFilter(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	if len(args) > 0 && args[0] != "--version" {
		args = append([]string{"-w", "2", "-t", "filter"}, args...)
	}
	b, e := withEnv(exec.CommandContext(ctx, "/usr/sbin/iptables", args...), nil).Output()
	if e != nil || len(b) > 64<<10 {
		return "", errors.New("iptables-command")
	}
	return strings.TrimSpace(string(b)), nil
}
func (s *service) filterRows() ([]string, error) {
	if s.filter == nil {
		return nil, errors.New("iptables-unavailable")
	}
	b, e := s.filter("-S")
	if e != nil {
		return nil, e
	}
	return strings.Split(strings.TrimSpace(b), "\n"), nil
}
func (s *service) preflightACL() error {
	if s.role != "old" {
		return nil
	}
	if s.filter == nil {
		return errors.New("iptables-unavailable")
	}
	v, e := s.filter("--version")
	if e != nil || v != "iptables v1.8.9 (legacy)" {
		return errors.New("iptables-version")
	}
	rows, e := s.filterRows()
	if e != nil || !slices.Equal(rows, stockFilter) {
		return errors.New("iptables-baseline")
	}
	if exists(p(s.r, "acl")) {
		return errors.New("acl-journal-exists")
	}
	if !s.noStreamListener() {
		return errors.New("stream-port-in-use-or-unverified")
	}
	return nil
}
func aclJump(chain string) []string {
	return []string{"-d", sourceIP + "/32", "-p", "tcp", "-m", "tcp", "--dport", fmt.Sprint(streamPort), "-j", chain}
}
func aclRules() [][]string {
	return [][]string{
		{"-s", sourceIP + "/32", "-i", "lo", "-j", "ACCEPT"},
		{"-s", rightIP + "/32", "-i", "wlan0", "-j", "ACCEPT"},
		{"-j", "DROP"},
	}
}
func aclRows(chain string) []string {
	rows := []string{"-N " + chain, "-A INPUT " + strings.Join(aclJump(chain), " ")}
	for _, r := range aclRules() {
		rows = append(rows, "-A "+chain+" "+strings.Join(r, " "))
	}
	return rows
}
func (s *service) aclJournal() (string, error) {
	fields := strings.Fields(text(p(s.r, "acl")))
	if len(fields) != 2 || fields[0] != s.boot || !strings.HasPrefix(fields[1], aclPrefix) {
		return "", errors.New("acl-journal")
	}
	token := strings.TrimPrefix(fields[1], aclPrefix)
	if len(token) != 12 || strings.ContainsFunc(token, func(r rune) bool { return !strings.ContainsRune("0123456789abcdef", r) }) {
		return "", errors.New("acl-journal-chain")
	}
	return fields[1], nil
}
func (s *service) firewall(args ...string) error { _, e := s.filter(args...); return e }
func (s *service) installACL() error {
	if e := s.preflightACL(); e != nil {
		return e
	}
	// Unique name makes a journal created just before -N distinguishable from
	// pre-existing rules; baseline above rejects even an empty foreign chain.
	token, e := nonce()
	if e != nil {
		return e
	}
	chain := aclPrefix + sum([]byte(token))[:12]
	if e = atomic(p(s.r, "acl"), []byte(s.boot+" "+chain+"\n"), false); e != nil {
		return e
	}
	if e = s.firewall("-N", chain); e != nil {
		return e
	}
	for _, r := range aclRules() {
		if e = s.firewall(append([]string{"-A", chain}, r...)...); e != nil {
			return e
		}
	}
	if e = s.firewall(append([]string{"-I", "INPUT", "1"}, aclJump(chain)...)...); e != nil {
		return e
	}
	return s.verifyACL()
}
func (s *service) verifyACL() error {
	chain, e := s.aclJournal()
	if e != nil || s.role != "old" {
		return errors.New("acl-journal")
	}
	rows, e := s.filterRows()
	if e != nil || !slices.Equal(rows, append(slices.Clone(stockFilter), aclRows(chain)...)) {
		return errors.New("acl-health")
	}
	return nil
}

// Ownership requires the exact journaled name and only records that this
// controller could have installed. Readback also detects foreign references.
func aclInventory(rows []string, chain string) (owned, other []string, e error) {
	for _, line := range rows {
		if !slices.Contains(strings.Fields(line), chain) {
			other = append(other, line)
			continue
		}
		if !slices.Contains(aclRows(chain), line) || slices.Contains(owned, line) {
			return nil, nil, errors.New("acl-foreign-record")
		}
		owned = append(owned, line)
	}
	return owned, other, nil
}
func (s *service) removeACL() error {
	journal := p(s.r, "acl")
	if !exists(journal) {
		return nil
	}
	chain, e := s.aclJournal()
	if e != nil || s.role != "old" {
		return errors.New("acl-journal")
	}
	rows, e := s.filterRows()
	if e != nil {
		return e
	}
	owned, other, e := aclInventory(rows, chain)
	if e != nil {
		return e
	}
	if len(owned) > 0 {
		if !s.noStreamListener() {
			return errors.New("stream-listener-not-cleared")
		}
		expected := aclRows(chain)
		if !slices.Contains(owned, expected[0]) {
			return errors.New("acl-chain-unverified")
		}
		// Delete the precise jump and precise rules; never flush any chain.
		if slices.Contains(owned, expected[1]) {
			if e = s.firewall(append([]string{"-D", "INPUT"}, aclJump(chain)...)...); e != nil {
				return e
			}
		}
		for i, r := range aclRules() {
			if slices.Contains(owned, expected[i+2]) {
				if e = s.firewall(append([]string{"-D", chain}, r...)...); e != nil {
					return e
				}
			}
		}
		if e = s.firewall("-X", chain); e != nil {
			return e
		}
	}
	rows, e = s.filterRows()
	if e != nil {
		return e
	}
	if !slices.Equal(other, rows) {
		return errors.New("acl-cleanup-readback")
	}
	return os.Remove(journal)
}

// Independent readback catches a listener outside the registered process group.
func (s *service) noStreamListener() bool {
	b, e := read(p(s.proc, "net/tcp"), 256<<10)
	if e != nil {
		return false
	}
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) >= 10 && f[3] == "0A" && (f[1] == endpoint(sourceIP) || f[1] == endpoint("0.0.0.0")) {
			return false
		}
	}
	return true
}
