//go:build linux

package main

import (
	"os"
	"syscall"
	"unsafe"
)

func disableEcho(f *os.File) (func(), bool) {
	var orig syscall.Termios
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TCGETS, uintptr(unsafe.Pointer(&orig))); errno != 0 {
		return nil, false
	}
	noEcho := orig
	noEcho.Lflag &^= syscall.ECHO
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TCSETS, uintptr(unsafe.Pointer(&noEcho))); errno != 0 {
		return nil, false
	}
	return func() {
		syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TCSETS, uintptr(unsafe.Pointer(&orig)))
	}, true
}
