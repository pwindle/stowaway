package repo

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"stowaway/internal/crypto"
	"stowaway/internal/storage"
)

const maxRecordedErrors = 1000

// source is a node of the virtual tree above the backed-up folders: backing up
// C:\Users\me and D:\Photos gives /C/Users/me and /D/Photos.
type source struct {
	children map[string]*source
	native   string // set on the folders the user chose
}

func planSources(paths []string) (*source, []string, error) {
	if len(paths) == 0 {
		return nil, nil, errors.New("no folders to back up")
	}
	root := &source{}
	var clean []string
	for _, p := range paths {
		if !filepath.IsAbs(p) {
			return nil, nil, fmt.Errorf("%q is not an absolute path", p)
		}
		p = filepath.Clean(p)
		snap, err := SnapshotPath(p)
		if err != nil {
			return nil, nil, err
		}
		cur, covered := root, root.native != ""
		for _, seg := range splitPath(snap) {
			if cur.children == nil {
				cur.children = map[string]*source{}
			}
			next := cur.children[seg]
			if next == nil && runtime.GOOS == "windows" {
				for k, c := range cur.children {
					if samePath(k, seg) {
						next = c
					}
				}
			}
			if next == nil {
				next = &source{}
				cur.children[seg] = next
			}
			cur = next
			covered = covered || cur.native != ""
		}
		if covered {
			continue // inside, or equal to, another source
		}
		cur.native, cur.children = p, nil
	}
	var collect func(s *source)
	collect = func(s *source) {
		if s.native != "" {
			clean = append(clean, s.native)
		}
		for _, c := range s.children {
			collect(c)
		}
	}
	collect(root)
	sort.Strings(clean)
	return root, clean, nil
}

// result is a directory entry that may still be in the making. A nil node
// means that the entry is left out.
type result chan *node

func ready(n *node) result {
	c := make(result, 1)
	c <- n
	return c
}

type fileJob struct {
	native, snap string
	e            *fsEntry
	parent       *node
	src          *origin
	unchanged    bool // according to the listing, which can be out of date
	out          result
}

// origin is a source as it was when the backup began.
type origin struct {
	path   string // as the user gave it
	native string // where that leads to, if it is a link
	fi     os.FileInfo
	lost   atomic.Bool

	since, until         int64 // files last changed between these are read again, see unchanged
	files, fresh, edited atomic.Int64
}

func (o *origin) open(native string) {
	o.native = native
	if fi, err := os.Stat(native); err == nil {
		o.fi = fi
		os.SameFile(fi, fi) // makes Windows look up the file's identity now, not later
	}
}

// gone reports whether the source itself has disappeared or been replaced, as
// when a drive is unplugged. Then a missing file does not mean it was deleted.
func (o *origin) gone() bool {
	if !o.lost.Load() {
		fi, err := os.Stat(o.native)
		if err != nil || o.fi == nil || !os.SameFile(o.fi, fi) {
			o.lost.Store(true)
		}
	}
	return o.lost.Load()
}

var errParent = errors.New("the previous backup is partly unreadable, so more files than usual will be read again")

var errSourceGone = errors.New("the drive or folder disappeared during the backup")

type archiver struct {
	r    *Repo
	idx  *index
	s    *saver
	ctx  context.Context
	o    BackupOptions
	ex   *excluder
	jobs chan fileJob
	cpu  chan struct{} // bounds chunks held in memory
	dirs chan struct{} // bounds directories waiting for their files

	inTrash sync.Map // pack ID -> whether it is still stored, see held

	files, dirCount, bytes                atomic.Int64
	fNew, fChanged, fUnchanged, fExcluded atomic.Int64
	filesDone, bytesDone, errCount        atomic.Int64
	totalFiles, totalBytes                atomic.Int64
	current                               atomic.Value
	errMu                                 sync.Mutex
	errs                                  []FileError
	parentWarned                          sync.Once

	personal, personalNew, personalChanged atomic.Int64
	silentCount                            atomic.Int64
	silent                                 []string // guarded by errMu

	past    []Snapshot // earlier ones of this computer, newest first
	parent  *Snapshot  // the newest one that a source was compared with
	origins []*origin

	src        *origin        // the source being walked; only for the walking goroutine
	assembling sync.WaitGroup // directories waiting for their contents
}

func (a *archiver) skip(path, reason string) {
	a.fExcluded.Add(1)
	if a.o.OnSkip != nil {
		a.o.OnSkip(path, reason)
	}
}

