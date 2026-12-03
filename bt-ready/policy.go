package main

import (
	"strings"
	"time"
)

// Consume only BlueZ Device1 Connected=true from an already sender-filtered
// dbus-monitor stream. Never store or log paths, addresses or device names.
type connectionParser struct{ signal, device, key bool }

func (p *connectionParser) line(s string) bool {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "signal ") || strings.HasPrefix(s, "method ") || strings.HasPrefix(s, "error ") {
		*p = connectionParser{signal: strings.HasPrefix(s, "signal ") && strings.Contains(s, "interface=org.freedesktop.DBus.Properties;") && strings.Contains(s, "member=PropertiesChanged")}
		return false
	}
	if !p.signal {
		return false
	}
	if strings.HasPrefix(s, "string ") {
		if !p.device {
			if s == `string "org.bluez.Device1"` {
				p.device = true
			} else {
				p.signal = false
			}
			return false
		}
		p.key = s == `string "Connected"`
		return false
	}
	if p.key && strings.HasPrefix(s, "variant") {
		p.key = false
		f := strings.Fields(s)
		return len(f) == 3 && f[0] == "variant" && f[1] == "boolean" && f[2] == "true"
	}
	return false
}

type startBudget struct{ times []time.Time }

func (b *startBudget) take(intent string, now time.Time) bool {
	if intent != "ENABLED" {
		return false
	}
	kept := b.times[:0]
	for _, t := range b.times {
		if now.Sub(t) < 10*time.Minute {
			kept = append(kept, t)
		}
	}
	b.times = kept
	if len(b.times) >= 3 {
		return false
	}
	b.times = append(b.times, now)
	return true
}
