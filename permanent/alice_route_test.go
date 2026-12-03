package main

import (
	"encoding/binary"
	"os"
	"strings"
	"testing"
)

func TestNativeRouteRequiresSuppressionReady(t *testing.T) {
	s := fixture(t)
	if err := os.MkdirAll(s.tee, 0700); err != nil {
		t.Fatal(err)
	}
	var a, b stats
	a[0], a[2], a[54] = 0x31544554, 6, 7
	b[0], b[2], b[3], b[4], b[50] = 0x31475242, 5, 48000, 1, 1
	save := func(name string, v stats) {
		buf := make([]byte, 256)
		for i, n := range v {
			binary.LittleEndian.PutUint32(buf[i*4:], n)
		}
		if err := os.WriteFile(p(s.tee, name), buf, 0600); err != nil {
			t.Fatal(err)
		}
	}
	save("bridge.stats", b)
	save("tee.stats", a)
	if s.teeHealth() == nil {
		t.Fatal("accepted normal outputs without capture suppression")
	}
	a[58] = 1
	save("tee.stats", a)
	if err := s.teeHealth(); err != nil {
		t.Fatal(err)
	}
	a[2] = 5
	save("tee.stats", a)
	if s.teeHealth() == nil {
		t.Fatal("accepted unsuccessful tee init")
	}
}

func TestGeneratedLaunchSuppressesOnlyCapturedBluetooth(t *testing.T) {
	s := fixture(t)
	original := `{"nodes":[{"tasks":[{"name":"mediad","arg":["--mediad"]}]}]}`
	put(t, p(s.b, "launch.json"), original, 0600)
	put(t, p(s.b, "MANIFEST"), sum([]byte(original))+"  launch.json\n", 0600)
	put(t, p(s.d, "check-alsa-silent"), "#!/bin/sh\nexit 0\n", 0700)
	if err := s.generate("12345", map[string]string{"launch.json": sum([]byte(original))}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(p(s.r, "launch.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"BT_PCM_TEE_SUPPRESS_LOCAL=1"`) {
		t.Fatal("normal output enabled without A2DP-only local suppression")
	}
}