// fail records a problem with one path and returns what to store for it: the
// version from the previous backup if there is one, so that a file that happens
// to be locked today does not drop out of the backup.
func (a *archiver) fail(path string, err error, parent *node, typ string) *node {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		err = pe.Err
	}
	var keep *node
	if parent != nil && parent.Type == typ && (typ == TypeFile && a.held(parent.Content...) ||
		typ == TypeDir && a.held(parent.Subtree)) {
		c := *parent
		c.Stale = true
		keep = &c
	}
	a.errCount.Add(1)
	a.errMu.Lock()
	if len(a.errs) < maxRecordedErrors {
		a.errs = append(a.errs, FileError{Path: path, Error: err.Error(), Stale: keep != nil})
	}
	a.errMu.Unlock()
	if a.o.OnError != nil {
		a.o.OnError(path, err)
	}
	return keep
}

// held reports whether data that an earlier backup needs is stored. It can be in
// the trash, if that backup was deleted and brought back since: the next prune
// takes everything out of there that a snapshot needs, and until then keeps it.
func (a *archiver) held(ids ...crypto.ID) bool {
	for _, id := range ids {
		if !a.idx.hasLive(id) && !slices.ContainsFunc(a.idx.find(id), a.trashStored) {
			return false
		}
	}
	return true
}

func (a *archiver) trashStored(ref blobRef) bool {
	if ref.pack.trashed < 0 {
		return false // damaged
	}
	ok, known := a.inTrash.Load(ref.pack.id)
	if !known {
		info, err := a.r.be.Stat(a.ctx, packKey(ref.pack.id))
		if err != nil && !errors.Is(err, storage.ErrNotExist) {
			return false // unknown, so ask again next time
		}
		ok = err == nil && info.Size == int64(ref.pack.size)
		a.inTrash.Store(ref.pack.id, ok)
	}
	return ok.(bool)
}

// missed deals with an entry that was listed but could not be opened. If it was
// deleted since, it is left out. Anything else is a failure.
func (a *archiver) missed(src *origin, path string, err error, parent *node, typ string) *node {
	if errors.Is(err, fs.ErrNotExist) {
		if !src.gone() {
			return nil
		}
		err = errSourceGone
	}
	return a.fail(path, err, parent, typ)
}

func (a *archiver) count(src *origin, n *node) {
	switch {
	case n == nil:
	case n.Type == TypeDir:
		a.dirCount.Add(1)
		if n.Stale { // kept from an earlier backup with everything in it
			err := a.r.walkTree(a.ctx, a.idx, n.Subtree, "/", func(_ string, k *node) (bool, error) {
				if k.Type == TypeDir {
					a.dirCount.Add(1)
				} else {
					a.count(src, k)
				}
				return true, nil
			})
			if err != nil && a.ctx.Err() == nil {
				a.r.warn("counting the files kept from an earlier backup: %v", err)
			}
		}
	default:
		a.files.Add(1)
		a.bytes.Add(n.Size)
		src.files.Add(1)
		if n.Type == TypeFile && isPersonal(n.name()) {
			a.personal.Add(1)
		}
	}
}

// compared counts what became of a file that was read.
func (a *archiver) compared(j *fileJob, n *node) {
	mine := isPersonal(j.e.name)
	switch p := j.parent; {
	case p == nil || p.Type != TypeFile:
		a.fNew.Add(1)
		j.src.fresh.Add(1)
		if mine {
			a.personalNew.Add(1)
		}
	case slices.Equal(n.Content, p.Content):
		a.fUnchanged.Add(1)
	default:
		a.fChanged.Add(1)
		j.src.edited.Add(1)
		if !mine {
			return
		}
		a.personalChanged.Add(1)
		// Other files may be open for months, and Windows dates a change only when
		// the file is closed. A photo that changed by itself is on a failing disk.
		if !p.Stale && p.CTime != (stamp{}) && n.CTime == p.CTime && n.MTime == p.MTime && n.Size == p.Size &&
			n.Inode == p.Inode && !j.src.recent(p.MTime) && !j.src.recent(p.CTime) {
			a.silentCount.Add(1)
			a.errMu.Lock()
			defer a.errMu.Unlock()
			if len(a.silent) < maxRecordedErrors {
				a.silent = append(a.silent, j.native)
			}
		}
	}
}

// parentTree loads the previous listing of a directory, if there is one.
func (a *archiver) parentTree(n *node) *tree {
	if n == nil || n.Type != TypeDir || a.ctx.Err() != nil {
		return nil
	}
	t, err := a.r.loadTree(a.ctx, a.idx, n.Subtree)
	if err != nil {
		if a.ctx.Err() == nil {
			a.parentWarned.Do(func() { a.r.warn("%v: %v", errParent, err) })
		}
		return nil
	}
	return t
}

