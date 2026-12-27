package main

import (
	"errors"
	"flag"
	"fmt"
	"slices"
	"strings"
)

// flags is a flag.FlagSet for one command that allows flags after positional
// arguments.
type flags struct {
	*flag.FlagSet
	c   *cli
	cmd command
}

// parse returns the positional arguments. "-h" prints help and returns flag.ErrHelp.
func (f *flags) parse(args []string) ([]string, error) {
	var tail []string
	if i := slices.Index(args, "--"); i >= 0 {
		args, tail = args[:i], args[i+1:]
	}
	var pos []string
	for {
		if err := f.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				f.help()
				return nil, flag.ErrHelp
			}
			return nil, usageError{capitalize(strings.ReplaceAll(err.Error(), "flag provided but not defined: -", "unknown flag: --")) + "."}
		}
		if f.NArg() == 0 {
			break
		}
		pos = append(pos, f.Arg(0))
		args = f.Args()[1:]
	}
	return append(pos, tail...), nil
}

// none parses args and rejects positional arguments.
func (f *flags) none(args []string) error {
	pos, err := f.parse(args)
	if err == nil && len(pos) > 0 {
		return usagef("%s takes no arguments, but got %q.", f.cmd.name, pos[0])
	}
	return err
}

func (f *flags) help() {
	w := f.c.out
	line := "Usage: stowaway " + f.cmd.name
	n := 0
	f.VisitAll(func(*flag.Flag) { n++ })
	if n > 0 {
		line += " [flags]"
	}
	if f.cmd.args != "" {
		line += " " + f.cmd.args
	}
	fmt.Fprintf(w, "%s\n\n%s.\n\nExample:\n  %s\n", line, f.cmd.short, f.cmd.example)
	if n > 0 {
		fmt.Fprint(w, "\nFlags:\n")
		f.VisitAll(func(fl *flag.Flag) {
			name, usage := flag.UnquoteUsage(fl)
			if name != "" {
				name = " " + name
			}
			def := ""
			if fl.DefValue != "" && fl.DefValue != "false" && fl.DefValue != "0" {
				def = " (default " + fl.DefValue + ")"
			}
			fmt.Fprintf(w, "  --%s%s\n        %s%s\n", fl.Name, name, usage, def)
		})
	}
	fmt.Fprint(w, "\n"+exitHelp)
}

func (f *flags) json() *bool { return f.Bool("json", false, "print JSON on standard output") }

// list collects a repeatable flag.
type list []string

func (l *list) String() string     { return strings.Join(*l, ",") }
func (l *list) Set(v string) error { *l = append(*l, v); return nil }

type funcValue func(string) error

func (f funcValue) String() string     { return "" }
func (f funcValue) Set(v string) error { return f(v) }
