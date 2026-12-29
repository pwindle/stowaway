package repo

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/text/unicode/norm"

	"stowaway/internal/crypto"
	"stowaway/internal/storage"
)

const (
	batchFiles   = 256       // files open at once
	batchBytes   = 512 << 20 // and roughly how much they hold together
	rangeGap     = 128 << 10 // unneeded bytes worth downloading to save a request
	maxRange     = 32 << 20
	fileOps      = 16 // files created or renamed at the same time
	partialStart = ".stowaway-partial-"
)

type restoreFile struct {
	snap, dest string
	n          *node
	offsets    []int64

	tmp *os.File
	mu  sync.Mutex
	err error
}

func (f *restoreFile) fail(err error) {
	f.mu.Lock()
	if f.err == nil {
		f.err = err
	}
	f.mu.Unlock()
}

type restoreDir struct {
	dest string
	n    *node
	keep bool // it existed before: leave its times and permissions alone
}

type restorer struct {
	r   *Repo
	idx *index
	o   RestoreOptions
	res RestoreResult

	files []*restoreFile
	dirs  []restoreDir
	links []restoreDir

	bytesDone, filesDone, bytesDown, errCount atomic.Int64
	bytesTotal                                int64
	failures                                  atomic.Int64 // downloads that failed in a row
	again                                     sync.Once    // see refresh
	looked                                    bool
	stale                                     bool // while planning: below a folder kept from an earlier backup
	fresh                                     *index
	sources                                   []string          // of the snapshot, as snapshot paths
	taken                                     map[string]string // folded destination -> snapshot path
	current                                   atomic.Value
	mu                                        sync.Mutex
}

func (t *restorer) fail(p string, err error) {
	t.errCount.Add(1)
	t.mu.Lock()
	if len(t.res.Errors) < maxRecordedErrors {
		t.res.Errors = append(t.res.Errors, FileError{Path: p, Error: err.Error()})
	}
	t.mu.Unlock()
	if t.o.OnError != nil {
		t.o.OnError(p, err)
	}
}

// Restore writes files from a snapshot. Files appear under their final name
// only when complete and verified. A file that fails is reported in the result
// and does not stop the others.
func (r *Repo) Restore(ctx context.Context, o RestoreOptions) (*RestoreResult, error) {
	start := r.now()
	switch o.Overwrite {
	case "":
		o.Overwrite = OverwriteNever
	case OverwriteNever, OverwriteChanged, OverwriteAlways:
	default:
		return nil, fmt.Errorf("unknown overwrite mode %q", o.Overwrite)
	}
	if o.Downloads <= 0 {
		o.Downloads = 4
	}
	snap, err := r.Snapshot(ctx, o.SnapshotID)
	if err != nil {
		return nil, err
	}
	idx, err := r.loadIndex(ctx, true)
	if err != nil {
		return nil, err
	}
	root := &node{Name: "/", Type: TypeDir, Subtree: snap.Tree}
	if o.Target == "" && snap.OS != runtime.GOOS {
		return nil, fmt.Errorf("this backup was made on %s, so its files have no original place on this computer; choose a folder to restore into", snap.OS)
	}
	if o.Target != "" {
		if o.Target, err = filepath.Abs(o.Target); err != nil {
			return nil, err
		}
	}
	t := &restorer{r: r, idx: idx, o: o, taken: map[string]string{}}
	for _, s := range snap.Sources {
		if p, err := snapshotPath(snap.OS, s); err == nil {
			t.sources = append(t.sources, p)
		}
	}
	paths := o.Paths
	if len(paths) == 0 {
		paths = []string{"/"}
	}
	seen := map[string]bool{}
	for _, p := range paths {
		p = path.Clean("/" + p)
		n := root
		if p != "/" {
			n, err = r.lookupIn(ctx, idx, snap, p)
			if err != nil && isMissing(err) && t.lookHarder(ctx) {
				n, err = r.lookupIn(ctx, idx, snap, p)
			}
			if err != nil {
				return nil, err
			}
			if dir := t.linkAbove(p); dir != "" {
				t.fail(p, fmt.Errorf("%s %w", dir, errLinkInPlace))
				continue
			}
		}
		if err := t.plan(ctx, p, n, seen); err != nil {
			return nil, err
		}
	}
	for _, f := range t.files {
		t.bytesTotal += f.n.Size
	}
	stop := report(o.Progress, func() Progress {
		p := Progress{Phase: "restoring", FilesDone: t.filesDone.Load(), FilesTotal: int64(len(t.files)),
			BytesDone: t.bytesDone.Load(), BytesTotal: t.bytesTotal, Errors: t.errCount.Load()}
		p.Current, _ = t.current.Load().(string)
		return p
	})
	defer stop()
	if o.DryRun {
		t.res.Files, t.res.Dirs, t.res.Bytes = int64(len(t.files)+len(t.links)), int64(len(t.dirs)), t.bytesTotal
		return &t.res, nil
	}
	t.sweep()
	made := r.madeFolders()
	defer made.close()
	for i, d := range t.dirs {
		if _, err := os.Stat(d.dest); err == nil {
			// Not if a restore that was interrupted made it: it is not finished.
			t.dirs[i].keep = o.Overwrite == OverwriteNever && !made.has(d.dest)
		} else {
			made.add(d.dest)
		}
		if err := os.MkdirAll(d.dest, 0o700); err != nil {
			t.fail(d.dest, err)
			continue
		}
		t.res.Dirs++
	}
	for i := 0; i < len(t.files); {
		j, size := i, int64(0)
		for j < len(t.files) && j-i < batchFiles && (j == i || size+t.files[j].n.Size <= batchBytes) {
			size += t.files[j].n.Size
			j++
		}
		if err := t.batch(ctx, t.files[i:j]); err != nil {
			return nil, err
		}
		i = j
	}
	// Links come after all files, so that nothing is ever written through one.
	for _, l := range t.links {
		if err := t.link(l); err != nil {
			t.fail(l.dest, err)
		} else {
			t.res.Files++
		}
	}
	// Deepest first: writing into a directory changes its times.
	for i := len(t.dirs) - 1; i >= 0; i-- {
		if d := t.dirs[i]; d.n.MTime != (stamp{}) && !d.keep {
			if err := applyMeta(d.dest, d.n); err != nil && !errors.Is(err, fs.ErrNotExist) {
				t.fail(d.dest, err)
			}
		}
	}
	made.done()
	t.res.BytesDownloaded = t.bytesDown.Load()
	t.res.Duration = r.now().Sub(start)
	return &t.res, nil
}