// virtual stores the folders above the sources, which hold nothing else.
func (a *archiver) virtual(s *source, name, snap string) (*node, error) {
	n := &node{Type: TypeDir, Mode: 0o755}
	n.setName(name)
	names := make([]string, 0, len(s.children))
	for k := range s.children {
		names = append(names, k)
	}
	sort.Strings(names)
	var kids []*node
	for _, k := range names {
		c := s.children[k]
		p := snap + "/" + k
		var kid *node
		if c.native == "" {
			var err error
			if kid, err = a.virtual(c, k, p); err != nil {
				return nil, err
			}
		} else {
			kid = a.root(c.native, k, p)
		}
		if kid != nil {
			kids = append(kids, kid)
		}
	}
	id, err := a.s.saveTree(kids)
	n.Subtree = id
	a.dirCount.Add(1)
	return n, err
}

// root stores one source folder or file. Unlike deeper entries, a missing one
// is reported: an unplugged drive must not look like deleted files.
func (a *archiver) root(native, name, snap string) *node {
	src := &origin{path: native}
	a.src, a.origins = src, append(a.origins, src)
	parent := a.previous(src, snap)
	fail := func(err error) *node {
		typ := TypeDir
		if parent != nil {
			typ = parent.Type
		}
		n := a.fail(native, err, parent, typ)
		if n != nil {
			n.setName(name)
		}
		a.count(src, n)
		return n
	}
	// The user chose this path, so follow it if it is a link: a home folder on
	// another drive is common.
	e, err := statEntry(native, true)
	if err != nil {
		return fail(err)
	}
	if e.typ != TypeDir && e.typ != TypeFile {
		return fail(errors.New("it is neither a file nor a folder"))
	}
	if l, err := statEntry(native, false); err == nil && l.typ == TypeSymlink {
		if real, err := filepath.EvalSymlinks(native); err == nil {
			native = real
		}
	}
	e.name = name // the root of a drive has none
	src.open(native)
	return <-a.entry(native, snap, e, parent, scope{})
}

// previous finds a source in the newest earlier backup that covered it, which
// need not have had the same list of sources.
func (a *archiver) previous(src *origin, snap string) *node {
	try := func(s *Snapshot) *node {
		n, err := a.r.lookupIn(a.ctx, a.idx, s, snap)
		if err != nil {
			if !errors.Is(err, ErrNotFound) && a.ctx.Err() == nil {
				a.parentWarned.Do(func() { a.r.warn("%v: %v", errParent, err) })
			}
			return nil
		}
		src.since = s.Time.Unix() - 3
		src.until = s.Time.Add(s.Stats.Duration + time.Hour).Unix()
		if a.parent == nil || s.Time.After(a.parent.Time) {
			a.parent = s
		}
		return n
	}
	for i := range a.past {
		if a.ctx.Err() == nil && covers(a.past[i].Sources, snap) {
			if n := try(&a.past[i]); n != nil {
				return n
			}
		}
	}
	for i := range a.past[:min(len(a.past), 20)] { // perhaps it had a part of it
		if n := try(&a.past[i]); n != nil {
			return n
		}
	}
	return nil
}

// covers reports whether one of the sources is, or contains, the snapshot path.
func covers(sources []string, snap string) bool {
	fold := func(s string) string { return s }
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		fold = foldCase
	}
	return slices.ContainsFunc(sources, func(s string) bool {
		p, err := SnapshotPath(s)
		return err == nil && strings.HasPrefix(fold(snap)+"/", strings.TrimSuffix(fold(p), "/")+"/")
	})
}

// entry stores one file, directory, or link. It runs on the single walking
// goroutine; the work happens elsewhere. in says what is known if it is a folder.
func (a *archiver) entry(native, snap string, e *fsEntry, parent *node, in scope) result {
	if e.err != nil {
		n := a.missed(a.src, native, e.err, parent, e.typ)
		a.count(a.src, n)
		return ready(n)
	}
	switch e.typ {
	case TypeDir:
		return a.dir(native, snap, e, parent, in)
	case TypeSymlink:
		n := e.node()
		t, err := os.Readlink(native)
		if err != nil {
			n = a.missed(a.src, native, err, parent, TypeSymlink)
		} else {
			n.setTarget(t)
		}
		a.count(a.src, n)
		return ready(n)
	case TypeFile:
		same := a.unchanged(a.src, parent, e)
		if same && (e.cloud || !listingsLag) {
			return ready(a.reuse(a.src, e, parent))
		}
		if e.cloud && !a.o.IncludeCloudFiles {
			if parent != nil && parent.Type == TypeFile && a.held(parent.Content...) {
				if a.o.OnSkip != nil {
					a.o.OnSkip(native, "changed, but is stored online only now; the version from the last backup is kept")
				}
				n := *parent
				n.Stale = true
				a.count(a.src, &n)
				return ready(&n)
			}
			a.skip(native, "is stored online only and not on this computer")
			return ready(nil)
		}
		j := fileJob{native, snap, e, parent, a.src, same, make(result, 1)}
		select {
		case a.jobs <- j:
		case <-a.ctx.Done():
			j.out <- nil
		}
		return j.out
	}
	n := e.node() // a device, socket, or pipe: remembered, but has no content
	a.count(a.src, n)
	return ready(n)
}

