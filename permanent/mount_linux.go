//go:build linux

package main

import "syscall"

func bind(src, dst string) error { return syscall.Mount(src, dst, "", syscall.MS_BIND, "") }
func unmount(dst string) error   { return syscall.Unmount(dst, 0) }
