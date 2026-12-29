package repo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klauspost/compress/zstd"

	"stowaway/internal/crypto"
	"stowaway/internal/storage"
)

// A sealed blob's plaintext starts with one byte that says how the rest is stored.
const (
	codecRaw  = 0
	codecZstd = 1
)

var (
	zenc, _ = zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithWindowSize(8<<20))
	zdec, _ = zstd.NewReader(nil, zstd.WithDecoderMaxMemory(128<<20))
)

func encodeBlob(p []byte) []byte {
	out := make([]byte, 1, len(p)/2+64)
	out[0] = codecZstd
	out = zenc.EncodeAll(p, out)
	if len(out) >= len(p)-len(p)/64 { // saves under 2%: not worth decompressing later
		out = append(append(out[:0], codecRaw), p...)
	}
	return out
}

func decodeBlob(b []byte, raw uint32) ([]byte, error) {
	if len(b) == 0 {
		return nil, errors.New("empty blob")
	}
	var out []byte
	var err error
	switch b[0] {
	case codecRaw:
		out = b[1:]
	case codecZstd:
		out, err = zdec.DecodeAll(b[1:], make([]byte, 0, min(raw, 64<<20)))
	default:
		return nil, fmt.Errorf("unknown compression %d; update Stowaway", b[0])
	}
	if err == nil && len(out) != int(raw) {
		err = fmt.Errorf("blob has %d bytes instead of %d", len(out), raw)
	}
	return out, err
}

// openBlob authenticates, decompresses, and verifies one sealed blob.
func (r *Repo) openBlob(kind crypto.Kind, b packBlob, sealed []byte) ([]byte, error) {
	p, err := r.keys.OpenBlob(kind, b.id, sealed)
	if err != nil {
		return nil, err
	}
	if p, err = decodeBlob(p, b.raw); err != nil {
		return nil, err
	}
	// The seal already proves who wrote it. This proves they wrote what they
	// read, and catches memory errors on the machine that made the backup.
	if r.keys.BlobID(kind, p) != b.id {
		return nil, errors.New("content does not match its ID")
	}
	return p, nil
}

// ---- writing ----

// saver deduplicates, seals, packs, and uploads blobs for one operation.
type saver struct {
	r       *Repo
	idx     *index
	ctx     context.Context
	cancel  context.CancelCauseFunc
	dry     bool
	force   bool // store blobs even if a live pack has them (repacking)
	packs   chan *packBuilder
	workers sync.WaitGroup

	mu        sync.Mutex
	open      map[crypto.Kind]*packBuilder
	pending   map[crypto.ID]struct{} // blobs of this run
	unindexed []*packInfo            // uploaded, but in no index object yet
	lastIndex time.Time
	listings  map[crypto.ID]*dirNames // if not nil, the names in every folder that was saved

	bytesNew, bytesUp atomic.Int64
}

// What an interrupted backup uploaded after its last index object has to be
// looked for, see resume, so write one at least this often.
const (
	indexEveryPacks = 32
	indexEvery      = 3 * time.Minute
	smallIndex      = 256 // packs; prune merges index objects smaller than this
)

func (r *Repo) newSaver(ctx context.Context, idx *index, uploads int, dry, force bool) *saver {
	if uploads <= 0 {
		uploads = 4
	}
	s := &saver{r: r, idx: idx, dry: dry, force: force, packs: make(chan *packBuilder), lastIndex: time.Now(),
		open: map[crypto.Kind]*packBuilder{}, pending: map[crypto.ID]struct{}{}}
	s.ctx, s.cancel = context.WithCancelCause(ctx)
	for range uploads {
		s.workers.Add(1)
		go func() {
			defer s.workers.Done()
			for p := range s.packs {
				if s.ctx.Err() != nil {
					continue // keep draining so that nobody blocks
				}
				if err := s.upload(p); err != nil {
					s.cancel(err)
				}
			}
		}()
	}
	return s
}

func (s *saver) packTarget(kind crypto.Kind) int {
	if kind == crypto.Tree { // cached locally as a whole, so keep them small
		return max(s.r.cfg.PackSize/4, minPackSetting)
	}
	return s.r.cfg.PackSize
}

// save stores a blob unless the repository already has it. It returns before
// the upload finishes; finish reports upload errors.
func (s *saver) save(kind crypto.Kind, p []byte) (crypto.ID, error) {
	id := s.r.keys.BlobID(kind, p)
	return id, s.saveAs(kind, id, p)
}

func (s *saver) saveAs(kind crypto.Kind, id crypto.ID, p []byte) error {
	if !s.force && s.idx.hasLive(id) {
		return nil
	}
	s.mu.Lock()
	_, dup := s.pending[id]
	s.pending[id] = struct{}{}
	s.mu.Unlock()
	if dup {
		return nil
	}
	sealed := s.r.keys.SealBlob(nil, kind, id, encodeBlob(p))
	s.bytesNew.Add(int64(len(p)))
	if s.dry {
		s.bytesUp.Add(int64(len(sealed)))
		return nil
	}
	s.mu.Lock()
	b := s.open[kind]
	if b == nil {
		b = &packBuilder{kind: kind}
		s.open[kind] = b
	}
	b.add(id, sealed, len(p))
	full := len(b.buf) >= s.packTarget(kind)
	if full {
		delete(s.open, kind)
	}
	s.mu.Unlock()
	if full {
		return s.send(b)
	}
	return nil
}

