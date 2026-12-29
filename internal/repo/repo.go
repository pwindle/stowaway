package repo

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"stowaway/internal/crypto"
	"stowaway/internal/storage"
)

const (
	configKey     = "config"
	formatVersion = 1
)

// repoConfig is sealed in the object "config". It is written last by Init, so
// its presence means that the repository is complete.
type repoConfig struct {
	Version  int         `json:"version"`
	ID       string      `json:"id"`
	Created  time.Time   `json:"created"`
	PackSize int         `json:"pack_size"`
	Chunker  chunkParams `json:"chunker"`
}

// Repo is an open repository. It is safe for concurrent use.
type Repo struct {
	be      storage.Backend
	keys    *crypto.Keys
	master  crypto.MasterKey
	slotID  string // the key slot that opened it
	cfg     repoConfig
	chunks  *chunkTable
	cache   *cache
	onWarn  func(string)
	now     func() time.Time
	machine string

	readOnly    bool
	onVanish    func(Vanished)
	skew        atomic.Int64     // how far the storage's clock is ahead, in nanoseconds
	storageTime func() time.Time // replaces the storage's clock in tests

	idxMu    sync.Mutex // guards loading; the index has its own lock
	idx      *index
	idxFiles map[string][]crypto.ID // index object -> its packs
	trFiles  map[string][]*packInfo // trash object -> its packs

	farMu  sync.Mutex
	far    *index   // finds things with the maps, see maps.go
	mapped []string // the index objects that the maps cover, as of the last update

	snapMu   sync.Mutex
	snaps    map[string]*Snapshot
	badSnaps map[string]bool // already warned about

	namesMu sync.Mutex
	names   []*nameLoad // the last ones that were searched

	packMu sync.Mutex
	packs  map[crypto.ID]*packFetch
}

func (r *Repo) warn(format string, a ...any) {
	if r.onWarn != nil {
		r.onWarn(fmt.Sprintf(format, a...))
	}
}

