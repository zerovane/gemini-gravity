//go:build darwin

package pty

import (
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

const (
	tiocPTYGrant = 0x20007454 // TIOCPTYGRANT on macOS
	tiocPTYUnlk  = 0x20007452 // TIOCPTYUNLK on macOS
	tiocPTYGName = 0x40807453 // TIOCPTYGNAME on macOS

	defaultPTYRows = 40
	defaultPTYCols = 120
)

type ptyWinsize struct {
	Row    uint16
	Col    uint16
	Xpixel uint16
	Ypixel uint16
}

// openPTY allocates a macOS pseudo-terminal pair (master, slave) using pure stdlib syscalls.
func openPTY() (*os.File, *os.File, error) {
	masterFD, err := syscall.Open("/dev/ptmx", syscall.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open /dev/ptmx: %w", err)
	}
	master := os.NewFile(uintptr(masterFD), "/dev/ptmx")

	if err := ioctlPtr(master.Fd(), tiocPTYGrant, 0); err != nil {
		_ = master.Close()
		return nil, nil, fmt.Errorf("TIOCPTYGRANT: %w", err)
	}
	if err := ioctlPtr(master.Fd(), tiocPTYUnlk, 0); err != nil {
		_ = master.Close()
		return nil, nil, fmt.Errorf("TIOCPTYUNLK: %w", err)
	}

	var nameBuf [128]byte
	if err := ioctlPtr(master.Fd(), tiocPTYGName, uintptr(unsafe.Pointer(&nameBuf[0]))); err != nil {
		_ = master.Close()
		return nil, nil, fmt.Errorf("TIOCPTYGNAME: %w", err)
	}
	slaveName := cString(nameBuf[:])
	slaveFD, err := syscall.Open(slaveName, syscall.O_RDWR|syscall.O_NOCTTY|syscall.O_CLOEXEC, 0)
	if err != nil {
		_ = master.Close()
		return nil, nil, fmt.Errorf("open slave %s: %w", slaveName, err)
	}
	ws := ptyWinsize{Row: defaultPTYRows, Col: defaultPTYCols}
	_ = ioctlPtr(uintptr(slaveFD), syscall.TIOCSWINSZ, uintptr(unsafe.Pointer(&ws)))
	slave := os.NewFile(uintptr(slaveFD), slaveName)
	return master, slave, nil
}

func ioctlPtr(fd, req, arg uintptr) error {
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, req, arg)
	if errno != 0 {
		return errno
	}
	return nil
}

func cString(b []byte) string {
	for i, c := range b {
		if c == 0 {
			return string(b[:i])
		}
	}
	return string(b)
}