// reuse stores a file that is the same as in the previous backup.
func (a *archiver) reuse(src *origin, e *fsEntry, parent *node) *node {
	n := e.node()
	n.Content = parent.Content
	a.fUnchanged.Add(1)
	a.filesDone.Add(1)
	a.bytesDone.Add(n.Size)
	a.count(src, n)
	return n
}

func (a *archiver) unchanged(src *origin, p *node, e *fsEntry) bool {
	if a.o.ForceRehash && !e.cloud || p == nil || p.Type != TypeFile || p.Stale || p.Size != e.size || p.MTime != toStamp(e.mtime) {
		return false
	}
	if !e.cloud { // "free up space" changes a file's metadata but not its content
		if c := toStamp(e.ctime); c != (stamp{}) && p.CTime != (stamp{}) {
			if c != p.CTime {
				return false
			}
		} else if isContainer(e.name) {
			return false // some of them hide changes, and FAT would not tell
		}
		if e.inode != 0 && p.Inode != 0 && e.inode != p.Inode {
			return false
		}
		// Clocks tick coarsely, on FAT every two seconds. A file written during
		// or just before the last backup may have changed again within the tick.
		if src.recent(p.MTime) || src.recent(p.CTime) {
			return false
		}
	}
	// If a pack was lost or damaged, its files are read and stored again here.
	return a.held(p.Content...)
}

// recent reports whether a time is around that of the previous backup. Times in
// the far future do not count, or such files would be read every time.
func (o *origin) recent(t stamp) bool { return t[0] >= o.since && t[0] <= o.until }

func (a *archiver) dir(native, snap string, e *fsEntry, parent *node, in scope) result {
	sift := in.sift
	entries, err := readDir(native)
	if err != nil {
		if sift != nil && parent == nil {
			return ready(nil) // it is excluded, and nothing is known to be worth keeping
		}
		n := a.missed(a.src, native, err, parent, TypeDir)
		if n == nil && errors.Is(err, fs.ErrNotExist) {
			return ready(nil)
		} else if n == nil {
			n = e.node()
			if n.Subtree, err = a.s.saveTree(nil); err != nil {
				return ready(nil)
			}
		}
		a.count(a.src, n)
		return ready(n)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].name < entries[j].name })
	pt, names := a.parentTree(parent), a.ex.look(in.up, entries)
	kids := make([]result, 0, len(entries))
	for _, c := range entries {
		if a.ctx.Err() != nil {
			return ready(nil)
		}
		cn, cs := filepath.Join(native, c.name), snap+"/"+c.name
		why, search := a.ex.decide(sift, names, cn, cs, c.name, c.typ == TypeDir)
		if why != "" {
			if sift == nil { // or else the folder was counted
				a.skip(cn, why)
			}
			continue
		}
		if search != nil && sift == nil {
			a.skip(cn, "matches an exclude pattern, but what is worth keeping in it is backed up")
		}
		kids = append(kids, a.entry(cn, cs, c, pt.find(c.name), scope{search, names}))
	}
	n := e.node()
	if fresh, err := statEntry(native, true); err == nil && fresh.typ == TypeDir {
		n.MTime = toStamp(fresh.mtime) // NTFS updates the parent's copy of this late
	}
	if sift == nil {
		a.count(a.src, n)
	}
	// Every directory waiting here only waits for file workers and for
	// directories that already hold a slot, so this cannot deadlock.
	select {
	case a.dirs <- struct{}{}:
	case <-a.ctx.Done():
		return ready(nil)
	}
	out := make(result, 1)
	a.assembling.Add(1)
	go func() {
		defer func() { <-a.dirs; a.assembling.Done() }()
		nodes := make([]*node, 0, len(kids))
		for _, k := range kids {
			if kn := <-k; kn != nil {
				nodes = append(nodes, kn)
			}
		}
		if sift != nil {
			if len(nodes) == 0 {
				out <- nil // nothing worth keeping
				return
			}
			a.dirCount.Add(1)
		}
		id, err := a.s.saveTree(nodes)
		if err != nil {
			out <- nil // the run has failed; the saver holds the reason
			return
		}
		n.Subtree = id
		out <- n
	}()
	return out
}

