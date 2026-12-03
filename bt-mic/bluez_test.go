package main

import (
	"testing"

	"github.com/godbus/dbus/v5"
)

func TestSnapshotRejectsUnknownRatherThanCountingZero(t *testing.T) {
	for _, c := range []struct {
		name    string
		adapter bool
		props   map[string]dbus.Variant
		want    int
	}{
		{"adapter-not-ready", false, nil, -1},
		{"adapter-ready-no-devices", true, nil, 0},
		{"source-connected", true, properties(true, []string{audioSource}), 1},
		{"source-disconnected", true, properties(false, []string{audioSource}), 0},
		{"not-a-source", true, properties(true, []string{"0000110b-0000-1000-8000-00805f9b34fb"}), 0},
		{"missing-uuids", true, map[string]dbus.Variant{"Connected": dbus.MakeVariant(true)}, -1},
		{"missing-connected", true, map[string]dbus.Variant{"UUIDs": dbus.MakeVariant([]string{audioSource})}, -1},
		{"invalid-connected", true, properties("true", []string{audioSource}), -1},
		{"invalid-uuids", true, properties(false, audioSource), -1},
		{"empty-uuids-connected", true, properties(true, []string{}), -1},
		{"empty-uuids-disconnected", true, properties(false, []string{}), 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := managedObjects{}
			if c.adapter {
				m["/org/bluez/hci0"] = map[string]map[string]dbus.Variant{"org.bluez.Adapter1": {}}
			}
			if c.props != nil {
				m["/org/bluez/hci0/dev_synthetic"] = map[string]map[string]dbus.Variant{"org.bluez.Device1": c.props}
			}
			if got := sourceCount(m); got != c.want {
				t.Fatalf("count=%d wanted %d", got, c.want)
			}
		})
	}
}

func properties(conn, uuids any) map[string]dbus.Variant {
	return map[string]dbus.Variant{"Connected": dbus.MakeVariant(conn), "UUIDs": dbus.MakeVariant(uuids)}
}
