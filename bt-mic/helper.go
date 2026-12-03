package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"
)

// These are set by build_armhf.sh from its own freshly built helper.
var helperSHA256, helperSize string

func helperPin() (int64, bool) {
	size, err := strconv.ParseInt(helperSize, 10, 64)
	hash, hashErr := hex.DecodeString(helperSHA256)
	return size, err == nil && size > 0 && size <= 4<<20 && hashErr == nil && len(hash) == sha256.Size && helperSHA256 == hex.EncodeToString(hash)
}

var (
	errHelperIntegrity = errors.New("helper_integrity")
	errHelperOutput    = errors.New("helper_output")
	errHelperTimeout   = errors.New("helper_timeout")
	errHelperFailed    = errors.New("helper_failed")
)

func invokeHelper(parent context.Context, path string, mute bool, guard func() error) error {
	helperBytes, configured := helperPin()
	if !configured {
		return errHelperIntegrity
	}
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return errHelperIntegrity
	}
	f := os.NewFile(uintptr(fd), "mic-control")
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() != helperBytes || st.Mode().Perm()&0022 != 0 || st.Mode().Perm()&0100 == 0 {
		return errHelperIntegrity
	}
	owner, ok := st.Sys().(*syscall.Stat_t)
	if !ok || owner.Uid != uint32(os.Geteuid()) {
		return errHelperIntegrity
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, helperBytes+1))
	if err != nil || n != helperBytes || hex.EncodeToString(h.Sum(nil)) != helperSHA256 {
		return errHelperIntegrity
	}
	if err := guard(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, 1500*time.Millisecond)
	defer cancel()
	action := "unmute"
	if mute {
		action = "mute"
	}
	// Execute the inspected inode, not a second resolution of the original path.
	cmd := exec.CommandContext(ctx, "/proc/self/fd/3", action)
	cmd.ExtraFiles = []*os.File{f}
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	return runBounded(ctx, cmd)
}

type outputBudget struct {
	remaining int
	overflow  bool
}

func (b *outputBudget) Write(p []byte) (int, error) {
	if len(p) > b.remaining {
		n := b.remaining
		b.remaining = 0
		b.overflow = true
		return n, errHelperOutput
	}
	b.remaining -= len(p)
	return len(p), nil
}

func runBounded(ctx context.Context, cmd *exec.Cmd) error {
	b := &outputBudget{remaining: 4096}
	cmd.Stdout, cmd.Stderr = b, b
	cmd.WaitDelay = 200 * time.Millisecond
	err := cmd.Run()
	if b.overflow {
		return errHelperOutput
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return errHelperTimeout
	}
	if err != nil {
		return errHelperFailed
	}
	return nil
}