func (a *archiver) fileWorker() {
	for j := range a.jobs {
		if a.ctx.Err() != nil {
			j.out <- nil
			continue
		}
		a.current.Store(j.native)
		if j.unchanged {
			if e, err := statEntry(j.native, false); err == nil && e.typ == TypeFile {
				e.name, e.inode = j.e.name, j.e.inode
				if j.e = e; a.unchanged(j.src, j.parent, e) {
					j.out <- a.reuse(j.src, e, j.parent)
					continue
				}
			}
		}
		n, err := a.storeFile(j)
		if err != nil && a.ctx.Err() == nil {
			n = a.missed(j.src, j.native, err, j.parent, TypeFile)
		} else if err == nil {
			a.compared(&j, n)
		}
		a.filesDone.Add(1)
		a.count(j.src, n)
		j.out <- n
	}
}

// storeFile reads a file. If it changes meanwhile, what was read may mix two
// versions, so it tries again. A file that never rests is stored as it was
// read, and because it is described as it was before, the next backup reads it
// again.
func (a *archiver) storeFile(j fileJob) (*node, error) {
	for attempt := 1; ; attempt++ {
		n, settled, err := a.readFile(j)
		if err != nil || settled || attempt == 3 || n.Size > 256<<20 {
			return n, err
		}
		a.bytesDone.Add(-n.Size)
	}
}

var (
	testHookRead func(path string)       // runs after a file was read
	testHookOpen func(path string) error // runs before a file is opened
)

func (a *archiver) readFile(j fileJob) (n *node, settled bool, err error) {
	if testHookOpen != nil {
		if err := testHookOpen(j.native); err != nil {
			return nil, false, err
		}
	}
	f, err := openForRead(j.native)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	e, err := describe(f)
	if err != nil {
		return nil, false, err
	}
	if e.typ != TypeFile {
		return nil, false, errors.New("it is no longer a regular file")
	}
	e.name = j.e.name
	if e.inode == 0 {
		e.inode = j.e.inode
	}
	n = e.node()

	type chunkRef struct{ id crypto.ID }
	var refs []*chunkRef
	var wg sync.WaitGroup
	size := int64(0)
	// Stop at the current end, or a growing log file would never finish.
	c := a.r.chunks.reader(io.LimitReader(f, e.size))
	for err == nil {
		select {
		case a.cpu <- struct{}{}:
		case <-a.ctx.Done():
			wg.Wait()
			return nil, false, a.ctx.Err()
		}
		var chunk []byte
		if chunk, err = c.next(); err != nil {
			<-a.cpu
			break
		}
		ref := &chunkRef{}
		refs = append(refs, ref)
		size += int64(len(chunk))
		wg.Add(1)
		go func() {
			defer func() { <-a.cpu; wg.Done() }()
			ref.id, _ = a.s.save(crypto.Data, chunk) // an error here has cancelled a.ctx
			a.bytesDone.Add(int64(len(chunk)))
		}()
	}
	wg.Wait()
	if err != io.EOF {
		return nil, false, err
	}
	if testHookRead != nil {
		testHookRead(j.native)
	}
	n.Size = size
	n.Content = make([]crypto.ID, len(refs))
	for i, r := range refs {
		n.Content[i] = r.id
	}
	after, err := describe(f)
	settled = err == nil && size == e.size && after.size == e.size && after.mtime.Equal(e.mtime) && after.ctime.Equal(e.ctime)
	return n, settled, a.ctx.Err()
}

func (a *archiver) progress() Progress {
	p := Progress{Phase: "backing up", FilesDone: a.filesDone.Load(), BytesDone: a.bytesDone.Load(),
		BytesUploaded: a.s.bytesUp.Load(), Errors: a.errCount.Load()}
	if t := a.totalFiles.Load(); t > 0 {
		p.FilesTotal, p.BytesTotal = max(t, p.FilesDone), max(a.totalBytes.Load(), p.BytesDone)
	}
	p.Current, _ = a.current.Load().(string)
	return p
}

// report calls fn with get() four times a second until stop is called, which
// sends one last report.
func report(fn func(Progress), get func() Progress) (stop func()) {
	if fn == nil {
		return func() {}
	}
	done, finished := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(finished)
		t := time.NewTicker(250 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				fn(get())
			case <-done:
				fn(get())
				return
			}
		}
	}()
	return func() { close(done); <-finished }
}