// partialName starts the names of unfinished files of this process.
func partialName() string {
	host, _ := os.Hostname()
	sum := sha256.Sum256([]byte(host))
	return fmt.Sprintf("%s%x-%d-", partialStart, sum[:4], os.Getpid())
}

// abandoned reports whether nobody is going to finish an unfinished file: the
// process that began it on this computer is gone, or nothing was written to it
// for a day.
func abandoned(name string, changed time.Time) bool {
	parts := strings.Split(strings.TrimPrefix(name, partialStart), "-")
	mine := strings.Split(strings.TrimPrefix(partialName(), partialStart), "-")
	if len(parts) == 3 && parts[0] == mine[0] {
		if pid, err := strconv.Atoi(parts[1]); err == nil && parts[1] != mine[1] && !processAlive(pid) {
			return true
		} // or else another program may have got its number since
	}
	return time.Since(changed) > 24*time.Hour
}

// sweep removes the unfinished files of killed restores from the folders that
// this one writes to.
func (t *restorer) sweep() {
	dirs := map[string]bool{}
	for _, d := range t.dirs {
		dirs[d.dest] = true
	}
	for _, f := range t.files {
		dirs[filepath.Dir(f.dest)] = true
	}
	for _, l := range t.links {
		dirs[filepath.Dir(l.dest)] = true
	}
	for dir := range dirs {
		entries, _ := os.ReadDir(dir) // most often it does not exist yet
		for _, e := range entries {
			if !strings.HasPrefix(e.Name(), partialStart) || e.IsDir() {
				continue
			}
			if fi, err := e.Info(); err == nil && abandoned(e.Name(), fi.ModTime()) {
				os.Remove(filepath.Join(dir, e.Name()))
			}
		}
	}
}

// madeFolders remembers in the cache which folders a restore made, by hashes of
// their paths, until it has finished. When it is killed, the next one can tell
// them from folders that were there before, whose times are the user's.
type madeFolders struct {
	c    *cache
	f    *os.File
	seen map[string]bool
}

const madeFile = "restoring"

