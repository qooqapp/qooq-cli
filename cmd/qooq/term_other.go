//go:build !windows

package main

import "os"

// enableVTProcessing: terminals outside Windows interpret ANSI escapes.
func enableVTProcessing(*os.File) bool { return true }
