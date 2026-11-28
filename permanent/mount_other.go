//go:build !linux

package main

import "errors"

// Native offline tests must never mount anything on the host.
func bind(src, dst string) error { return errors.New("bind only supported on Linux") }
func unmount(dst string) error   { return errors.New("unmount only supported on Linux") }
