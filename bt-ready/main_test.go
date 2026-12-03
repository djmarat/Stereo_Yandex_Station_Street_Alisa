package main

import (
	"os/exec"
	"testing"
	"time"
)

func TestConnectSignal(t *testing.T) {
	p := new(connectionParser)
	lines := []string{`signal time=1 sender=:1.4 -> destination=(null destination) serial=1 path=/fake; interface=org.freedesktop.DBus.Properties; member=PropertiesChanged`, `   string "org.bluez.Device1"`, `   array [`, `      dict entry(`, `         string "Connected"`, `         variant             boolean true`}
	n := 0
	for _, l := range lines {
		if p.line(l) {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("connection notifications=%d", n)
	}
}
func TestSignalIgnoresOtherProperties(t *testing.T) {
	for _, body := range [][]string{
		{`signal interface=org.freedesktop.DBus.Properties; member=PropertiesChanged`, ` string "org.bluez.Adapter1"`, ` string "Powered"`, ` variant boolean true`},
		{`signal interface=org.freedesktop.DBus.Properties; member=PropertiesChanged`, ` string "org.bluez.Device1"`, ` string "Connected"`, ` variant boolean false`},
		{`signal interface=org.freedesktop.DBus.Properties; member=PropertiesChanged`, ` string "org.bluez.Device1"`, ` string "ServicesResolved"`, ` variant boolean true`},
		{`method return`, ` string "org.bluez.Device1"`, ` string "Connected"`, ` variant boolean true`},
	} {
		p := new(connectionParser)
		for _, l := range body {
			if p.line(l) {
				t.Fatalf("false connection: %v", body)
			}
		}
	}
}
func TestStartBudgetAndManualStop(t *testing.T) {
	b := new(startBudget)
	now := time.Unix(1000, 0)
	for _, intent := range []string{"STOP", "DISABLED", "", "ENABLED\nSTOP"} {
		if b.take(intent, now) {
			t.Fatal("manual/invalid intent accepted")
		}
	}
	for i := 0; i < 3; i++ {
		if !b.take("ENABLED", now) {
			t.Fatal("allowed start rejected")
		}
	}
	if b.take("ENABLED", now.Add(time.Minute)) {
		t.Fatal("unbounded reconnect attempts")
	}
	if !b.take("ENABLED", now.Add(10*time.Minute)) {
		t.Fatal("rate window never expires")
	}
}

func TestParsePairStatusRejectsPartialOrAmbiguousResults(t *testing.T) {
	const valid = "role=right intent=ENABLED phase=renderer-linked stage=monitor watchdog=42 controller=43"
	if got, err := parsePairStatus(valid, nil); err != nil || !got.Active || got.Intent != "ENABLED" {
		t.Fatalf("status=%+v err=%v", got, err)
	}
	for _, bad := range []string{
		"intent=ENABLED phase=idle stage=none",
		"intent=ENABLED phase=idle stage=none watchdog=0 controller=x",
		"intent=ENABLED phase=idle stage=none watchdog=-1 controller=0",
		"intent=ENABLED phase=unknown stage=none watchdog=0 controller=0",
		valid + " intent=STOP",
		valid + " truncated",
	} {
		if _, err := parsePairStatus(bad, nil); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
	for _, tc := range []struct {
		code   string
		accept bool
	}{{"1", true}, {"2", false}, {"78", false}} {
		result := exec.Command("/bin/sh", "-c", "exit \"$1\"", "sh", tc.code).Run()
		if _, err := parsePairStatus(valid, result); (err == nil) != tc.accept {
			t.Fatalf("exit %s: %v", tc.code, err)
		}
	}
}