// Exists reports whether the destination holds a repository.
func Exists(ctx context.Context, b storage.Backend) (bool, error) {
	_, err := b.Stat(ctx, configKey)
	if errors.Is(err, storage.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// Init creates a repository and returns it with a new recovery key.
func Init(ctx context.Context, b storage.Backend, o InitOptions) (*Repo, string, error) {
	cfg := repoConfig{Version: formatVersion, ID: crypto.RandomHex(16), Created: time.Now().UTC().Truncate(time.Second),
		PackSize: o.PackSize, Chunker: chunkParams{defaultMinChunk, defaultAvgChunk, defaultMaxChunk}}
	if cfg.PackSize == 0 {
		cfg.PackSize = defaultPack
	}
	return initWith(ctx, b, o, cfg)
}

func initWith(ctx context.Context, b storage.Backend, o InitOptions, cfg repoConfig) (*Repo, string, error) {
	if err := crypto.CheckPassphrase(o.Passphrase); err != nil {
		return nil, "", err
	}
	if cfg.PackSize < minPackSetting || cfg.PackSize > maxPackSetting {
		return nil, "", fmt.Errorf("pack size %d is out of range", cfg.PackSize)
	}
	if ok, err := Exists(ctx, b); err != nil {
		return nil, "", err
	} else if ok {
		return nil, "", ErrExists
	}
	// Backup data without a config object is a damaged repository, not an empty
	// destination. Never start a new one on top of it.
	for _, prefix := range []string{"data/", "index/", "snapshots/"} {
		found := errors.New("found")
		err := b.List(ctx, prefix, func(storage.Info) error { return found })
		if errors.Is(err, found) {
			return nil, "", fmt.Errorf("%w, but its configuration is missing", ErrExists)
		} else if err != nil {
			return nil, "", err
		}
	}
	done, err := claimInit(ctx, b)
	if err != nil {
		return nil, "", err
	}
	defer done()
	started := time.Now()

	m := crypto.NewMasterKeyWith(o.Entropy)
	keys := m.Derive()
	label := o.Label
	if label == "" {
		label = "passphrase"
	}
	pass, err := crypto.NewSlot(m, crypto.SlotPassphrase, o.Passphrase, label, o.KDF, time.Now())
	if err != nil {
		return nil, "", err
	}
	recovery := crypto.NewRecoveryKeyWith(o.Entropy)
	rec, err := crypto.NewSlot(m, crypto.SlotRecovery, recovery, "recovery key", crypto.KDF{}, time.Now())
	if err != nil {
		return nil, "", err
	}
	for _, s := range []*crypto.Slot{pass, rec} {
		if err := putSlot(ctx, b, s); err != nil {
			return nil, "", err
		}
	}
	js, err := json.Marshal(cfg)
	if err != nil {
		return nil, "", err
	}
	if time.Since(started) > initClaim/2 {
		return nil, "", errors.New("setting up took too long, probably because the connection is slow; please try again")
	}
	sealed := keys.SealMeta("config", configKey, js)
	if err := b.Put(ctx, configKey, sealed); err != nil {
		return nil, "", err
	}
	if back, err := b.Get(ctx, configKey, 0, -1); err != nil {
		return nil, "", fmt.Errorf("reading back what was just stored: %w", err)
	} else if !bytes.Equal(back, sealed) {
		return nil, "", errors.New("the destination returned something else than what was just stored there; is another computer setting it up right now?")
	}
	r, err := newRepo(b, m, pass.ID, cfg, OpenOptions{CacheDir: o.CacheDir})
	return r, recovery, err
}

// initClaim is how long a computer has for creating a repository.
const initClaim = 5 * time.Minute

// claimInit keeps two computers from creating a repository in the same place at
// the same time, where the second config would lock out the first. As with
// locks, each writes first and then looks, so at least one of them notices.
func claimInit(ctx context.Context, b storage.Backend) (release func(), err error) {
	own := "locks/init-" + crypto.RandomHex(16)
	release = func() {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_ = b.Delete(c, own) // if this fails, it expires
	}
	if err := b.Put(ctx, own, []byte(time.Now().UTC().Format(time.RFC3339))); err != nil {
		return nil, err
	}
	other := errors.New("another computer is setting up this destination right now; try again in a few minutes, or connect to it once that is done")
	err = b.List(ctx, "locks/init-", func(i storage.Info) error {
		if i.Key == own {
			return nil
		}
		if t, err := b.Get(ctx, i.Key, 0, -1); err == nil {
			if at, err := time.Parse(time.RFC3339, string(t)); err == nil && time.Since(at).Abs() > initClaim {
				_ = b.Delete(ctx, i.Key)
				return nil
			}
		} else if errors.Is(err, storage.ErrNotExist) {
			return nil
		}
		return other
	})
	if err == nil {
		// Look again: the other one may have finished just before our claim.
		var ok bool
		if ok, err = Exists(ctx, b); ok {
			err = ErrExists
		}
	}
	if err != nil {
		release()
		return nil, err
	}
	return release, nil
}

func newRepo(b storage.Backend, m crypto.MasterKey, slot string, cfg repoConfig, o OpenOptions) (*Repo, error) {
	if cfg.Version != formatVersion {
		return nil, fmt.Errorf("this backup uses format version %d; update Stowaway to open it", cfg.Version)
	}
	if !cfg.Chunker.valid() || cfg.PackSize < minPackSetting || cfg.PackSize > maxPackSetting {
		return nil, errors.New("the repository configuration has impossible values")
	}
	r := &Repo{be: b, keys: m.Derive(), master: m, slotID: slot, cfg: cfg, onWarn: o.OnWarning, now: time.Now,
		readOnly: o.ReadOnly, onVanish: o.OnVanish,
		snaps: map[string]*Snapshot{}, badSnaps: map[string]bool{}, packs: map[crypto.ID]*packFetch{}}
	r.chunks = newChunkTable(cfg.Chunker, r.keys.ChunkerSeed())
	var err error
	if r.cache, err = openCache(o.CacheDir, cfg.ID); err != nil {
		r.warn("working without a local cache: %v", err)
	}
	r.machine = r.cache.machineID()
	return r, nil
}

// Open unlocks an existing repository.
func Open(ctx context.Context, b storage.Backend, o OpenOptions) (*Repo, error) {
	kind, secret := "", ""
	switch {
	case o.Unlock.Passphrase != "":
		kind, secret = crypto.SlotPassphrase, o.Unlock.Passphrase
	case o.Unlock.RecoveryKey != "":
		kind, secret = crypto.SlotRecovery, o.Unlock.RecoveryKey
		if _, err := crypto.ParseRecoveryKey(secret); err != nil {
			return nil, err
		}
	case o.Unlock.DeviceSecret != "":
		kind, secret = crypto.SlotDevice, o.Unlock.DeviceSecret
	default:
		return nil, errors.New("a passphrase, recovery key, or device key is needed to open the backup")
	}
	sealed, err := b.Get(ctx, configKey, 0, -1)
	if errors.Is(err, storage.ErrNotExist) {
		return nil, ErrNoRepository
	} else if err != nil {
		return nil, err
	}
	var slots []*crypto.Slot
	if own, slot, ok := strings.Cut(secret, "."); ok && kind == crypto.SlotDevice {
		s := new(crypto.Slot)
		js, err := base64.RawURLEncoding.DecodeString(slot)
		if err != nil || json.Unmarshal(js, s) != nil {
			return nil, crypto.ErrWrongSecret
		}
		secret, slots = own, []*crypto.Slot{s}
	} else if slots, err = loadSlots(ctx, b); err != nil {
		return nil, err
	}
	var slotErr error
	for _, s := range slots {
		if s.Kind != kind {
			continue
		}
		m, err := s.Unwrap(secret)
		if errors.Is(err, crypto.ErrWrongSecret) {
			continue
		} else if err != nil {
			slotErr = err
			continue
		}
		// A slot left over from an interrupted Init can open and still belong to
		// another master key, so the config decides.
		js, err := m.Derive().OpenMeta("config", configKey, sealed)
		if err != nil {
			slotErr = fmt.Errorf("the repository configuration is damaged: %w", err)
			continue
		}
		var cfg repoConfig
		if err := json.Unmarshal(js, &cfg); err != nil {
			return nil, fmt.Errorf("the repository configuration is damaged: %w", err)
		}
		return newRepo(b, m, s.ID, cfg, o)
	}
	if slotErr != nil {
		return nil, slotErr
	}
	return nil, crypto.ErrWrongSecret
}

// ID identifies the repository. It is random and not secret.
func (r *Repo) ID() string { return r.cfg.ID }

// Close releases local resources. It does not close the backend.
func (r *Repo) Close() error { return nil }

// ---- key slots ----

func putSlot(ctx context.Context, b storage.Backend, s *crypto.Slot) error {
	js, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return b.Put(ctx, "keys/"+s.ID, js)
}

func loadSlots(ctx context.Context, b storage.Backend) ([]*crypto.Slot, error) {
	var names []string
	if err := b.List(ctx, "keys/", func(i storage.Info) error {
		names = append(names, i.Key)
		return nil
	}); err != nil {
		return nil, err
	}
	sort.Strings(names)
	var slots []*crypto.Slot
	for _, n := range names {
		js, err := b.Get(ctx, n, 0, -1)
		if errors.Is(err, storage.ErrNotExist) {
			continue // removed since the listing
		} else if err != nil {
			return nil, err
		}
		s := new(crypto.Slot)
		if json.Unmarshal(js, s) == nil && "keys/"+s.ID == n {
			slots = append(slots, s) // anything else is damaged: other slots may still work
		}
	}
	return slots, nil
}

// Keys lists every way to unlock the repository.
func (r *Repo) Keys(ctx context.Context) ([]KeyInfo, error) {
	slots, err := loadSlots(ctx, r.be)
	if err != nil {
		return nil, err
	}
	var out []KeyInfo
	for _, s := range slots {
		info, err := s.Describe(r.keys)
		if err != nil && !errors.Is(err, crypto.ErrSlotDamaged) {
			continue // left over from an interrupted Init, or planted
		}
		out = append(out, KeyInfo{ID: s.ID, Kind: s.Kind, Label: info.Label, Created: info.Created,
			Current: s.ID == r.slotID, Damaged: err != nil})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Created.Before(out[j].Created) })
	return out, nil
}

func (r *Repo) addSlot(ctx context.Context, kind, secret, label string, kdf crypto.KDF) (KeyInfo, error) {
	s, err := crypto.NewSlot(r.master, kind, secret, label, kdf, r.now())
	if err != nil {
		return KeyInfo{}, err
	}
	if err := putSlot(ctx, r.be, s); err != nil {
		return KeyInfo{}, err
	}
	return KeyInfo{ID: s.ID, Kind: kind, Label: label, Created: r.now().UTC().Truncate(time.Second)}, nil
}

// AddPassphrase adds another passphrase. Existing ones keep working.
func (r *Repo) AddPassphrase(ctx context.Context, label, passphrase string) (KeyInfo, error) {
	if err := crypto.CheckPassphrase(passphrase); err != nil {
		return KeyInfo{}, err
	}
	return r.addSlot(ctx, crypto.SlotPassphrase, passphrase, label, crypto.KDF{})
}

// AddDevice creates a random secret for unattended access by one computer.
func (r *Repo) AddDevice(ctx context.Context, label string) (secret string, k KeyInfo, err error) {
	secret = crypto.NewDeviceSecret()
	k, err = r.addSlot(ctx, crypto.SlotDevice, secret, label, crypto.KDF{})
	return secret, k, err
}

// LocalDevice is AddDevice without writing to the storage: the key slot is part
// of the secret. So it works with credentials that can only read, but it is not
// among the Keys, and only changing those credentials revokes it.
func (r *Repo) LocalDevice(label string) (secret string, err error) {
	secret = crypto.NewDeviceSecret()
	s, err := crypto.NewSlot(r.master, crypto.SlotDevice, secret, label, crypto.KDF{}, r.now())
	if err != nil {
		return "", err
	}
	js, err := json.Marshal(s)
	if err != nil {
		return "", err
	}
	return secret + "." + base64.RawURLEncoding.EncodeToString(js), nil
}

// AddRecoveryKey creates an additional recovery key.
func (r *Repo) AddRecoveryKey(ctx context.Context) (key string, k KeyInfo, err error) {
	key = crypto.NewRecoveryKey()
	k, err = r.addSlot(ctx, crypto.SlotRecovery, key, "recovery key", crypto.KDF{})
	return key, k, err
}

// RemoveKey deletes a key slot. It refuses to remove the last slot that a
// person can use. Removing a slot does not change the master key: someone who
// already extracted that key and can reach the storage can still read it.
func (r *Repo) RemoveKey(ctx context.Context, id string) error {
	keys, err := r.Keys(ctx)
	if err != nil {
		return err
	}
	human, found := 0, false
	for _, k := range keys {
		if k.ID == id {
			found = true
		} else if k.Kind != crypto.SlotDevice && !k.Damaged {
			human++
		}
	}
	if !found {
		return fmt.Errorf("key %s: %w", id, ErrNotFound)
	}
	if human == 0 {
		return errors.New("this is the last passphrase or recovery key; add another one before removing it")
	}
	return r.be.Delete(ctx, "keys/"+id)
}

// ---- metadata objects ----

// loadMeta reads a sealed, write-once object through the local cache.
func (r *Repo) loadMeta(ctx context.Context, purpose, dir, name string) ([]byte, error) {
	key := dir + "/" + name
	if b, ok := r.cache.get(dir, name); ok {
		if p, err := r.keys.OpenMeta(purpose, name, b); err == nil {
			return p, nil
		}
		r.cache.remove(dir, name) // damaged on this disk; the provider's copy decides
	}
	b, err := r.be.Get(ctx, key, 0, -1)
	if err != nil {
		return nil, err
	}
	p, err := r.keys.OpenMeta(purpose, name, b)
	if err != nil {
		return nil, damage{fmt.Errorf("%s: %w", key, err)}
	}
	r.cache.put(dir, name, b)
	return p, nil
}

func (r *Repo) putMeta(ctx context.Context, purpose, dir string, plaintext []byte) (string, error) {
	name := crypto.RandomHex(16)
	sealed := r.keys.SealMeta(purpose, name, plaintext)
	if err := r.be.Put(ctx, dir+"/"+name, sealed); err != nil {
		return "", err
	}
	r.cache.put(dir, name, sealed)
	return name, nil
}

func (r *Repo) listNames(ctx context.Context, dir string) ([]string, error) {
	var names []string
	err := r.be.List(ctx, dir+"/", func(i storage.Info) error {
		names = append(names, strings.TrimPrefix(i.Key, dir+"/"))
		return nil
	})
	sort.Strings(names)
	return names, err
}

// parallel runs fn for every i in [0,n) on a few goroutines and returns the first error.
func parallel(ctx context.Context, n, workers int, fn func(ctx context.Context, i int) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	next := make(chan int)
	var wg sync.WaitGroup
	for range min(workers, n) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				if err := fn(ctx, i); err != nil {
					cancel(err)
					return
				}
			}
		}()
	}
