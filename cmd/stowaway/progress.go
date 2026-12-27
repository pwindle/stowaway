package main

import (
	"fmt"
	"io"
	"strings"
	"time"

	"stowaway/internal/repo"
)

// progress shows a single updating line on a terminal, and a plain line now and
// then otherwise.
type progress struct {
	w     io.Writer
	tty   bool
	width func() int
	now   func() time.Time

	phase     string
	since     time.Time // start of the current phase
	baseBytes int64     // BytesDone at that time
	printed   time.Time
	drawn     int // columns on screen
}

const (
	ttyEvery   = 200 * time.Millisecond
	plainEvery = 15 * time.Second
)

func (c *cli) newProgress() *progress {
	return &progress{w: c.err, tty: c.errTTY, width: c.termWidth, now: time.Now}
}

func (p *progress) update(r repo.Progress) {
	if r == (repo.Progress{}) {
		return
	}
	now := p.now()
	newPhase := r.Phase != p.phase
	if newPhase || p.since.IsZero() {
		p.phase, p.since, p.baseBytes = r.Phase, now, r.BytesDone
	}
	every := plainEvery
	if p.tty {
		every = ttyEvery
	}
	if !newPhase && now.Sub(p.printed) < every {
		return
	}
	p.printed = now

	parts := []string{}
	if r.Phase != "" {
		parts = append(parts, capitalize(escape(r.Phase)))
	}
	noun := "files"
	if r.Phase == "healing" || r.Phase == "copying" {
		noun = "objects"
	}
	switch {
	case r.FilesTotal > 0:
		parts = append(parts, fmt.Sprintf("%d/%d %s", r.FilesDone, r.FilesTotal, noun))
	case r.FilesDone > 0:
		parts = append(parts, fmt.Sprintf("%d %s", r.FilesDone, noun))
	}
	switch {
	case r.BytesTotal > 0:
		parts = append(parts, formatSize(r.BytesDone)+" of "+formatSize(r.BytesTotal))
	case r.BytesDone > 0:
		parts = append(parts, formatSize(r.BytesDone))
	}
	if elapsed := now.Sub(p.since).Seconds(); elapsed >= 2 && r.BytesDone > p.baseBytes {
		speed := float64(r.BytesDone-p.baseBytes) / elapsed
		parts = append(parts, formatSize(int64(speed))+"/s")
		if left := r.BytesTotal - r.BytesDone; left > 0 && speed >= 1 {
			parts = append(parts, formatDuration(time.Duration(float64(left)/speed*float64(time.Second)))+" left")
		}
	}
	if r.Errors > 0 {
		parts = append(parts, fmt.Sprintf("%d errors", r.Errors))
	}
	line := strings.Join(parts, ", ")

	if !p.tty {
		fmt.Fprintln(p.w, line)
		return
	}
	w := p.width()
	if w <= 0 {
		w = 80
	}
	w-- // writing the last column would wrap on some terminals
	if room := w - width(line) - 2; r.Current != "" && room >= 8 {
		line += "  " + shortenPath(escape(r.Current), room)
	}
	line = truncate(line, w)
	n := width(line)
	fmt.Fprint(p.w, "\r"+line+strings.Repeat(" ", max(0, min(p.drawn, w)-n)))
	p.drawn = n
}

// clear removes the progress line.
func (p *progress) clear() {
	if p.tty && p.drawn > 0 {
		fmt.Fprint(p.w, "\r"+strings.Repeat(" ", p.drawn)+"\r")
		p.drawn = 0
	}
}