func (s *saver) send(b *packBuilder) error {
	select {
	case s.packs <- b:
		return nil
	case <-s.ctx.Done():
		return context.Cause(s.ctx)
	}
}

func (s *saver) upload(b *packBuilder) error {
	info := b.finish(s.r.keys, s.r.now().Unix())
	if err := s.r.be.Put(s.ctx, packKey(info.id), b.buf); err != nil {
		return fmt.Errorf("uploading: %w", err)
	}
	s.bytesUp.Add(int64(len(b.buf)))
	if b.kind == crypto.Tree {
		s.r.cache.put("packs", info.id.String(), b.buf)
	}
	s.mu.Lock()
	s.unindexed = append(s.unindexed, info)
	due := len(s.unindexed) >= indexEveryPacks || time.Since(s.lastIndex) > indexEvery
	s.mu.Unlock()
	if due {
		return s.writeIndex(s.ctx)
	}
	return nil
}

// writeIndex makes the uploaded packs findable. Only then do they count as live.
func (s *saver) writeIndex(ctx context.Context) error {
	s.mu.Lock()
	packs := s.unindexed
	s.unindexed, s.lastIndex = nil, time.Now()
	s.mu.Unlock()
	if len(packs) == 0 {
		return nil
	}
	if err := s.r.indexPacks(ctx, s.idx, packs); err != nil {
		s.mu.Lock()
		s.unindexed = append(packs, s.unindexed...)
		s.mu.Unlock()
		return err
	}
	return nil
}

// indexPacks writes an index object that lists packs, and adds them to idx.
func (r *Repo) indexPacks(ctx context.Context, idx *index, packs []*packInfo) error {
	name, err := r.putMeta(ctx, "index", "index", encodePacks(packs))
	if err != nil {
		return fmt.Errorf("writing the index: %w", err)
	}
	r.idxMu.Lock()
	defer r.idxMu.Unlock()
	for _, p := range packs {
		idx.add(p)
		if r.idx == idx {
			r.idxFiles[name] = append(r.idxFiles[name], p.id)
		}
	}
	return nil
}

// finish uploads what is left and returns the first error of the whole run.
// It must be called exactly once, after every save returned. On failure it
// still tries to index the packs that did arrive, so a retry can use them.
func (s *saver) finish() error {
	if s.ctx.Err() == nil {
		s.mu.Lock()
		rest := []*packBuilder{s.open[crypto.Data], s.open[crypto.Tree]}
		s.mu.Unlock()
		for _, b := range rest {
			if b != nil && s.send(b) != nil {
				break
			}
		}
	}
	close(s.packs)
	s.workers.Wait()
	err := context.Cause(s.ctx)
	if err == nil {
		err = s.writeIndex(s.ctx)
	} else {
		c, cancel := context.WithTimeout(context.WithoutCancel(s.ctx), 30*time.Second)
		if ierr := s.writeIndex(c); ierr != nil {
			s.r.warn("uploaded data could not be indexed and will be sent again next time: %v", ierr)
		}
		cancel()
	}
	s.cancel(nil)
	return err
}

// ---- reading ----

// errNotIndexed means that no pack we know of holds a blob.
var errNotIndexed = errors.New("missing from the index")

// isMissing recognises errors that a newer index might cure.
func isMissing(err error) bool {
	return errors.Is(err, errNotIndexed) || errors.Is(err, storage.ErrNotExist)
}

