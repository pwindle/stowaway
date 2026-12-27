package backblaze

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"stowaway/internal/backupapp"
	"stowaway/internal/repo"
)

const (
	wholeFile = 0
	allChunks = ^uint32(0)
	maxID     = 1 << 27 // file IDs count from 1; larger ones are only slower
)

// entry is one line of a log: a version of a file, or of one piece of a large
// file, was uploaded or went away.
type entry struct {
	id     uint64
	chunk  uint32
	gone   bool
	t      int64
	size   int64
	folder string
}

// piece is a file or one piece of a large file.
type piece struct {
	id    uint64
	chunk uint32
}

type version struct {
	t, size int64
	folder  string
}

func logFiles(dir string) ([]string, error) {
	return filepath.Glob(filepath.Join(dir, "bzbackup", "bzdatacenter", "bz_done_*.dat"))
}

// HasHistory reports whether there are upload logs in dir.
func HasHistory(dir string) bool {
	logs, err := logFiles(dir)
	return err == nil && len(logs) > 0
}

// ReadHistory reads the upload logs in dir. excluded says which files the new
// backup will not contain; nil: none. Years of logs can take
// a minute. progress may be nil; it is told how many bytes were read.
func ReadHistory(ctx context.Context, dir string, excluded func(file string) bool, policies []repo.Policy, now time.Time, progress func(done, total int64)) (*backupapp.History, error) {
	logs, err := logFiles(dir)
	if err != nil {
		return nil, err
	}
	if len(logs) == 0 {
		return nil, ErrNotFound
	}
	slices.Sort(logs) // the names hold the date
	tally := backupapp.NewTally(policies, now)
	h := &tally.History

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		entries []entry
		err     error
	}
	// Logs are parsed ahead of time, but only a few, as they are large.
	parsed := make([]chan result, len(logs))
	for i := range parsed {
		parsed[i] = make(chan result, 1)
	}
	slots := make(chan struct{}, max(2, runtime.NumCPU()/2))
	rules := &ruling{excluded: excluded, seen: make([]atomic.Uint32, maxID/16)}
	go func() {
		for i, name := range logs {
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				return
			}
			go func() {
				e, err := parseLog(name, rules)
				parsed[i] <- result{e, err}
			}()
		}
	}()

	live := map[piece]version{}
	last := map[uint64]uint32{} // the highest piece of each large file
	var read int64
	sizes := make([]int64, len(logs))
	for i, name := range logs {
		if st, err := os.Stat(name); err == nil {
			sizes[i] = st.Size()
			h.LogBytes += st.Size()
		}
	}
	month := now.Add(-30 * 24 * time.Hour).Unix()
	retire := func(p piece, t int64) {
		v, ok := live[p]
		if !ok {
			return
		}
		delete(live, p)
		tally.Retire(v.t, t, v.size, v.folder)
	}
	for i := range logs {
		var r result
		select {
		case r = <-parsed[i]:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if r.err != nil {
			return nil, fmt.Errorf("reading the logs of Backblaze: %w", r.err)
		}
		for _, e := range r.entries {
			switch {
			case !e.gone:
				if h.Since.IsZero() {
					h.Since = time.Unix(e.t, 0).UTC()
				}
				p := piece{e.id, e.chunk}
				retire(p, e.t)
				live[p] = version{e.t, e.size, e.folder}
				last[e.id] = max(last[e.id], e.chunk)
				if e.t > month {
					h.MonthBytes += e.size
				}
			case e.chunk != allChunks && e.chunk != wholeFile:
				retire(piece{e.id, e.chunk}, e.t)
			default:
				for c := range last[e.id] + 1 {
					retire(piece{e.id, c}, e.t)
				}
				delete(last, e.id)
			}
		}
		<-slots
		read += sizes[i]
		if progress != nil {
			progress(read, h.LogBytes)
		}
	}
	for _, v := range live {
		h.Bytes += v.size
	}
	return tally.Finish(), nil
}

// ruling remembers which files are excluded: the logs name each of them again
// whenever it changes. Every file ID has two bits, "known" and "excluded".
type ruling struct {
	excluded func(string) bool
	seen     []atomic.Uint32
}

func (r *ruling) skip(id uint64, path []byte) bool {
	if r.excluded == nil {
		return false
	}
	if id >= maxID {
		return r.excluded(string(path))
	}
	word, shift := &r.seen[id/16], id%16*2
	if bits := word.Load() >> shift; bits&1 != 0 {
		return bits&2 != 0
	}
	bits := uint32(1)
	if r.excluded(string(path)) {
		bits = 3
	}
	word.Or(bits << shift)
	return bits == 3
}

// The fields of a log line, separated by tabs.
const (
	fieldOp    = 1 // + uploaded, = same content as another file, - and x gone, ! start of a large file
	fieldTime  = 3
	fieldID    = 6
	fieldChunk = 7 // k0_n00000 for a whole file, k1_n0000b for piece 11, k-_n----- for all of it
	fieldSize  = 12
	fieldPath  = 13
	fieldCount = 14
)

func parseLog(name string, rules *ruling) ([]entry, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []entry
	folders := map[string]string{} // one string for all entries of a folder
	var stamp string
	var t int64
	s := bufio.NewScanner(f)
	s.Buffer(make([]byte, 1<<20), 1<<24)
	field := make([][]byte, 0, fieldCount)
	for s.Scan() {
		field = field[:0]
		for part := range bytes.SplitSeq(s.Bytes(), []byte{'\t'}) {
			field = append(field, part)
		}
		if len(field) != fieldCount || len(field[fieldOp]) != 1 {
			continue
		}
		op := field[fieldOp][0]
		if op != '+' && op != '=' && op != '-' && op != 'x' {
			continue
		}
		var e entry
		if e.id, err = strconv.ParseUint(string(field[fieldID]), 16, 64); err != nil {
			continue
		}
		if string(field[fieldTime]) != stamp {
			at, err := time.Parse("20060102150405", string(field[fieldTime]))
			if err != nil {
				continue
			}
			stamp, t = string(field[fieldTime]), at.Unix()
		}
		e.t = t
		e.gone = op == '-' || op == 'x'
		if e.chunk, err = chunkNo(string(field[fieldChunk])); err != nil || e.chunk == allChunks && !e.gone {
			continue
		}
		if op == '+' && !rules.skip(e.id, field[fieldPath]) {
			if e.size, err = strconv.ParseInt(string(field[fieldSize]), 10, 64); err != nil || e.size < 0 {
				continue
			}
			dir := backupapp.FolderOf(field[fieldPath])
			if known, ok := folders[string(dir)]; ok {
				e.folder = known
			} else {
				e.folder = string(dir)
				folders[e.folder] = e.folder
			}
		}
		out = append(out, e)
	}
	return out, s.Err()
}

func chunkNo(s string) (uint32, error) {
	if s == "k0_n00000" {
		return wholeFile, nil
	}
	if strings.HasPrefix(s, "k-") {
		return allChunks, nil
	}
	_, no, _ := strings.Cut(s, "_n")
	n, err := strconv.ParseUint(no, 16, 31)
	return uint32(n) + 1, err
}
