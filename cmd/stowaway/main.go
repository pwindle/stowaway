// Command stowaway is the command line of Stowaway, an encrypted backup tool
// that stores to any provider.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"golang.org/x/term"

	"stowaway/internal/ntfs"
	_ "stowaway/internal/storage/all"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == ntfs.HelperCommand {
		os.Exit(ntfs.RunHelper(os.Args[2:])) // with administrator rights, so nothing else happens
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := newCLI(ctx, os.Stdin, os.Stdout, os.Stderr)

	state, _ := term.GetState(int(os.Stdin.Fd()))
	quit := func() {
		if state != nil {
			term.Restore(int(os.Stdin.Fd()), state) // a hidden prompt leaves echo off
		}
		os.Stderr.WriteString("\n")
		os.Exit(exitError)
	}
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-signals
		// A blocked prompt cannot be cancelled, so it ends at once.
		if c.prompting.Load() {
			quit()
		}
		os.Stderr.WriteString("\nStopping. Press Ctrl-C again to quit at once.\n")
		cancel()
		<-signals
		quit()
	}()

	os.Exit(c.run(os.Args[1:]))
}
