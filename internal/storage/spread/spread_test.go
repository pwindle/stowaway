package spread

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"
	"time"

	"stowaway/internal/storage"
	"stowaway/internal/storage/storagetest"
)

var ctx = context.Background()

var layouts = [][2]int{{1, 1}, {1, 2}, {2, 1}, {3, 2}, {4, 0}}

var errDown = errors.New("provider down")

func down(string, string) error { return errDown }

type set struct {
	s    *Spread
	mems []*storage.Mem
}

func open(t *testing.T, mems []*storage.Mem, o Options) *Spread {
	t.Helper()
	bs := make([]storage.Backend, len(mems))
	for i, m := range mems {
		bs[i] = m
	}
	b, err := New(bs, o)
	if err != nil {
		t.Fatal(err)
	}
	return b.(*Spread)
}

func newSet(t *testing.T, d, p int) set {
	t.Helper()
	mems := make([]*storage.Mem, d+p)
	for i := range mems {
		mems[i] = storage.NewMem()
	}
	return set{open(t, mems, Options{Data: d, Parity: p}), mems}
}

func random(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(rand.Uint32())
	}
	return b
}

func put(t *testing.T, b storage.Backend, key string, data []byte) {
	t.Helper()
	if err := b.Put(ctx, key, data); err != nil {
		t.Fatalf("Put %s: %v", key, err)
	}
}