feed:
	for i := range n {
		select {
		case next <- i:
		case <-ctx.Done():
			break feed
		}
	}
	close(next)
	wg.Wait()
	return context.Cause(ctx)
}

// loadIndex returns the index, reading it on first use or when refresh is set.
func (r *Repo) loadIndex(ctx context.Context, refresh bool) (*index, error) {
	r.idxMu.Lock()
	defer r.idxMu.Unlock()
	if r.idx != nil && !refresh {
		return r.idx, nil
	}
	// A prune writes its new index before it removes the old one, so an object
	// that vanishes between listing and reading means: list again.
	for attempt := 0; ; attempt++ {
		idx, files, tr, err := r.readIndex(ctx)
		if errors.Is(err, storage.ErrNotExist) && attempt < 5 {
			continue
		} else if err != nil {
			return nil, fmt.Errorf("reading the index: %w", err)
		}
		r.idx, r.idxFiles, r.trFiles = idx, files, tr
		return idx, nil
	}
}

func (r *Repo) readIndex(ctx context.Context) (*index, map[string][]crypto.ID, map[string][]*packInfo, error) {
	// Trash is listed first: a pack moving from the index to the trash during
	// this read then shows up in the old index, the trash, or both.
	trash, err := r.listNames(ctx, "trash")
	if err != nil {
		return nil, nil, nil, err
	}
	live, err := r.listNames(ctx, "index")
	if err != nil {
		return nil, nil, nil, err
	}
	idx := newIndex()
	var mu sync.Mutex
	lists := make([][]*packInfo, len(live)+len(trash))
	err = parallel(ctx, len(lists), 8, func(ctx context.Context, i int) error {
		purpose, name := "index", ""
		if i < len(live) {
			name = live[i]
		} else {
			purpose, name = "trash", trash[i-len(live)]
		}
		b, err := r.loadMeta(ctx, purpose, purpose, name)
		if isDamage(err) && !errors.Is(err, storage.ErrNotExist) {
			// The packs say themselves what they hold, so one bad object must not
			// make everything else unreachable.
			mu.Lock()
			idx.damaged = append(idx.damaged, purpose+"/"+name)
			mu.Unlock()
			return nil
		} else if err != nil {
			return err
		}
		if lists[i], err = decodePacks(b); err != nil {
			return fmt.Errorf("%s/%s: %w", purpose, name, err)
		}
		return nil
	})
	if err != nil {
		return nil, nil, nil, err
	}
	if len(idx.damaged) > 0 {
		r.warn("%d parts of the index are damaged at the provider; run a check to repair it", len(idx.damaged))
	}
	files, tr := map[string][]crypto.ID{}, map[string][]*packInfo{}
	for i, name := range live {
		for _, p := range lists[i] {
			p.trashed = 0
			files[name] = append(files[name], p.id)
			idx.add(p)
		}
	}
	for i, name := range trash {
		packs := lists[len(live)+i]
		tr[name] = packs
		for _, p := range packs {
			if p.trashed == 0 {
				p.trashed = 1
			}
			idx.add(p)
		}
	}
	var treePacks []string
	for _, p := range idx.packs {
		if p.kind == crypto.Tree {
			treePacks = append(treePacks, p.id.String())
		}
	}
	if !r.readOnly {
		r.cache.keep("packs", treePacks)
		r.cache.keep("index", live)
		r.cache.keep("trash", trash)
	}
	return idx, files, tr, nil
}

