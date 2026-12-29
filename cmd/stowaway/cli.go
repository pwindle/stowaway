package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"sync/atomic"

	"golang.org/x/term"

	"stowaway/internal/app"
	"stowaway/internal/repo"
)

// Exit codes.
const (
	exitOK       = 0
	exitError    = 1
	exitUsage    = 2
	exitPartial  = 3
	exitProblems = 4
	exitBusy     = 5
)

const exitHelp = `Exit codes:
  0  success
  1  error
  2  wrong usage
  3  finished, but some files could not be read or restored
  4  check found problems
  5  another job is running or the backup is locked
`

type cli struct {
	ctx       context.Context
	in        io.Reader
	out, err  io.Writer
	cwd       string
	inTTY     bool
	outTTY    bool
	errTTY    bool
	termWidth func() int // columns of the terminal, 0 if unknown
	prompting atomic.Bool
	lines     *lineReader
}

func newCLI(ctx context.Context, in io.Reader, out, errw io.Writer) *cli {
	c := &cli{ctx: ctx, in: in, out: out, err: errw}
	c.cwd, _ = os.Getwd()
	isTTY := func(v any) bool {
		f, ok := v.(*os.File)
		return ok && term.IsTerminal(int(f.Fd()))
	}
	c.inTTY, c.outTTY, c.errTTY = isTTY(in), isTTY(out), isTTY(errw)
	c.termWidth = func() int {
		for _, v := range []any{out, errw} {
			if f, ok := v.(*os.File); ok {
				if w, _, err := term.GetSize(int(f.Fd())); err == nil && w > 0 {
					return w
				}
			}
		}
		return 0
	}
	c.lines = &lineReader{r: in}
	return c
}

// usageError is a mistake in the command line.
type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

func usagef(format string, a ...any) error { return usageError{fmt.Sprintf(format, a...)} }

// exitStatus ends a command with a particular exit code; msg may be empty.
type exitStatus struct {
	code int
	msg  string
}

func (e exitStatus) Error() string { return e.msg }

type command struct {
	name    string
	args    string // positional arguments, for help
	short   string
	example string
	run     func(c *cli, f *flags, args []string) error
}

var commands []command

func init() {
	commands = []command{
		{"setup", "", "Choose storage and set up backups on this computer", "stowaway setup", (*cli).setup},
		{"backup", "", "Back up the configured folders now", "stowaway backup --dry-run", (*cli).backup},
		{"snapshots", "", "List backups", "stowaway snapshots --json", (*cli).snapshots},
		{"undelete", "<snapshot>...", "Bring deleted backups back; \"snapshots --deleted\" lists them", "stowaway undelete 3f2a", (*cli).undelete},
		{"keep", "<snapshot>", "Keep a backup for good, whatever the history setting says", "stowaway keep 3f2a", (*cli).keep},
		{"ls", "[snapshot] [path]", "List files in a backup", `stowaway ls latest "C:\Users\me\Documents"`, (*cli).ls},
		{"find", "<pattern>", "Search for files by name", `stowaway find "*.docx"`, (*cli).find},
		{"versions", "<path>", "Show the versions of a file", "stowaway versions notes.txt", (*cli).versions},
		{"restore", "<path>...", "Restore files or folders", "stowaway restore --to D:\\recovered Documents", (*cli).restore},
		{"cat", "<path>", "Write one file to standard output", "stowaway cat notes.txt > old-notes.txt", (*cli).cat},
		{"diff", "<older> <newer>", "Show what changed between two backups", "stowaway diff 3f2a latest", (*cli).diff},
		{"status", "", "Show whether backups are healthy", "stowaway status", (*cli).status},
		{"space", "[folder...]", "Show what takes the space", "stowaway space --all", (*cli).space},
		{"trim", "[pattern...]", "Take what you leave out now out of the old backups too", "stowaway trim --dry-run", (*cli).trim},
		{"import", "[backblaze|file-history|duplicati]", "Take over the settings of another backup program", "stowaway import --history", (*cli).importFrom},
		{"backblaze", "", "The same as \"import backblaze\"", "stowaway backblaze --history", (*cli).backblaze},
		{"copy", "[list|add|remove <name>|sync [name]|recover <name>|let-go <name>]", "Keep a second copy, for example on a USB drive", `stowaway copy add E:\stowaway-copy`, (*cli).copy},
		{"cost", "", "Compare what you pay with the cheapest option", "stowaway cost", (*cli).cost},
		{"providers", "", "Rank storage providers by price", "stowaway providers --size 2TB --split 2+1", (*cli).providers},
		{"check", "", "Verify the backup", "stowaway check --sample 256MB", (*cli).check},
		{"prune", "", "Forget old backups and free space", "stowaway prune --dry-run", (*cli).prune},
		{"heal", "", "Rebuild missing parts of a split backup", "stowaway heal --verify", (*cli).heal},
		{"move", "", "Move the backup to another provider", "stowaway move --plan b2 --param bucket=my-backup --secret access_key=env:B2_KEY_ID --secret secret_key=env:B2_KEY", (*cli).move},
		{"replace", "<destination>", "Rebuild one destination of a split backup somewhere else", "stowaway replace b2 --plan idrive-e2 --param bucket=my-backup --secret access_key=env:E2_KEY_ID --secret secret_key=env:E2_KEY", (*cli).replace},
		{"keys", "list|add-passphrase|add-recovery|remove <id>", "Manage the ways to unlock the backup", "stowaway keys add-recovery --recovery-key-file key.txt", (*cli).keys},
		{"kit", "[file]", "Make a recovery kit, which says where the backup is", "stowaway kit stowaway-kit.txt", (*cli).kit},
		{"unlock", "", "Remove locks left by an interrupted run", "stowaway unlock", (*cli).unlock},
		{"config", "show|get <key>|set <key> <value>|export <file>|import <file>", "Show or change settings", "stowaway config set schedule.mode daily", (*cli).config},
		{"backends", "", "List storage types and their settings", "stowaway backends", (*cli).backends},
		{"serve", "", "Run the web interface and the scheduler", "stowaway serve --background", (*cli).serve},
		{"ui", "", "Open the page of Stowaway", "stowaway ui", (*cli).ui},
		{"stop", "", "Stop the background service", "stowaway stop", (*cli).stop},
		{"update", "", "Install the newest version", "stowaway update --check", (*cli).update},
		{"autostart", "on|off|status", "Start the background service at login", "stowaway autostart status", (*cli).autostart},
		{"version", "", "Show the version", "stowaway version", (*cli).version},
	}
}