// Backup stores a new snapshot. If some files could not be read, the snapshot
// is still written and Partial() is true; err is only set if no snapshot was written.
func (r *Repo) Backup(ctx context.Context, o BackupOptions) (*Snapshot, error) {
	start := r.now()
	root, sources, err := planSources(o.Sources)
	if err != nil {
		return nil, err
	}
	ex, err := newExcluder(o)
	if err != nil {
		return nil, err
	}
	if r.cache != nil {
		ex.self = append(ex.self, filepath.Clean(r.cache.root))
	}
	found := false
	for _, s := range sources {
		if _, err := os.Stat(s); err == nil {
			found = true
		}
	}
	if !found {
		return nil, fmt.Errorf("none of the folders to back up exists right now (%s); is a drive disconnected?", sources[0])
	}
	if o.Host == "" {
		o.Host, _ = os.Hostname()
	}
	var held *heldLock
	if !o.DryRun {
		if ctx, held, err = r.lock(ctx, lockShared); err != nil {
			return nil, err
		}
		defer held.release()
	}
	idx, err := r.loadIndex(ctx, true)
	if err != nil {
		return nil, err
	}
	if !o.DryRun {
		if err := r.checkPresence(ctx, idx); err != nil {
			return nil, err
		}
	}
	if !o.DryRun {
		r.resume(ctx, idx)
		r.cache.put(".", unfinished, nil)
	}
	past, newest, err := r.pastOf(ctx, o.Host)
	if err != nil {
		return nil, err
	}
	taken := r.backupTime(newest)

	s := r.newSaver(ctx, idx, o.Uploads, o.DryRun, false)
	if !o.DryRun {
		s.listings = map[crypto.ID]*dirNames{}
	}
	cpus := min(runtime.GOMAXPROCS(0), 16)
	readers := o.Readers
	if readers <= 0 {
		readers = max(2, min(cpus, 8))
	}
	a := &archiver{r: r, idx: idx, s: s, ctx: s.ctx, o: o, ex: ex,
		jobs: make(chan fileJob, 2*readers), cpu: make(chan struct{}, cpus+2), dirs: make(chan struct{}, 4096), past: past}
	if len(past) > 0 {
		a.totalFiles.Store(past[0].Stats.Files)
		a.totalBytes.Store(past[0].Stats.Bytes)
	} else if o.Progress != nil {
		go func() {
			if t, err := Scan(s.ctx, BackupOptions{Sources: sources, Excludes: o.Excludes,
				NoDefaultExcludes: o.NoDefaultExcludes, IncludeCloudFiles: o.IncludeCloudFiles}); err == nil {
				a.totalBytes.Store(t.Bytes)
				a.totalFiles.Store(t.Files)
			}
		}()
	}
	stop := report(o.Progress, a.progress)
	var workers sync.WaitGroup
	for range readers {
		workers.Add(1)
		go func() { defer workers.Done(); a.fileWorker() }()
	}
	var top *node
	if root.native != "" { // all of "/"
		if top = a.root(root.native, "", ""); top == nil && s.ctx.Err() == nil {
			err = fmt.Errorf("%s cannot be read", root.native)
		}
	} else {
		top, err = a.virtual(root, "", "")
	}
	close(a.jobs)
	workers.Wait()
	a.assembling.Wait() // after a failure, some may still be storing listings
	if ferr := s.finish(); ferr != nil {
		err = ferr
	}
	stop()
	if err != nil {
		return nil, err
	}
	if !o.DryRun { // all that was uploaded is in the index
		r.cache.remove(".", unfinished)
	}

	parentID := ""
	if a.parent != nil {
		parentID = a.parent.ID
	}
	var perSource []SourceStat
	for _, o := range a.origins {
		perSource = append(perSource, SourceStat{Path: o.path, Files: o.files.Load(), New: o.fresh.Load(), Changed: o.edited.Load()})
	}
	snap := &Snapshot{Time: taken.UTC(), Host: o.Host, OS: runtime.GOOS, Sources: sources, Excludes: o.Excludes,
		Tags: o.Tags, Tree: top.Subtree, Parent: parentID, Errors: a.errs, Silent: a.silent, Version: Version,
		Stats: SnapshotStats{Files: a.files.Load(), Dirs: a.dirCount.Load(), Bytes: a.bytes.Load(),
			FilesNew: a.fNew.Load(), FilesChanged: a.fChanged.Load(), FilesUnchanged: a.fUnchanged.Load(),
			Excluded: a.fExcluded.Load(), Errors: a.errCount.Load(), BytesNew: s.bytesNew.Load(),
			BytesUploaded: s.bytesUp.Load(), Duration: r.now().Sub(start),
			Personal: a.personal.Load(), PersonalNew: a.personalNew.Load(), PersonalChanged: a.personalChanged.Load(),
			Silent: a.silentCount.Load(), Sources: perSource}}
	if u, err := user.Current(); err == nil {
		snap.User = u.Username
	}
	if o.DryRun {
		return snap, nil
	}
	if err := held.check(ctx); err != nil {
		return nil, err
	}
	js, err := json.Marshal(snap)
	if err != nil {
		return nil, err
	}
	if snap.ID, err = r.putMeta(ctx, "snapshot", "snapshots", js); err != nil {
		return nil, fmt.Errorf("writing the snapshot: %w", err)
	}
	r.updateMaps(ctx)
	r.updateNames(ctx, idx, snap, s.listings)
	return snap, nil
}