func raw(t *testing.T, m *storage.Mem) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	if err := m.List(ctx, "", func(i storage.Info) error {
		d, err := m.Get(ctx, i.Key, 0, -1)
		out[i.Key] = d
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

func listSizes(b storage.Backend) (map[string]int64, error) {
	out := map[string]int64{}
	err := b.List(ctx, "", func(i storage.Info) error { out[i.Key] = i.Size; return nil })
	return out, err
}

func TestConformance(t *testing.T) {
	for _, l := range layouts {
		t.Run(fmt.Sprintf("%d+%d", l[0], l[1]), func(t *testing.T) {
			storagetest.Run(t, newSet(t, l[0], l[1]).s)
		})
	}
}

// subsets returns every set of up to k of n members.
func subsets(n, k int) [][]int {
	var out [][]int
	for mask := range 1 << n {
		var s []int
		for i := range n {
			if mask>>i&1 == 1 {
				s = append(s, i)
			}
		}
		if len(s) <= k {
			out = append(out, s)
		}
	}
	return out
}

func sizesFor(d int) []int {
	out := []int{0, 1, 2, d, d*d + 1, 1000, 3*blockSize*d + 12345}
	for _, b := range []int{blockSize, blockSize * d, 2 * blockSize * d} {
		out = append(out, b-1, b, b+1)
	}
	for range 3 {
		out = append(out, rand.IntN(500_000))
	}
	return out
}

func checkRanges(t *testing.T, b storage.Backend, key string, data []byte, S int64) {
	t.Helper()
	n := int64(len(data))
	ranges := [][2]int64{{0, -1}, {0, n}, {n, 0}, {n, -1}}
	for _, p := range []int64{S, blockSize, 2 * S} {
		if p > 0 && p < n {
			ranges = append(ranges, [2]int64{p - 1, 2}, [2]int64{p, 1}, [2]int64{p - 1, 1})
		}
	}
	for range 5 {
		off := rand.Int64N(n + 1)
		ranges = append(ranges, [2]int64{off, rand.Int64N(n - off + 1)})
	}
	for _, r := range ranges {
		if r[1] >= 0 && r[0]+r[1] > n {
			continue
		}
		end := r[0] + r[1]
		if r[1] < 0 {
			end = n
		}
		got, err := b.Get(ctx, key, r[0], r[1])
		if err != nil || !bytes.Equal(got, data[r[0]:end]) {
			t.Fatalf("%s size %d range %v: %d bytes, %v", key, n, r, len(got), err)
		}
	}
	if _, err := b.Get(ctx, key, 0, n+1); !errors.Is(err, storage.ErrPermanent) {
		t.Fatalf("out of range: %v", err)
	}
}

func TestProperty(t *testing.T) {
	for _, l := range layouts {
		d, p := l[0], l[1]
		t.Run(fmt.Sprintf("%d+%d", d, p), func(t *testing.T) {
			x := newSet(t, d, p)
			want := map[string][]byte{}
			for i, size := range sizesFor(d) {
				for _, prefix := range []string{"data/", "snapshots/"} {
					key := fmt.Sprintf("%so%d", prefix, i)
					want[key] = random(size)
					put(t, x.s, key, want[key])
				}
			}
			check := func(s *Spread) {
				t.Helper()
				for key, data := range want {
					checkRanges(t, s, key, data, s.layout(key).shardLen(int64(len(data))))
				}
			}
			for _, failed := range subsets(d+p, p) {
				for _, m := range failed {
					x.mems[m].SetHook(down)
				}
				// A fresh instance has an empty cache; a used one does not.
				check(open(t, x.mems, x.s.o))
				check(x.s)
				for _, m := range failed {
					x.mems[m].SetHook(nil)
				}
			}
			// Corrupt blocks on up to Parity members, anywhere in the object.
			for _, bad := range subsets(d+p, p) {
				saved := map[int]map[string][]byte{}
				for _, m := range bad {
					saved[m] = raw(t, x.mems[m])
					for key := range want {
						x.mems[m].Mutate(key, func(b []byte) []byte {
							switch rand.IntN(4) {
							case 0:
								b[rand.IntN(headerSize)] ^= 1
							case 1:
								return b[:rand.IntN(len(b))]
							default:
								for off := headerSize; off < len(b); off += 1 + rand.IntN(stride) {
									b[off] ^= 0x80
								}
							}
							return b
						})
					}
				}
				check(open(t, x.mems, x.s.o))
				check(x.s)
				for m, objs := range saved {
					for key, b := range objs {
						put(t, x.mems[m], key, b)
					}
				}
			}
		})
	}
}

// Different blocks corrupt on different members are each still recoverable.
func TestScatteredCorruption(t *testing.T) {
	x := newSet(t, 2, 1)
	data := random(10 * blockSize)
	put(t, x.s, "data/a", data)
	for i, m := range x.mems {
		m.Mutate("data/a", func(b []byte) []byte {
			b[headerSize+i*stride+5] ^= 1
			return b
		})
	}
	got, err := x.s.Get(ctx, "data/a", 0, -1)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatal(err)
	}
}

func TestTooManyFailures(t *testing.T) {
	for _, l := range layouts {
		x := newSet(t, l[0], l[1])
		data := random(200_000)
		for _, key := range []string{"data/a", "keys/a", "config"} {
			put(t, x.s, key, data)
			replicas := 1
			if key == "data/a" {
				replicas = l[0]
			}
			lose := len(x.mems) - replicas + 1
			for i := range lose {
				x.mems[i].SetHook(down)
			}
			for _, s := range []*Spread{x.s, open(t, x.mems, x.s.o)} {
				got, err := s.Get(ctx, key, 0, -1)
				if err == nil || errors.Is(err, storage.ErrNotExist) || errors.Is(err, storage.ErrPermanent) || got != nil {
					t.Fatalf("%v %s: got %d bytes, %v", l, key, len(got), err)
				}
			}
			for _, m := range x.mems {
				m.SetHook(nil)
			}
			// The same number corrupted is an error, never wrong data.
			for i := range lose {
				x.mems[i].Mutate(key, func(b []byte) []byte { b[headerSize] ^= 1; return b })
			}
			if got, err := x.s.Get(ctx, key, 0, -1); err == nil || errors.Is(err, storage.ErrNotExist) {
				t.Fatalf("%v %s corrupt: %d bytes, %v", l, key, len(got), err)
			}
		}
	}
}

func TestOutageIsNotNotExist(t *testing.T) {
	for _, l := range layouts {
		x := newSet(t, l[0], l[1])
		put(t, x.s, "config", []byte("settings"))
		for _, key := range []string{"data/missing", "keys/missing", "locks/missing"} {
			x.mems[0].SetHook(down)
			_, getErr := x.s.Get(ctx, key, 0, -1)
			_, statErr := x.s.Stat(ctx, key)
			// Coded objects need Data members; one outage can leave no doubt.
			definite := strings.HasPrefix(key, "data/") && l[0] > 1 && len(x.mems)-1 > len(x.mems)-l[0]
			for _, err := range []error{getErr, statErr} {
				if errors.Is(err, storage.ErrNotExist) != definite {
					t.Fatalf("%v %s: %v", l, key, err)
				}
			}
			x.mems[0].SetHook(nil)
			if _, err := x.s.Get(ctx, key, 0, -1); !errors.Is(err, storage.ErrNotExist) {
				t.Fatalf("%v %s: %v", l, key, err)
			}
		}
	}
}

func TestPutQuorum(t *testing.T) {
	x := newSet(t, 3, 2)
	var mu sync.Mutex
	degraded := map[int]bool{}
	x.s.o.OnDegraded = func(m int, _, _ string, _ error) {
		mu.Lock()
		degraded[m] = true
		mu.Unlock()
	}
	x.mems[4].SetHook(down)
	put(t, x.s, "data/a", random(100))
	if !degraded[4] || len(degraded) != 1 {
		t.Fatalf("degraded: %v", degraded)
	}
	x.mems[3].SetHook(down)
	put(t, x.s, "data/c", random(100)) // Data members are enough
	x.mems[2].SetHook(down)
	if err := x.s.Put(ctx, "data/b", random(100)); err == nil || errors.Is(err, storage.ErrPermanent) {
		t.Fatalf("Put below quorum: %v", err)
	}
	if err := x.s.Delete(ctx, "data/a"); err == nil {
		t.Fatal("Delete succeeded with members down")
	}
	y := newSet(t, 4, 0)
	y.mems[0].SetHook(down)
	if y.s.Put(ctx, "data/a", nil) == nil {
		t.Fatal("Put without parity needs every member")
	}
}

func TestListDegraded(t *testing.T) {
	for _, l := range layouts {
		x := newSet(t, l[0], l[1])
		put(t, x.s, "config", []byte("settings"))
		want := map[string]int64{"config": 8}
		for i, size := range sizesFor(l[0]) {
			for _, prefix := range []string{"data/", "index/", "keys/", "locks/"} {
				key := fmt.Sprintf("%so%d", prefix, i)
				put(t, x.s, key, random(size))
				want[key] = int64(size)
			}
		}
		allowed := min(x.s.o.MinWrite-1, l[1])
		for _, failed := range subsets(len(x.mems), len(x.mems)) {
			for _, m := range failed {
				x.mems[m].SetHook(func(op, _ string) error {
					if op == "list" {
						return errDown
					}
					return nil
				})
			}
			got, err := listSizes(open(t, x.mems, x.s.o))
			if len(failed) > allowed {
				if err == nil {
					t.Fatalf("%v: list with %v down succeeded", l, failed)
				}
			} else if err != nil || fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("%v down %v: %v\n%v\n%v", l, failed, err, got, want)
			}
			for _, m := range failed {
				x.mems[m].SetHook(nil)
			}
		}
	}
}