func (r *Repo) madeFolders() *madeFolders {
	m := &madeFolders{c: r.cache, seen: map[string]bool{}}
	if m.c == nil {
		return m
	}
	b, _ := m.c.get(".", madeFile)
	for line := range strings.Lines(string(b)) {
		m.seen[strings.TrimSpace(line)] = true
	}
	m.f, _ = os.OpenFile(m.c.path(".", madeFile), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	return m
}

func (m *madeFolders) key(dir string) string {
	sum := sha256.Sum256([]byte(dir))
	return hex.EncodeToString(sum[:16])
}

func (m *madeFolders) has(dir string) bool { return m.seen[m.key(dir)] }

func (m *madeFolders) add(dir string) {
	if m.f != nil {
		m.f.WriteString(m.key(dir) + "\n") // without it only the times suffer
	}
}

func (m *madeFolders) close() {
	if m.f != nil {
		m.f.Close()
		m.f = nil
	}
}

func (m *madeFolders) done() {
	m.close()
	m.c.remove(".", madeFile)
}

func (t *restorer) dest(p string) (string, error) {
	if t.o.Target == "" {
		return NativePath(p)
	}
	return restorePath(t.o.Target, p)
}

func (t *restorer) plan(ctx context.Context, p string, n *node, seen map[string]bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if seen[p] {
		return nil
	}
	seen[p] = true
	if n.Stale && !t.stale {
		t.stale = true
		defer func() { t.stale = false }()
	}
	dest, err := t.dest(p)
	segs := splitPath(p)
	virtual := t.o.Target == "" && err != nil && // "/", "/UNC", and "/UNC/server"
		(len(segs) == 0 || segs[0] == "UNC" && len(segs) < 3)
	if err != nil && !virtual {
		t.fail(p, err)
		return nil
	}
	switch n.Type {
	case TypeDir:
		if !virtual {
			if t.linkAt(p) {
				t.fail(dest, errLinkInPlace)
				return nil
			}
			t.dirs = append(t.dirs, restoreDir{dest: dest, n: n})
		}
		tr, err := t.r.loadTree(ctx, t.idx, n.Subtree)
		if err != nil && isMissing(err) && t.lookHarder(ctx) {
			tr, err = t.r.loadTree(ctx, t.idx, n.Subtree)
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			t.fail(p, err)
			return nil
		}
		for _, c := range tr.Nodes {
			if err := t.plan(ctx, path.Join(p, c.name()), c, seen); err != nil {
				return err
			}
		}
	case TypeSymlink:
		if t.wanted(dest, n) && t.claim(p, dest) {
			t.links = append(t.links, restoreDir{dest: dest, n: n})
		}
	case TypeFile:
		if !t.wanted(dest, n) || !t.claim(p, dest) {
			return nil
		}
		off, err := t.r.offsets(ctx, t.idx, n)
		if err != nil && isMissing(err) && t.lookHarder(ctx) {
			off, err = t.r.offsets(ctx, t.idx, n)
		}
		if err != nil {
			t.fail(p, err)
			return nil
		}
		t.files = append(t.files, &restoreFile{snap: p, dest: dest, n: n, offsets: off})
		if t.stale {
			t.res.Stale++
			if len(t.res.StaleFiles) < maxRecordedErrors {
				t.res.StaleFiles = append(t.res.StaleFiles, p)
			}
		}
	}
	return nil
}

var errLinkInPlace = errors.New("is a link to another place now, so nothing was restored into it; remove the link, or restore into another folder")

// linkAt reports whether a folder of the snapshot is a link on this computer.
// Writing through it would replace files outside of what is being restored. The
// chosen folders themselves, and what is above them, may be links: they were
// followed when the backup was made.
func (t *restorer) linkAt(p string) bool {
	if t.o.Target == "" && !slices.ContainsFunc(t.sources, func(s string) bool {
		return strings.HasPrefix(p, strings.TrimSuffix(s, "/")+"/")
	}) {
		return false
	}
	dest, err := t.dest(p)
	if err != nil || p == "/" {
		return false
	}
	e, err := statEntry(dest, false)
	return err == nil && e.typ == TypeSymlink
}

// linkAbove returns the first folder on the way to p that is a link now.
func (t *restorer) linkAbove(p string) string {
	segs := splitPath(p)
	for i := 1; i < len(segs); i++ {
		if dir := "/" + strings.Join(segs[:i], "/"); t.linkAt(dir) {
			return dir
		}
	}
	return ""
}

// claim reserves a destination. Two files whose names differ only in case would
// replace each other on Windows and macOS.
func (t *restorer) claim(p, dest string) bool {
	k := strings.ToLower(norm.NFC.String(dest))
	first, dup := t.taken[k]
	if !dup {
		t.taken[k] = p
		return true
	}
	if runtime.GOOS != "windows" && runtime.GOOS != "darwin" && !ignoresCase(filepath.Dir(dest)) {
		return true
	}
	t.fail(dest, fmt.Errorf("this computer cannot tell its name from that of %s; restore it by itself into another folder", first))
	return false
}

// ignoresCase finds out whether "a" and "A" are the same file in a directory, or
// in the closest one above it that exists.
func ignoresCase(dir string) bool {
	for {
		f, err := os.CreateTemp(dir, partialStart+"*")
		if err == nil {
			f.Close()
			defer os.Remove(f.Name())
			_, err := os.Lstat(filepath.Join(dir, strings.ToUpper(filepath.Base(f.Name()))))
			return err == nil
		}
		up := filepath.Dir(dir)
		if up == dir || !errors.Is(err, fs.ErrNotExist) {
			return false
		}
		dir = up
	}
}

func (t *restorer) wanted(dest string, n *node) bool {
	e, err := statEntry(dest, false)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || t.o.Overwrite != OverwriteNever {
			return true
		}
		_, err = os.Lstat(dest)
		return err != nil
	}
	if t.o.Overwrite == OverwriteAlways {
		return true
	}
	if t.o.Overwrite == OverwriteChanged {
		same := e.typ == n.Type && (n.Type != TypeFile || e.size == n.Size) &&
			e.mtime.Truncate(100).Equal(n.MTime.time().Truncate(100)) // NTFS counts in 100 ns
		if !same {
			return true
		}
	}
	t.res.Skipped++
	return false
}

