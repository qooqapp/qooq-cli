//go:build windows

package main

import (
	"os"
	"syscall"
)

// enableVTProcessing makes a Windows console interpret ANSI escapes, and
// reports whether it does. A console that cannot (older Windows 10 builds,
// some hosts) would show colour codes as "←[32m" and a spinner that never
// clears, so its caller treats it as no terminal: plain output.
//
// stdlib only: syscall has GetConsoleMode but not SetConsoleMode, which is
// looked up in kernel32 rather than adding golang.org/x/sys as a dependency.
func enableVTProcessing(f *os.File) bool {
	const enableVirtualTerminalProcessing = 0x0004
	h := syscall.Handle(f.Fd())
	var mode uint32
	if err := syscall.GetConsoleMode(h, &mode); err != nil {
		return false // not a console (NUL, a pipe, mintty's pty)
	}
	if mode&enableVirtualTerminalProcessing != 0 {
		return true
	}
	r, _, _ := procSetConsoleMode.Call(uintptr(h), uintptr(mode|enableVirtualTerminalProcessing))
	return r != 0
}

var procSetConsoleMode = syscall.NewLazyDLL("kernel32.dll").NewProc("SetConsoleMode")
