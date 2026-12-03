package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"
)

const runtimeDir = "/bkupgrade/data/street-bt-mic-v1"
const systemBusSocket = "/var/run/dbus/system_bus_socket"

func main() {
	syscall.Umask(0077)
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: bt-mic start|status|stop")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "start":
		if _, ok := helperPin(); !ok {
			err = errHelperIntegrity
			break
		}
		err = startDaemon(runtimeDir)
	case "stop":
		err = stopDaemon(runtimeDir)
	case "status":
		var s status
		s, err = readStatus(runtimeDir)
		_ = json.NewEncoder(os.Stdout).Encode(s)
		if err != nil {
			os.Exit(1)
		}
		return
	case "_launch":
		if _, ok := helperPin(); !ok {
			err = errHelperIntegrity
			break
		}
		err = launch(runtimeDir, systemBusSocket)
	default:
		fmt.Fprintln(os.Stderr, "usage: bt-mic start|status|stop")
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, safeLabel(err))
		os.Exit(1)
	}
}

func startDaemon(dir string) error {
	if err := privateDir(dir); err != nil {
		return err
	}
	if err := mayAct(dir); err != nil {
		if errors.Is(err, errDisabled) {
			return nil
		}
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return errRuntime
	}
	r, w, err := os.Pipe()
	if err != nil {
		return errRuntime
	}
	defer r.Close()
	cmd := exec.Command(exe, "_launch")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.ExtraFiles = []*os.File{w}
	err = cmd.Start()
	_ = w.Close()
	if err != nil {
		return errRuntime
	}
	_ = r.SetReadDeadline(time.Now().Add(4 * time.Second))
	var ack [1]byte
	if _, err := io.ReadFull(r, ack[:]); err != nil || ack[0] != 1 {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return errRuntime
	}
	_ = cmd.Process.Release()
	return nil
}

func launch(dir, socket string) error {
	ready := os.NewFile(3, "startup")
	if ready == nil {
		return errRuntime
	}
	defer ready.Close()
	notify, cancelNotify := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer cancelNotify()
	ctx, cancel := context.WithCancel(notify)
	defer cancel()
	ack := func() {
		if _, err := ready.Write([]byte{1}); err != nil {
			cancel()
		}
		_ = ready.Close()
	}
	err := serve(ctx, dir, socket, ack)
	if errors.Is(err, errAlreadyRunning) || errors.Is(err, errDisabled) {
		ack()
		return nil
	}
	return err
}