// loadBlob reads one blob, trying every copy the index knows.
func (r *Repo) loadBlob(ctx context.Context, idx *index, kind crypto.Kind, id crypto.ID) ([]byte, error) {
	if idx.far != nil && kind == crypto.Tree {
		if b, ok := idx.far.remembered(id); ok {
			return b, nil
		}
	}
	refs, err := r.find(ctx, idx, kind, id)
	if err != nil {
		return nil, err
	}
	if len(refs) == 0 {
		return nil, fmt.Errorf("blob %s is %w", id.Short(), errNotIndexed)
	}
	var first error
	for _, ref := range refs {
		p, err := r.readBlob(ctx, ref, kind)
		if err == nil {
			if idx.far != nil && kind == crypto.Tree {
				idx.far.remember(id, p)
			}
			return p, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if first == nil {
			first = fmt.Errorf("blob %s in pack %s: %w", id.Short(), ref.pack.id.Short(), err)
		}
	}
	return nil, first
}

func (r *Repo) readBlob(ctx context.Context, ref blobRef, kind crypto.Kind) ([]byte, error) {
	b := ref.blob()
	if kind != crypto.Tree || r.cache == nil || ref.pack.far {
		sealed, err := r.be.Get(ctx, packKey(ref.pack.id), int64(b.offset), int64(b.length))
		if err != nil {
			return nil, err
		}
		return r.openBlob(kind, b, sealed)
	}
	for fresh := false; ; fresh = true {
		sealed, err := r.cachedRange(ctx, ref.pack, b, fresh)
		if err != nil {
			return nil, err
		}
		p, err := r.openBlob(kind, b, sealed)
		if err == nil || fresh {
			return p, err
		}
	}
}

type packFetch struct{ mu sync.Mutex }

// cachedRange reads part of a tree pack from the local cache, downloading the
// whole pack first if necessary: a directory's neighbours are needed next.
func (r *Repo) cachedRange(ctx context.Context, p *packInfo, b packBlob, refetch bool) ([]byte, error) {
	name := p.id.String()
	read := func() ([]byte, error) {
		f, err := os.Open(r.cache.path("packs", name))
		if err != nil {
			return nil, err
		}
		defer f.Close()
		out := make([]byte, b.length)
		_, err = f.ReadAt(out, int64(b.offset))
		return out, err
	}
	if !refetch {
		if out, err := read(); err == nil {
			return out, nil
		}
	}
	r.packMu.Lock()
	pf := r.packs[p.id]
	if pf == nil {
		pf = &packFetch{}
		r.packs[p.id] = pf
	}
	r.packMu.Unlock()
	pf.mu.Lock()
	defer pf.mu.Unlock()
	if !refetch {
		if out, err := read(); err == nil { // someone else just fetched it
			return out, nil
		}
	}
	data, err := r.be.Get(ctx, packKey(p.id), 0, int64(p.size))
	if err != nil {
		return nil, err
	}
	r.cache.put("packs", name, data)
	return data[b.offset : b.offset+b.length], nil
}

// packHeader learns from the provider what a pack holds.
func (r *Repo) packHeader(ctx context.Context, id crypto.ID, size uint32) (*packInfo, error) {
	for n := int64(64 << 10); ; {
		n = min(n, int64(size))
		tail, err := r.be.Get(ctx, packKey(id), int64(size)-n, n)
		if err != nil {
			return nil, err
		}
		p, need, err := parsePackTail(r.keys, tail, size)
		if err != nil {
			return nil, damage{err}
		}
		if p != nil {
			p.id = id
			return p, nil
		}
		n = int64(need)
	}
}

// addLoose looks into the stored packs that no index object lists, and adds
// them to idx. They are left over from an interrupted backup, belong to one that
// is still running, or were listed in an index object that got lost. It returns
// those that cannot be made sense of, with their sizes.
func (r *Repo) addLoose(ctx context.Context, idx *index, have map[crypto.ID]int64) (map[crypto.ID]int64, error) {
	var ids []crypto.ID
	for id := range have {
		if idx.pack(id) == nil {
			ids = append(ids, id)
		}
	}
	garbage := map[crypto.ID]int64{}
	var mu sync.Mutex
	err := parallel(ctx, len(ids), 8, func(ctx context.Context, i int) error {
		id, size := ids[i], have[ids[i]]
		if size <= 0 || size > maxPackSetting*2 {
			mu.Lock()
			garbage[id] = size
			mu.Unlock()
			return nil
		}
		p, err := r.packHeader(ctx, id, uint32(size))
		switch {
		case err == nil:
			p.loose, p.created = true, r.now().Unix()
			idx.add(p)
		case errors.Is(err, storage.ErrNotExist): // deleted since the listing
		case isDamage(err):
			mu.Lock()
			garbage[id] = size
			mu.Unlock()
		default:
			return fmt.Errorf("looking into %s: %w", packKey(id), err)
		}
		return nil
	})
	return garbage, err
}

// withIndex runs fn with the index in memory. If something turns out to be
// missing, another computer may have written or pruned since that was read, so
// it runs fn again with the current index, and at last with one that includes
// the packs no index object lists.
func (r *Repo) withIndex(ctx context.Context, fn func(idx *index) error) error {
	idx, err := r.loadIndex(ctx, false)
	if err != nil {
		return err
	}
	if err = fn(idx); err == nil || !isMissing(err) || ctx.Err() != nil {
		return err
	}
	if idx, err = r.loadIndex(ctx, true); err != nil {
		return err
	}
	if err = fn(idx); err == nil || !isMissing(err) || ctx.Err() != nil {
		return err
	}
	if r.lookHarder(ctx, idx) {
		return fn(idx)
	}
	return err
}

// lookHarder adds the packs to idx that no index object lists, and reports
// whether there are any.
func (r *Repo) lookHarder(ctx context.Context, idx *index) bool {
	have, err := r.listPacks(ctx, nil)
	if err != nil {
		return false
	}
	before := len(idx.all())
	if _, err := r.addLoose(ctx, idx, have); err != nil {
		r.warn("could not look for data that is missing from the index: %v", err)
	}
	return len(idx.all()) > before
}
