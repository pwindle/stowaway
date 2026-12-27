package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/term"
)

// lineReader reads one line at a time without buffering past it, so that hidden
// input read from the same terminal is not swallowed.
type lineReader struct{ r io.Reader }

func (l *lineReader) line() (string, error) {
	var b []byte
	var one [1]byte
	for {
		n, err := l.r.Read(one[:])
		if n > 0 {
			if one[0] == '\n' {
				return strings.TrimSuffix(string(b), "\r"), nil
			}
			b = append(b, one[0])
		}
		if err != nil {
			if errors.Is(err, io.EOF) && len(b) > 0 {
				return string(b), nil
			}
			return "", err
		}
	}
}

var errNoInput = errors.New("input ended before the question was answered")

// ask prints a question on standard error and returns the answer, or def if
// the answer is empty.
func (c *cli) ask(question, def string) (string, error) {
	if def != "" {
		fmt.Fprintf(c.err, "%s [%s]: ", question, escape(def))
	} else {
		fmt.Fprintf(c.err, "%s: ", question)
	}
	c.prompting.Store(true)
	defer c.prompting.Store(false)
	s, err := c.lines.line()
	if errors.Is(err, io.EOF) {
		return "", errNoInput
	}
	if err != nil {
		return "", err
	}
	if s = strings.TrimSpace(s); s == "" {
		s = def
	}
	return s, nil
}

// askSecret reads without echo. The answer is not trimmed.
func (c *cli) askSecret(question string) (string, error) {
	fmt.Fprintf(c.err, "%s: ", question)
	c.prompting.Store(true)
	defer c.prompting.Store(false)
	if f, ok := c.in.(*os.File); ok && c.inTTY {
		b, err := term.ReadPassword(int(f.Fd()))
		fmt.Fprintln(c.err)
		return string(b), err
	}
	s, err := c.lines.line()
	if errors.Is(err, io.EOF) {
		return "", errNoInput
	}
	return s, err
}

// confirm asks a yes or no question; the default is no.
func (c *cli) confirm(question string) (bool, error) {
	s, err := c.ask(question+" (yes/no)", "no")
	s = strings.ToLower(s)
	return s == "y" || s == "yes", err
}
