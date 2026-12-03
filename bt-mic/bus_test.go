package main

import (
	"context"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

func TestBlueZBusSignalsAndLoss(t *testing.T) {
	exe, err := exec.LookPath("dbus-daemon")
	if err != nil {
		t.Skip("dbus-daemon unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	dir, err := os.MkdirTemp(".", ".bus-") // AF_UNIX has a short pathname limit.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	cmd := exec.CommandContext(ctx, exe, "--session", "--nofork", "--address=unix:path="+dir+"/bus", "--print-address=1")
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	var b [1]byte
	if _, err := io.ReadFull(output, b[:]); err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	provider, err := dbus.Connect("unix:path=" + dir + "/bus")
	if err != nil {
		t.Fatal(err)
	}
	defer provider.Close()
	if _, err := provider.RequestName("org.bluez", dbus.NameFlagDoNotQueue); err != nil {
		t.Fatal(err)
	}
	if err := provider.Export(testObjectManager{}, "/", "org.freedesktop.DBus.ObjectManager"); err != nil {
		t.Fatal(err)
	}
	watcher, err := openBlueZ(ctx, dir+"/bus")
	if err != nil {
		t.Fatal(err)
	}
	defer watcher.close()
	if n := watcher.snapshot(ctx); n != 1 {
		t.Fatalf("initial count=%d", n)
	}
	if err := provider.Emit("/org/bluez/hci0/dev_synthetic", "org.freedesktop.DBus.Properties.PropertiesChanged", "org.bluez.Device1", map[string]dbus.Variant{"Connected": dbus.MakeVariant(false)}, []string{}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-watcher.events:
	case <-ctx.Done():
		t.Fatal("missed connection event")
	}
	if _, err := provider.ReleaseName("org.bluez"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-watcher.events:
	case <-ctx.Done():
		t.Fatal("missed loss event")
	}
	if n := watcher.snapshot(ctx); n != -1 {
		t.Fatalf("loss gave count=%d", n)
	}
}

type testObjectManager struct{}

func (testObjectManager) GetManagedObjects() (map[dbus.ObjectPath]map[string]map[string]dbus.Variant, *dbus.Error) {
	return map[dbus.ObjectPath]map[string]map[string]dbus.Variant{
		"/org/bluez/hci0":               {"org.bluez.Adapter1": {}},
		"/org/bluez/hci0/dev_synthetic": {"org.bluez.Device1": properties(true, []string{audioSource})},
	}, nil
}
