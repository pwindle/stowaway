package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"
)

// escape makes control and text-direction characters visible, so that a hostile
// file name cannot drive the terminal or disguise itself.
func escape(s string) string {
	if strings.IndexFunc(s, unsafeRune) < 0 && utf8.ValidString(s) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && n == 1:
			fmt.Fprintf(&b, `\x%02x`, s[i])
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case unsafeRune(r) && r < 0x80:
			fmt.Fprintf(&b, `\x%02x`, r)
		case unsafeRune(r):
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
		i += n
	}
	return b.String()
}

func unsafeRune(r rune) bool {
	return unicode.IsControl(r) || r == 0x2028 || r == 0x2029 || r == 0x200e || r == 0x200f ||
		r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069
}

// runeWidth is the number of terminal columns r takes.
func runeWidth(r rune) int {
	switch {
	case unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf):
		return 0
	case r >= 0x1100 && (r <= 0x115f || r >= 0x2e80 && r <= 0xa4cf || r >= 0xac00 && r <= 0xd7a3 ||
		r >= 0xf900 && r <= 0xfaff || r >= 0xfe30 && r <= 0xfe6f || r >= 0xff00 && r <= 0xff60 ||
		r >= 0xffe0 && r <= 0xffe6 || r >= 0x1f300 && r <= 0x1faff || r >= 0x20000 && r <= 0x3fffd):
		return 2
	}
	return 1
}

func width(s string) int {
	n := 0
	for _, r := range s {
		n += runeWidth(r)
	}
	return n
}

// truncate shortens s to at most max columns, keeping the start.
func truncate(s string, max int) string {
	if width(s) <= max {
		return s
	}
	if max <= 3 {
		return strings.Repeat(".", maxInt(max, 0))
	}
	n := 0
	for i, r := range s {
		if n += runeWidth(r); n > max-3 {
			return s[:i] + "..."
		}
	}
	return s
}

// shortenPath shortens s to at most max columns, keeping the end (the file name).
func shortenPath(s string, max int) string {
	if width(s) <= max {
		return s
	}
	if max <= 3 {
		return strings.Repeat(".", maxInt(max, 0))
	}
	r := []rune(s)
	n, i := 0, len(r)
	for i > 0 && n+runeWidth(r[i-1]) <= max-3 {
		i--
		n += runeWidth(r[i])
	}
	return "..." + string(r[i:])
}

func maxInt(a, b int) int { return max(a, b) }

type column struct {
	title string
	right bool // right-aligned
	flex  bool // shortened, or dropped, to fit the terminal; at most one, the last
}

// writeTable prints rows in columns. maxWidth 0 means unlimited. Cells are
// escaped here. A flexible last column is shortened to fit, or left out when
// there is no useful room for it.
func writeTable(w io.Writer, cols []column, rows [][]string, maxWidth int) {
	const gap = 2
	cells := make([][]string, len(rows)+1)
	for i := range cells {
		cells[i] = make([]string, len(cols))
		for j := range cols {
			if i == 0 {
				cells[i][j] = cols[j].title
			} else if j < len(rows[i-1]) {
				cells[i][j] = escape(rows[i-1][j])
			}
		}
	}
	widths := make([]int, len(cols))
	for _, row := range cells {
		for j, s := range row {
			widths[j] = max(widths[j], width(s))
		}
	}
	n := len(cols)
	if n > 0 && cols[n-1].flex && maxWidth > 0 {
		used := 0
		for j := 0; j < n-1; j++ {
			used += widths[j] + gap
		}
		switch room := maxWidth - used; {
		case room >= 12:
			widths[n-1] = min(widths[n-1], room)
		default:
			n--
		}
	}
	for _, row := range cells {
		var b strings.Builder
		for j := 0; j < n; j++ {
			s := row[j]
			if cols[j].flex {
				s = truncate(s, widths[j])
			}
			pad := strings.Repeat(" ", max(0, widths[j]-width(s)))
			if j > 0 {
				b.WriteString("  ")
			}
			if cols[j].right {
				b.WriteString(pad + s)
			} else {
				b.WriteString(s + pad)
			}
		}
		line := strings.TrimRight(b.String(), " ")
		if maxWidth > 0 {
			line = truncate(line, maxWidth)
		}
		fmt.Fprintln(w, line)
	}
}

// table prints rows to standard output, fitted to the terminal.
func (c *cli) table(cols []column, rows [][]string) {
	w := 0
	if c.outTTY {
		w = c.termWidth()
	}
	writeTable(c.out, cols, rows, w)
}

func (c *cli) printJSON(v any) error {
	e := json.NewEncoder(c.out)
	e.SetIndent("", "  ")
	e.SetEscapeHTML(false)
	return e.Encode(v)
}

func (c *cli) say(format string, a ...any)  { fmt.Fprintf(c.out, format+"\n", a...) }
func (c *cli) note(format string, a ...any) { fmt.Fprintf(c.err, format+"\n", a...) }

// orEmpty keeps empty lists as [] rather than null in JSON.
func orEmpty[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func plural(n int64, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}
