package main

import (
	"net/netip"
	"regexp"
	"runtime"
	"strings"
)

// TEST-NET-1 and synthetic locally administered fixture MACs, never live defaults.
var (
	sourceIP      = "192.0.2.51"
	rightIP       = "192.0.2.7"
	sourceMAC     = "02:00:00:00:00:10"
	rightMAC      = "02:00:00:00:00:20"
	peerMAC       = "02:00:00:00:00:30"
	teeSHA        string
	bridgeSHA     string
	routeCheckSHA string
)

var (
	macPattern      = regexp.MustCompile(`^([0-9a-f]{2}:){5}[0-9a-f]{2}$`)
	digestPattern   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	exampleNetworks = []netip.Prefix{
		netip.MustParsePrefix("192.0.2.0/24"),
		netip.MustParsePrefix("198.51.100.0/24"),
		netip.MustParsePrefix("203.0.113.0/24"),
	}
)

func stationIPv4(value string) bool {
	a, err := netip.ParseAddr(value)
	if err != nil || !a.Is4() || !a.IsGlobalUnicast() {
		return false
	}
	for _, n := range exampleNetworks {
		if n.Contains(a) {
			return false
		}
	}
	return true
}

func liveConfigured() bool {
	return runtime.GOOS == "linux" && runtime.GOARCH == "arm" && validConfig()
}

func validConfig() bool {
	if sourceIP == rightIP || !stationIPv4(sourceIP) || !stationIPv4(rightIP) {
		return false
	}
	if sourceMAC == rightMAC || sourceMAC != strings.ToLower(sourceMAC) || rightMAC != strings.ToLower(rightMAC) || peerMAC != strings.ToUpper(peerMAC) {
		return false
	}
	for _, value := range []string{sourceMAC, rightMAC, strings.ToLower(peerMAC)} {
		if !macPattern.MatchString(value) || strings.HasPrefix(value, "02:00:00:00:00:") || value == "00:00:00:00:00:00" || !strings.ContainsRune("02468ace", rune(value[1])) {
			return false
		}
	}
	if strings.EqualFold(sourceMAC, peerMAC) || strings.EqualFold(rightMAC, peerMAC) {
		return false
	}
	for _, value := range []string{teeSHA, bridgeSHA, routeCheckSHA} {
		if !digestPattern.MatchString(value) || value == strings.Repeat("0", 64) {
			return false
		}
	}
	return true
}