// pastOf returns the earlier snapshots of a computer, newest first, and the date
// of the newest one of all computers. Snapshots dated by a clock that was ahead
// are only used if there are no others.
func (r *Repo) pastOf(ctx context.Context, host string) (past []Snapshot, newest time.Time, err error) {
	snaps, err := r.Snapshots(ctx)
	if err != nil || len(snaps) == 0 {
		return nil, time.Time{}, err
	}
	now := r.now()
	for _, s := range snaps {
		if s.Host == host && s.OS == runtime.GOOS && (len(past) == 0 || !fromFuture(&s, now) || fromFuture(&past[0], now)) {
			past = append(past, s)
		}
	}
	return past, snaps[0].Time, nil
}

// unfinished is a file in the cache that is there while a backup runs. If one
// finds it at its start, the last one on this computer was killed.
const unfinished = "unfinished"

// resume lets this backup build on what the last one uploaded before it was
// killed: packs that arrived, but that it did not get to list in the index.
// Without it they would only be sent again, so a failure here is no problem.
func (r *Repo) resume(ctx context.Context, idx *index) {
	if _, ok := r.cache.get(".", unfinished); !ok {
		return
	}
	have, err := r.listPacks(ctx, nil)
	if err == nil {
		_, err = r.addLoose(ctx, idx, have)
	}
	var found []*packInfo
	for _, p := range idx.all() {
		if p.loose && len(p.blobs) > 0 {
			c := *p
			c.loose = false
			found = append(found, &c)
		}
	}
	if err == nil && len(found) > 0 {
		err = r.indexPacks(ctx, idx, found)
	}
	if err != nil && ctx.Err() == nil {
		r.warn("what the interrupted backup had uploaded could not be used and may be sent again: %v", err)
	}
}

const presenceEvery = 20 * time.Hour

// checkPresence compares the index with what the provider really holds, about
// once a day. Packs that are gone or have the wrong size stop counting as
// stored, so this backup sends their contents again if the files still exist.
func (r *Repo) checkPresence(ctx context.Context, idx *index) error {
	if b, ok := r.cache.get(".", "last-listing"); ok {
		if t, err := strconv.ParseInt(string(b), 10, 64); err == nil {
			if age := r.now().Sub(time.Unix(t, 0)); age >= 0 && age < presenceEvery {
				return nil
			}
		}
	}
	have, err := r.listPacks(ctx, idx)
	if err != nil {
		return err
	}
	var bad []*packInfo
	for _, p := range idx.all() {
		if size, ok := have[p.id]; p.live() && (!ok || size != int64(p.size)) && !r.putBack(ctx, p) {
			bad = append(bad, p)
		}
	}
	if len(bad) > 0 {
		r.warn("the provider has lost or truncated %d of our objects; their contents will be uploaded again where the files still exist", len(bad))
		if err := r.quarantine(ctx, idx, bad); err != nil {
			return err
		}
	}
	r.cache.put(".", "last-listing", strconv.AppendInt(nil, r.now().Unix(), 10))
	return nil
}