// Sizes come from the listing alone while two shards of an object are visible.
func TestListNeedsNoReads(t *testing.T) {
	for _, l := range [][2]int{{2, 1}, {3, 2}, {4, 0}, {7, 3}, {1, 2}} {
		x := newSet(t, l[0], l[1])
		want := map[string]int64{}
		for i, size := range sizesFor(l[0]) {
			key := fmt.Sprintf("data/o%d", i)
			put(t, x.s, key, random(size))
			want[key] = int64(size)
		}
		for i := range x.mems {
			for j := i + 1; j < len(x.mems); j++ {
				for key, size := range want {
					var es []entry
					for _, m := range []int{i, j} {
						info, _ := x.mems[m].Stat(ctx, key)
						es = append(es, entry{m: m, size: info.Size})
					}
					if got, ok := x.s.solve(x.s.layout(key), es); !ok || got != size {
						t.Fatalf("%v shards %d,%d: got %d %v, want %d", l, i, j, got, ok, size)
					}
				}
			}
		}
		for _, m := range x.mems {
			m.SetHook(func(op, _ string) error {
				if op == "get" {
					t.Error("List read an object")
				}
				return nil
			})
		}
		if got, err := listSizes(x.s); err != nil || fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatal(got, err)
		}
	}
}

func TestHealAfterOutageAndReplacement(t *testing.T) {
	for _, l := range layouts {
		if l[1] == 0 {
			continue
		}
		x := newSet(t, l[0], l[1])
		want := map[string][]byte{}
		for i, size := range sizesFor(l[0]) {
			for _, prefix := range []string{"data/", "snapshots/"} {
				key := fmt.Sprintf("%so%d", prefix, i)
				want[key] = random(size)
			}
		}
		want["config"] = []byte("settings")
		for key, data := range want {
			put(t, x.s, key, data)
		}
		pristine := make([]map[string][]byte, len(x.mems))
		for i, m := range x.mems {
			pristine[i] = raw(t, m)
		}
		same := func(what string) {
			t.Helper()
			for i, m := range x.mems {
				got := raw(t, m)
				if len(got) != len(pristine[i]) {
					t.Fatalf("%v %s: member %d has %d objects, want %d", l, what, i, len(got), len(pristine[i]))
				}
				for k, v := range pristine[i] {
					if !bytes.Equal(got[k], v) {
						t.Fatalf("%v %s: member %d %s differs", l, what, i, k)
					}
				}
			}
		}

		// Writes during an outage.
		last := len(x.mems) - 1
		if x.s.o.MinWrite < len(x.mems) {
			x.mems[last].SetHook(down)
			put(t, x.s, "data/late", random(100_000))
			put(t, x.s, "config", []byte("newer settings"))
			x.mems[last].SetHook(nil)
			if got, err := x.s.Get(ctx, "config", 0, -1); err != nil || string(got) != "newer settings" {
				t.Fatalf("stale config won: %q %v", got, err)
			}
			h, err := x.s.Health(ctx)
			if err != nil || h[last].Missing != 1 {
				t.Fatalf("health: %+v %v", h, err)
			}
			dry, err := x.s.Heal(ctx, HealOptions{DryRun: true})
			if err != nil || dry.Repaired != 2 {
				t.Fatalf("%v dry run: %+v %v", l, dry, err)
			}
			rep, err := x.s.Heal(ctx, HealOptions{})
			if err != nil || rep.Repaired != 2 || len(rep.Failed)+len(rep.Unrecoverable) != 0 {
				t.Fatalf("%v heal: %+v %v", l, rep, err)
			}
			if rep, _ = x.s.Heal(ctx, HealOptions{Verify: true}); rep.Repaired != 0 {
				t.Fatalf("%v second heal: %+v", l, rep)
			}
			for i, m := range x.mems {
				pristine[i] = raw(t, m)
			}
		}

		// Each member in turn is replaced by an empty one.
		for i := range x.mems {
			x.mems[i] = storage.NewMem()
			s := open(t, x.mems, x.s.o)
			var done, total int64
			rep, err := s.Heal(ctx, HealOptions{Progress: func(d, n int64) { done, total = d, n }})
			if err != nil || len(rep.Failed)+len(rep.Unrecoverable) != 0 || done != total || total == 0 {
				t.Fatalf("%v rebuild %d: %+v %v", l, i, rep, err)
			}
			same("rebuild")
		}

		// Corruption on Parity members is repaired only with Verify.
		for i := range l[1] {
			for key := range pristine[i] {
				x.mems[i].Mutate(key, func(b []byte) []byte { b[len(b)/2] ^= 4; return b })
			}
		}
		rep, err := open(t, x.mems, x.s.o).Heal(ctx, HealOptions{Verify: true})
		if err != nil || len(rep.Failed)+len(rep.Unrecoverable) != 0 {
			t.Fatalf("%v verify: %+v %v", l, rep, err)
		}
		same("verify")
	}
}