func (t *restorer) link(l restoreDir) error {
	dir := filepath.Dir(l.dest)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// Under another name first: Windows lets few accounts create links, and what
	// is there now must survive if this fails.
	tmp := filepath.Join(dir, partialName()+crypto.RandomHex(8))
	if err := os.Symlink(l.n.target(), tmp); err != nil {
		return err
	}
	err := t.replace(tmp, l.dest)
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

// replace moves a finished file or link to its final name.
func (t *restorer) replace(tmp, dest string) error {
	if fi, err := os.Lstat(dest); err == nil {
		e, eerr := statEntry(dest, false)
		switch {
		case t.o.Overwrite == OverwriteNever:
			return errors.New("a file with this name appeared during the restore; it was left alone")
		case eerr == nil && e.typ == TypeSymlink:
			// Windows cannot rename over a link to a folder.
			if err := os.Remove(dest); err != nil {
				return err
			}
		case fi.IsDir():
			return errors.New("a folder is in the way")
		default:
			makeWritable(dest)
		}
	}
	return os.Rename(tmp, dest)
}

// piece is one use of a blob: a place in a file to write it to.
type piece struct {
	f   *restoreFile
	off int64
}

type want struct {
	b      packBlob
	pieces []piece
}

type fetch struct {
	pack  *packInfo
	blobs []want // in pack order, close together
}

// batch restores a set of files together. Files backed up together share packs,
// so this turns many small files into few requests.
func (t *restorer) batch(ctx context.Context, files []*restoreFile) error {
	defer func() { // on every path, leave no partial files behind
		for _, f := range files {
			if f.tmp != nil {
				name := f.tmp.Name()
				f.tmp.Close()
				os.Remove(name)
			}
		}
	}()
	// Creating and renaming files takes longer than filling them, so do it side by side.
	if err := parallel(ctx, len(files), fileOps, func(ctx context.Context, i int) error {
		f := files[i]
		if err := os.MkdirAll(filepath.Dir(f.dest), 0o700); err != nil {
			f.fail(err)
			return nil
		}
		tmp, err := os.CreateTemp(filepath.Dir(f.dest), partialName()+"*")
		if err != nil {
			f.fail(err)
			return nil
		}
		f.tmp = tmp
		if err := tmp.Truncate(f.n.Size); err != nil { // finds out early that the disk is full
			f.fail(err)
		}
		return nil
	}); err != nil {
		return err
	}
	wants := map[crypto.ID]*want{}
	packs := map[*packInfo][]*want{}
	for _, f := range files {
		if f.err != nil {
			continue
		}
		for i, id := range f.n.Content {
			w := wants[id]
			if w == nil {
				ref := t.idx.find(id)[0]
				w = &want{b: ref.blob()}
				wants[id] = w
				packs[ref.pack] = append(packs[ref.pack], w)
			}
			w.pieces = append(w.pieces, piece{f, f.offsets[i]})
		}
	}
	var fetches []fetch
	for p, ws := range packs {
		sort.Slice(ws, func(i, j int) bool { return ws[i].b.offset < ws[j].b.offset })
		var cur fetch
		for _, w := range ws {
			if len(cur.blobs) > 0 {
				first, last := cur.blobs[0].b, cur.blobs[len(cur.blobs)-1].b
				if w.b.offset-(last.offset+last.length) > rangeGap || w.b.offset+w.b.length-first.offset > maxRange {
					fetches = append(fetches, cur)
					cur = fetch{}
				}
			}
			cur.pack = p
			cur.blobs = append(cur.blobs, *w)
		}
		fetches = append(fetches, cur)
	}
	if err := parallel(ctx, len(fetches), t.o.Downloads, func(ctx context.Context, i int) error {
		return t.fetch(ctx, fetches[i])
	}); err != nil {
		return err
	}
	return parallel(ctx, len(files), fileOps, func(ctx context.Context, i int) error {
		f := files[i]
		t.current.Store(f.snap)
		if err := t.finish(f); err != nil {
			t.fail(f.dest, err)
		} else {
			t.mu.Lock()
			t.res.Files++
			t.res.Bytes += f.n.Size
			t.mu.Unlock()
		}
		t.filesDone.Add(1)
		return nil
	})
}

// fetch downloads neighbouring blobs with one request and writes them out. It
// only returns an error to stop the whole restore.
func (t *restorer) fetch(ctx context.Context, f fetch) error {
	first, last := f.blobs[0].b, f.blobs[len(f.blobs)-1].b
	n := int64(last.offset+last.length) - int64(first.offset)
	data, err := t.r.be.Get(ctx, packKey(f.pack.id), int64(first.offset), n)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	t.bytesDown.Add(int64(len(data)))
	lost := err != nil && !errors.Is(err, storage.ErrNotExist) && !errors.Is(err, storage.ErrPermanent)
	if !lost {
		t.failures.Store(0)
	} else if t.failures.Add(1) >= 5 {
		// Giving up beats reporting every remaining file as broken.
		return fmt.Errorf("the storage provider stopped responding: %w", err)
	}
	for _, w := range f.blobs {
		var p []byte
		berr := err
		if err == nil {
			at := w.b.offset - first.offset
			p, berr = t.r.openBlob(f.pack.kind, w.b, data[at:at+w.b.length])
		}
		if berr != nil { // another copy may exist, in a trashed pack or by reading again
			again := berr
			if !lost {
				p, again = t.r.loadBlob(ctx, t.idx, f.pack.kind, w.b.id)
				if again != nil && isMissing(again) {
					if idx := t.refresh(ctx); idx != nil {
						p, again = t.r.loadBlob(ctx, idx, f.pack.kind, w.b.id)
					}
				}
			}
			if again != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				for _, pc := range w.pieces {
					pc.f.fail(fmt.Errorf("a part of it cannot be read from the backup: %w", again))
				}
				continue
			}
		}
		for _, pc := range w.pieces {
			if _, err := pc.f.tmp.WriteAt(p, pc.off); err != nil {
				pc.f.fail(err)
			}
			t.bytesDone.Add(int64(len(p)))
		}
	}
	return nil
}

// lookHarder adds packs to the index that no index object lists. It returns true
// at most once, if that might have helped.
func (t *restorer) lookHarder(ctx context.Context) bool {
	if t.looked {
		return false
	}
	t.looked = true
	return t.r.lookHarder(ctx, t.idx)
}

// refresh reads the index once more, in case another computer pruned meanwhile.
func (t *restorer) refresh(ctx context.Context) *index {
	t.again.Do(func() { t.fresh, _ = t.r.loadIndex(ctx, true) })
	return t.fresh
}

func (t *restorer) finish(f *restoreFile) error {
	if f.err != nil {
		return f.err
	}
	name := f.tmp.Name()
	// Also for a new file: after a power cut it could be there with its name and
	// size but without its contents, and running the restore again would skip it.
	err := f.tmp.Sync()
	if cerr := f.tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	metaErr := applyMeta(name, f.n)
	if err := t.replace(name, f.dest); err != nil {
		return err
	}
	f.tmp = nil
	if metaErr != nil { // the contents matter more
		t.fail(f.dest, fmt.Errorf("it was restored, but without its original times or permissions: %w", metaErr))
	}
	return nil
}