// Refresh reloads the index and snapshots written by others since Open.
func (r *Repo) Refresh(ctx context.Context) error {
	_, err := r.loadIndex(ctx, true)
	return err
}

// CatchUp reloads the index if this repository has read it. While it only looks
// around with maps, those are read again when something is missing from them.
func (r *Repo) CatchUp(ctx context.Context) error {
	r.idxMu.Lock()
	loaded := r.idx != nil
	r.idxMu.Unlock()
	if !loaded {
		return nil
	}
	return r.Refresh(ctx)
}

// ---- snapshots ----

// Snapshots lists snapshots, newest first. Those that a wrong clock dated in the
// future come last. One that is damaged is left out with a warning, so that it
// does not stand in the way of the others.
func (r *Repo) Snapshots(ctx context.Context) ([]Snapshot, error) {
	out, bad, err := r.readSnapshots(ctx)
	if err != nil {
		return nil, err
	}
	for id, why := range bad {
		r.snapMu.Lock()
		told := r.badSnaps[id]
		r.badSnaps[id] = true
		r.snapMu.Unlock()
		if !told {
			r.warn("snapshot %s cannot be read and is left out: %v", id, why)
		}
	}
	return out, nil
}

// readSnapshots returns the readable snapshots, newest first, and for the
// others the reason why the provider's copy is of no use.
func (r *Repo) readSnapshots(ctx context.Context) ([]Snapshot, map[string]error, error) {
	names, err := r.listNames(ctx, "snapshots")
	if err != nil {
		return nil, nil, err
	}
	back, err := r.findVanished(ctx, names)
	if err != nil {
		return nil, nil, err
	}
	names = append(names, back...)
	bad, gone := map[string]error{}, false
	var mu sync.Mutex
	snaps := make([]*Snapshot, len(names))
	err = parallel(ctx, len(names), 8, func(ctx context.Context, i int) error {
		s, err := r.loadSnapshot(ctx, names[i])
		if isDamage(err) {
			mu.Lock()
			defer mu.Unlock()
			bad[names[i]] = err
			gone = gone || errors.Is(err, storage.ErrNotExist)
			return nil
		}
		snaps[i] = s
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	if gone { // removed since the listing, or listed and yet lost?
		now, err := r.listNames(ctx, "snapshots")
		if err != nil {
			return nil, nil, err
		}
		for id, why := range bad {
			if errors.Is(why, storage.ErrNotExist) && !slices.Contains(now, id) {
				delete(bad, id)
			}
		}
	}
	var pins []string
	if len(names) > 0 {
		if pins, err = r.listNames(ctx, "pins"); err != nil {
			return nil, nil, err
		}
	}
	out := make([]Snapshot, 0, len(snaps))
	for _, s := range snaps {
		if s != nil {
			c := *s
			_, c.Pinned = slices.BinarySearch(pins, s.ID)
			out = append(out, c)
		}
	}
	sortSnapshots(out, r.now())
	if !r.readOnly {
		r.cache.keep("snapshots", names)
		// If one of the others comes back, it must be read again, and so get into
		// the cache on the disk: findVanished relies on that.
		r.snapMu.Lock()
		maps.DeleteFunc(r.snaps, func(id string, _ *Snapshot) bool { return !slices.Contains(names, id) })
		r.snapMu.Unlock()
	}
	return out, bad, nil
}

// sortSnapshots puts the newest first. When Strip was interrupted, a snapshot and
// the one made from it have the same date: the one that has more goes first, as
// the next backup builds on it and a policy keeps it.
func sortSnapshots(snaps []Snapshot, now time.Time) {
	sort.SliceStable(snaps, func(i, j int) bool {
		if a, b := fromFuture(&snaps[i], now), fromFuture(&snaps[j], now); a != b {
			return b
		}
		if c := snaps[i].Time.Compare(snaps[j].Time); c != 0 {
			return c > 0
		}
		if a, b := snaps[i].Stats.Files, snaps[j].Stats.Files; a != b {
			return a > b
		}
		return snaps[i].ID < snaps[j].ID
	})
}

func (r *Repo) loadSnapshot(ctx context.Context, id string) (*Snapshot, error) {
	r.snapMu.Lock()
	s := r.snaps[id]
	r.snapMu.Unlock()
	if s != nil {
		return s, nil
	}
	b, err := r.loadMeta(ctx, "snapshot", "snapshots", id)
	if err != nil {
		return nil, err
	}
	s = new(Snapshot)
	if err := json.Unmarshal(b, s); err != nil {
		return nil, damage{fmt.Errorf("snapshot %s: %w", id, err)}
	}
	s.ID = id
	r.snapMu.Lock()
	r.snaps[id] = s
	r.snapMu.Unlock()
	return s, nil
}

// Snapshot finds one by full ID, unique prefix, or "latest".
func (r *Repo) Snapshot(ctx context.Context, id string) (*Snapshot, error) {
	all, err := r.Snapshots(ctx)
	if err != nil {
		return nil, err
	}
	if id == "latest" || id == "" {
		if len(all) == 0 {
			return nil, fmt.Errorf("there are no snapshots yet: %w", ErrNotFound)
		}
		return &all[0], nil
	}
	var match *Snapshot
	for i := range all {
		if all[i].ID == id {
			return &all[i], nil
		}
		if len(id) >= 4 && strings.HasPrefix(all[i].ID, id) {
			if match != nil {
				return nil, fmt.Errorf("snapshot ID %q is ambiguous", id)
			}
			match = &all[i]
		}
	}
	if match == nil {
		return nil, fmt.Errorf("snapshot %q: %w", id, ErrNotFound)
	}
	return match, nil
}

// ---- local cache ----

// cache holds ciphertext exactly as the provider does, so it needs no
// protection of its own and is verified in the same way when read.
// A nil *cache works and caches nothing.
type cache struct{ dir, root string }

const cacheTag = "Signature: 8a477f597d28d172789f06886806bc55\n# Stowaway's local cache. It can be deleted at any time.\n"

func openCache(root, repoID string) (*cache, error) {
	if root == "" {
		return nil, nil
	}
	c := &cache{dir: filepath.Join(root, repoID), root: root}
	for _, d := range []string{"index", "trash", "snapshots", "removed", "packs", mapDir, nameDir} {
		if err := os.MkdirAll(filepath.Join(c.dir, d), 0o700); err != nil {
			return nil, err
		}
	}
	// Keeps this and other backup tools from backing up the cache.
	return c, os.WriteFile(filepath.Join(root, "CACHEDIR.TAG"), []byte(cacheTag), 0o600)
}

func (c *cache) path(dir, name string) string { return filepath.Join(c.dir, dir, name) }

func (c *cache) get(dir, name string) ([]byte, bool) {
	if c == nil {
		return nil, false
	}
	b, err := os.ReadFile(c.path(dir, name))
	return b, err == nil
}

func (c *cache) put(dir, name string, b []byte) {
	if c == nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Join(c.dir, dir), "tmp-*")
	if err != nil {
		return // a cache that cannot be written is only slower
	}
	_, err = tmp.Write(b)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), c.path(dir, name))
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
}