func lookupCommand(name string) (command, bool) {
	for _, cmd := range commands {
		if cmd.name == name {
			return cmd, true
		}
	}
	return command{}, false
}

func (c *cli) usage(w io.Writer) {
	fmt.Fprint(w, "Stowaway makes encrypted backups and stores them with any provider.\n\nUsage: stowaway <command> [flags]\n\nCommands:\n")
	for _, cmd := range commands {
		fmt.Fprintf(w, "  %-10s %s\n", cmd.name, cmd.short)
	}
	fmt.Fprint(w, "\nRun \"stowaway <command> -h\" for details.\n\n"+exitHelp)
}

// run executes one command line and returns the exit code.
func (c *cli) run(args []string) int {
	if len(args) == 0 {
		c.usage(c.err)
		return exitUsage
	}
	name, rest := args[0], args[1:]
	switch name {
	case "-h", "--help", "-help", "help":
		if len(rest) > 0 {
			return c.run([]string{rest[0], "-h"})
		}
		c.usage(c.out)
		return exitOK
	case "--version":
		name = "version"
	}
	cmd, ok := lookupCommand(name)
	if !ok {
		fmt.Fprintf(c.err, "Unknown command %q. Run \"stowaway help\" for the list of commands.\n", name)
		return exitUsage
	}
	f := &flags{FlagSet: flag.NewFlagSet(cmd.name, flag.ContinueOnError), c: c, cmd: cmd}
	f.SetOutput(io.Discard)
	return c.finish(cmd, cmd.run(c, f, rest))
}

// finish reports err and turns it into an exit code.
func (c *cli) finish(cmd command, err error) int {
	var usage usageError
	var status exitStatus
	var locked *repo.LockedError
	switch {
	case err == nil, errors.Is(err, flag.ErrHelp):
		return exitOK
	case errors.As(err, &usage):
		fmt.Fprintf(c.err, "%s\nRun \"stowaway %s -h\" for help.\n", escape(usage.msg), cmd.name)
		return exitUsage
	case errors.As(err, &status):
		if status.msg != "" {
			fmt.Fprintln(c.err, escape(status.msg))
		}
		return status.code
	case errors.Is(err, app.ErrBusy):
		fmt.Fprintln(c.err, busyMessage)
		return exitBusy
	case errors.As(err, &locked):
		fmt.Fprintf(c.err, "%s.\nWait for it to finish. If that process is no longer running, run \"stowaway unlock\".\n", escape(capitalize(locked.Error())))
		return exitBusy
	case errors.Is(err, context.Canceled):
		fmt.Fprintln(c.err, "Cancelled.")
		return exitError
	case errors.Is(err, app.ErrNotConfigured):
		fmt.Fprintln(c.err, "Stowaway is not set up on this computer yet. Run \"stowaway setup\" first.")
		return exitError
	}
	fmt.Fprintln(c.err, "Error: "+escape(err.Error()))
	return exitError
}

const busyMessage = "Another Stowaway job is running, probably in the background service. Wait for it to finish (\"stowaway status\" shows it), then try again."

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// open loads the application. If configured is true, setup must have been done.
func (c *cli) open(configured bool) (*app.App, error) {
	a, err := app.Open("")
	if err != nil {
		return nil, err
	}
	if configured && !a.Configured() {
		a.Close()
		return nil, app.ErrNotConfigured
	}
	return a, nil
}

// openRepo opens the application and its repository.
func (c *cli) openRepo() (*app.App, *repo.Repo, error) {
	a, err := c.open(true)
	if err != nil {
		return nil, nil, err
	}
	r, err := a.Repo(c.ctx)
	if err != nil {
		a.Close()
		return nil, nil, err
	}
	return a, r, nil
}
