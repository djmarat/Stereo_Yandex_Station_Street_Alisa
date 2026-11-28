package main

import "testing"

func TestPublicDefaultsCannotArmController(t *testing.T) {
	if validConfig() || liveConfigured() {
		t.Fatal("public fixtures must not arm controller")
	}
	for _, address := range []string{"192.0.2.51", "198.51.100.51", "203.0.113.51", "127.0.0.1", "0.0.0.0", "::1", "bad"} {
		if stationIPv4(address) {
			t.Fatalf("unsafe live address: %s", address)
		}
	}
}