func TestReordered(t *testing.T) {
	x := newSet(t, 3, 2)
	data := random(1_000_000)
	put(t, x.s, "data/a", data)
	put(t, x.s, "keys/a", data[:100])
	mems := []*storage.Mem{x.mems[3], x.mems[0], x.mems[4], x.mems[2], x.mems[1]}
	s := open(t, mems, x.s.o)
	checkRanges(t, s, "data/a", data, s.layout("data/a").shardLen(int64(len(data))))
	checkRanges(t, s, "keys/a", data[:100], 100)
	mems[1].SetHook(down)
	mems[3].SetHook(down)
	checkRanges(t, open(t, mems, x.s.o), "data/a", data, 333_334)
}

func TestHedge(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	hang := func(string, string) error { <-release; return errDown }
	for _, l := range [][2]int{{1, 1}, {2, 1}, {3, 2}} {
		x := newSet(t, l[0], l[1])
		s := open(t, x.mems, Options{Data: l[0], Parity: l[1], HedgeDelay: 20 * time.Millisecond})
		data := random(500_000)
		keys := []string{"data/a", "keys/a", "config"}
		for _, k := range keys {
			put(t, s, k, data)
		}
		x.mems[0].SetHook(hang)
		start := time.Now()
		for _, k := range keys {
			for _, b := range []*Spread{s, open(t, x.mems, s.o)} {
				got, err := b.Get(ctx, k, 10, 1000)
				if err != nil || !bytes.Equal(got, data[10:1010]) {
					t.Fatal(k, err)
				}
			}
		}
		if _, err := listSizes(s); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Get(ctx, "keys/missing", 0, -1); err == nil || errors.Is(err, storage.ErrNotExist) {
			t.Fatal(err)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Fatalf("took %v", d)
		}
	}
}

