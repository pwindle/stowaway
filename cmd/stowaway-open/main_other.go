//go:build !windows

// This program is only for Windows.
package main

import "os"

func main() {
	os.Stderr.WriteString("This program is only for Windows.\n")
	os.Exit(1)
}