// listPacks returns the size of every pack at the provider. If packs of idx are
// not in the listing, it asks for each of them, because acting on a listing that
// is wrong would condemn good data.
func (r *Repo) listPacks(ctx context.Context, idx *index) (map[crypto.ID]int64, error) {
	have := map[crypto.ID]int64{}
	err := r.be.List(ctx, "data/", func(i storage.Info) error {
		if id, ok := parsePackKey(i.Key); ok {
			have[id] = i.Size
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("listing the stored objects: %w", err)
	}
	if idx == nil {
		return have, nil
	}
	var unsure []*packInfo
	for _, p := range idx.all() {
		if size, ok := have[p.id]; !ok || size != int64(p.size) {
			unsure = append(unsure, p)
		}
	}
	var mu sync.Mutex
	err = parallel(ctx, len(unsure), 16, func(ctx context.Context, i int) error {
		id := unsure[i].id
		info, err := r.be.Stat(ctx, packKey(id))
		mu.Lock()
		defer mu.Unlock()
		if errors.Is(err, storage.ErrNotExist) {
			delete(have, id)
			return nil
		} else if err != nil {
			return fmt.Errorf("looking for %s: %w", packKey(id), err)
		}
		have[id] = info.Size
		return nil
	})
	return have, err
}

// putBack restores a pack at the provider from the local cache, which holds the
// packs with directory listings.
func (r *Repo) putBack(ctx context.Context, p *packInfo) bool {
	if p.kind != crypto.Tree {
		return false
	}
	b, ok := r.cache.get("packs", p.id.String())
	return ok && crypto.ID(sha256.Sum256(b)) == p.id && r.be.Put(ctx, packKey(p.id), b) == nil
}

// quarantine marks packs as damaged. New backups no longer rely on them, reads
// still try them, and prune drops them once nothing needs them.
func (r *Repo) quarantine(ctx context.Context, idx *index, packs []*packInfo) error {
	now := r.now().Unix()
	marked := make([]*packInfo, len(packs))
	for i, p := range packs {
		c := *p
		c.trashed = -now // negative: damaged, never put back into use
		marked[i] = &c
	}
	name, err := r.putMeta(ctx, "trash", "trash", encodePacks(marked))
	if err != nil {
		return err
	}
	r.idxMu.Lock()
	defer r.idxMu.Unlock()
	if r.idx == idx {
		r.trFiles[name] = marked
	}
	for _, p := range marked {
		idx.add(p)
	}
	return nil
}

// SourceStats is the result of a scan without a repository.
type SourceStats struct {
	Files     int64 `json:"files"`
	Dirs      int64 `json:"dirs"`
	Bytes     int64 `json:"bytes"`
	Excluded  int64 `json:"excluded"`
	CloudOnly int64 `json:"cloud_only"`
	Errors    int64 `json:"errors"`
}

// Scan measures what Backup would read. It needs no repository.
func Scan(ctx context.Context, o BackupOptions) (*SourceStats, error) {
	_, sources, err := planSources(o.Sources)
	if err != nil {
		return nil, err
	}
	ex, err := newExcluder(o)
	if err != nil {
		return nil, err
	}
	var st SourceStats
	var mu sync.Mutex
	cur := ""
	stop := report(o.Progress, func() Progress {
		mu.Lock()
		defer mu.Unlock()
		return Progress{Phase: "scanning", FilesDone: st.Files, BytesDone: st.Bytes, Current: cur, Errors: st.Errors}
	})
	defer stop()
	visit := func(e *fsEntry) {
		switch {
		case e.err != nil:
			st.Errors++
		case e.typ == TypeDir:
			st.Dirs++
		case e.typ == TypeFile && e.cloud && !o.IncludeCloudFiles:
			st.CloudOnly++
		default:
			st.Files++
			if e.typ == TypeFile {
				st.Bytes += e.size
			}
		}
	}
	var walk func(native, snap string, in scope) error
	walk = func(native, snap string, in scope) error {
		sift := in.sift
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := readDir(native)
		mu.Lock()
		cur = native
		if err != nil {
			st.Errors++
			mu.Unlock()
			if o.OnError != nil {
				o.OnError(native, err)
			}
			return nil
		}
		mu.Unlock()
		names := ex.look(in.up, entries)
		for _, e := range entries {
			cn, cs := filepath.Join(native, e.name), snap+"/"+e.name
			why, search := ex.decide(sift, names, cn, cs, e.name, e.typ == TypeDir)
			mu.Lock()
			if why == "" && search == nil {
				visit(e)
			} else if sift == nil {
				st.Excluded++
			}
			mu.Unlock()
			if why != "" && sift == nil && o.OnSkip != nil {
				o.OnSkip(cn, why)
			}
			if why == "" && e.typ == TypeDir && e.err == nil {
				if err := walk(cn, cs, scope{search, names}); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for _, s := range sources {
		snap, err := SnapshotPath(s)
		if err != nil {
			return nil, err
		}
		e, err := statEntry(s, true)
		if err != nil {
			mu.Lock()
			st.Errors++
			mu.Unlock()
			if o.OnError != nil {
				o.OnError(s, err)
			}
			continue
		}
		mu.Lock()
		visit(e)
		mu.Unlock()
		if e.typ == TypeDir {
			if err := walk(s, snap, scope{}); err != nil {
				return nil, err
			}
		}
	}
	mu.Lock()
	defer mu.Unlock()
	out := st
	return &out, nil
}