func TestRequestCounts(t *testing.T) {
	x := newSet(t, 3, 2)
	var mu sync.Mutex
	gets := make([]int, 5)
	for i, m := range x.mems {
		m.SetHook(func(op, _ string) error {
			if op == "get" || op == "stat" {
				mu.Lock()
				gets[i]++
				mu.Unlock()
			}
			return nil
		})
	}
	data := random(3_000_000)
	put(t, x.s, "data/a", data)
	S := x.s.layout("data/a").shardLen(int64(len(data)))
	expect := func(s *Spread, off, n int64, want ...int) {
		t.Helper()
		clear(gets)
		got, err := s.Get(ctx, "data/a", off, n)
		if err != nil || !bytes.Equal(got, data[off:off+n]) {
			t.Fatal(err)
		}
		if fmt.Sprint(gets) != fmt.Sprint(want) {
			t.Fatalf("range %d+%d: requests %v, want %v", off, n, gets, want)
		}
	}
	expect(x.s, 5, 100, 1, 0, 0, 0, 0)
	expect(x.s, S+5, 100, 0, 1, 0, 0, 0)
	expect(x.s, 2*S-5, 10, 0, 1, 1, 0, 0)
	expect(x.s, 0, int64(len(data)), 1, 1, 1, 0, 0)
	// A cold cache costs one header read.
	fresh := open(t, x.mems, x.s.o)
	expect(fresh, 2*S+5, 100, 1, 0, 1, 0, 0)
	expect(fresh, 2*S+5, 100, 0, 0, 1, 0, 0)
	// Preference decides which parity member helps rebuild.
	x.mems[0].SetHook(down)
	pref := open(t, x.mems, Options{Data: 3, Parity: 2, ReadPreference: []int{4, 2, 1}})
	expect(pref, 5, 100, 0, 1, 1, 0, 2)
}

// The weights are part of the stored format and must never change.
func TestTrailerWeights(t *testing.T) {
	for _, c := range []struct {
		data, n int
		want    string
	}{{2, 3, "[0 1 4]"}, {3, 5, "[0 1 5 14 25]"}} {
		w, _ := trailerWeights(c.data, c.n)
		if got := fmt.Sprint(w); got != c.want {
			t.Errorf("%d of %d: %s", c.data, c.n, got)
		}
	}
	for _, c := range [][2]int{{2, 3}, {3, 5}, {4, 6}, {10, 14}} {
		w, _ := trailerWeights(c[0], c[1])
		t.Logf("%d of %d: max trailer %d bytes", c[0], c[1], int64(c[0])*w[len(w)-1])
	}
}