func (c *cache) names(dir string) []string {
	if c == nil {
		return nil
	}
	var out []string
	entries, _ := os.ReadDir(filepath.Join(c.dir, dir))
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "tmp-") {
			out = append(out, e.Name())
		}
	}
	return out
}

func (c *cache) remove(dir, name string) {
	if c != nil {
		os.Remove(c.path(dir, name))
	}
}

// keep deletes everything in dir except names, and leftovers older than a day.
func (c *cache) keep(dir string, names []string) {
	if c == nil {
		return
	}
	want := make(map[string]bool, len(names))
	for _, n := range names {
		want[n] = true
	}
	entries, _ := os.ReadDir(filepath.Join(c.dir, dir))
	for _, e := range entries {
		if want[e.Name()] {
			continue
		}
		if strings.HasPrefix(e.Name(), "tmp-") {
			if fi, err := e.Info(); err != nil || time.Since(fi.ModTime()) < 24*time.Hour {
				continue
			}
		}
		c.remove(dir, e.Name())
	}
}

// machineID identifies this computer's cache, to recognise its own stale locks.
func (c *cache) machineID() string {
	if c == nil {
		return ""
	}
	p := filepath.Join(c.root, "machine-id")
	if b, err := os.ReadFile(p); err == nil && len(b) == 32 {
		return string(b)
	}
	id := crypto.RandomHex(16)
	if os.WriteFile(p, []byte(id), 0o600) != nil {
		return ""
	}
	return id
}
