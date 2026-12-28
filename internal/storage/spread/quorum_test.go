package spread

// Exhaustive simulation of members being unavailable in every way.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"stowaway/internal/storage"
)

var simLayouts = [][2]int{{1, 1}, {2, 1}, {1, 2}, {3, 2}}

// The ways a member can be unavailable.
const (
	erroring = iota
	hanging  // ignores its context, like a stuck network share
	emptied  // replaced by an empty store
)

type outage struct{ member, way int }

// outages returns every set of up to k of n members, each failing in every one
// of the given ways.
func outages(n, k int, ways ...int) [][]outage {
	out := [][]outage{nil}
	for m := range n {
		for _, base := range out {
			if len(base) == k {
				continue
			}
			for _, w := range ways {
				out = append(out, append(slices.Clone(base), outage{m, w}))
			}
		}
	}
	return out
}

// apply takes members away and returns them to what they were.
func apply(t *testing.T, mems []*storage.Mem, set []outage) (view []*storage.Mem, restore func()) {
	release := make(chan struct{})
	view = slices.Clone(mems)
	for _, o := range set {
		switch o.way {
		case erroring:
			view[o.member].SetHook(down)
		case hanging:
			view[o.member].SetHook(func(string, string) error { <-release; return errDown })
		case emptied:
			view[o.member] = storage.NewMem()
		}
	}
	return view, func() {
		close(release)
		for _, m := range mems {
			m.SetHook(nil)
		}
	}
}

// openSim is open without the extra time for a transfer's size, so that members
// that never answer are given up quickly.
func openSim(t *testing.T, mems []*storage.Mem, o Options) *Spread {
	t.Helper()
	s := open(t, mems, o)
	s.minRate = 1 << 40
	return s
}

func simOptions(l [2]int) Options {
	return Options{Data: l[0], Parity: l[1], HedgeDelay: 2 * time.Millisecond, MemberTimeout: 300 * time.Millisecond}
}

func newSim(t *testing.T, l [2]int) set {
	t.Helper()
	x := newSet(t, l[0], l[1])
	return set{openSim(t, x.mems, simOptions(l)), x.mems}
}

// newCalmSim is for tests where no member hangs: a busy computer must not make
// one look unreachable.
func newCalmSim(t *testing.T, l [2]int) set {
	t.Helper()
	o := simOptions(l)
	o.MemberTimeout = time.Minute
	x := newSet(t, l[0], l[1])
	return set{open(t, x.mems, o), x.mems}
}

func objects(tag string) map[string][]byte {
	out := map[string][]byte{}
	for i, p := range []string{"data/", "index/", "keys/", "snapshots/", "locks/"} {
		out[p+tag] = random(1000*(i+1) + 7)
	}
	out["data/big"+tag] = random(200_001)
	return out
}

// check verifies that every accepted object is listed with its size, and read
// correctly when holders lets it be, and never reported as not existing.
func check(t *testing.T, what string, s *Spread, want map[string][]byte, readable func(key string) bool) {
	t.Helper()
	got, err := listSizes(s)
	if err != nil {
		t.Fatalf("%s: List: %v", what, err)
	}
	for key, data := range want {
		if n, ok := got[key]; !ok || n != int64(len(data)) {
			t.Fatalf("%s: listed %s as %d (%v), want %d", what, key, n, ok, len(data))
		}
		b, err := s.Get(ctx, key, 0, -1)
		switch {
		case err == nil && !bytes.Equal(b, data):
			t.Fatalf("%s: Get %s: wrong bytes", what, key)
		case errors.Is(err, storage.ErrNotExist):
			t.Fatalf("%s: Get %s: %v", what, key, err)
		case err != nil && readable(key):
			t.Fatalf("%s: Get %s: %v", what, key, err)
		}
		if _, err := s.Stat(ctx, key); errors.Is(err, storage.ErrNotExist) {
			t.Fatalf("%s: Stat %s: %v", what, key, err)
		}
	}
}

func always(string) bool { return true }

func TestSimUnavailable(t *testing.T) {
	for _, l := range simLayouts {
		x := newSim(t, l)
		want := objects("a")
		want["config"] = []byte("settings")
		for k, v := range want {
			put(t, x.s, k, v)
		}
		if got := min(x.s.o.MinWrite-1, l[1]); got != l[1] {
			t.Fatalf("%v: default list tolerance %d, want %d", l, got, l[1])
		}
		for _, set := range outages(len(x.mems), l[1], erroring, hanging, emptied) {
			view, restore := apply(t, x.mems, set)
			check(t, fmt.Sprint(l, set), openSim(t, view, x.s.o), want, always)
			// The long-lived instance has cached sizes and healed members.
			if !slices.ContainsFunc(set, func(o outage) bool { return o.way == emptied }) {
				check(t, fmt.Sprint(l, set, " warm"), x.s, want, always)
			}
			restore()
		}
		// One more than Parity: List must say so.
		for _, set := range outages(len(x.mems), l[1]+1, erroring, hanging, emptied) {
			// With every member replaced there is nothing left to notice by.
			if len(set) <= l[1] || (len(set) == len(x.mems) && !slices.ContainsFunc(set, func(o outage) bool { return o.way != emptied })) {
				continue
			}
			view, restore := apply(t, x.mems, set)
			o := x.s.o
			o.MemberTimeout = 25 * time.Millisecond // errors are expected here
			s := openSim(t, view, o)
			if got, err := listSizes(s); err == nil {
				t.Fatalf("%v %v: listed %d objects", l, set, len(got))
			}
			for _, k := range []string{"data/a", "keys/a", "config"} {
				v := want[k]
				b, err := s.Get(ctx, k, 0, -1)
				if err == nil && !bytes.Equal(b, v) {
					t.Fatalf("%v %v: wrong bytes for %s", l, set, k)
				}
				// Data members lacking a shard would be proof; here no more
				// than Parity+1 are away and none of those may count.
				if errors.Is(err, storage.ErrNotExist) {
					t.Fatalf("%v %v: %s: %v", l, set, k, err)
				}
			}
			restore()
		}
	}
}

func TestSimWritesDuringOutage(t *testing.T) {
	for _, l := range simLayouts {
		probe := newSim(t, l)
		spare := len(probe.mems) - probe.s.o.MinWrite
		aways := outages(len(probe.mems), spare, erroring)
		if spare > 0 {
			aways = append(aways, []outage{{0, hanging}})
		}
		for _, away := range aways {
			if len(away) == 0 {
				continue
			}
			x := newSim(t, l)
			var mu sync.Mutex
			degraded := map[string]bool{}
			x.s.o.OnDegraded = func(_ int, op, key string, _ error) {
				mu.Lock()
				if op == "put" {
					degraded[key] = true
				}
				mu.Unlock()
			}
			old := objects("old")
			old["config"] = []byte("settings")
			for k, v := range old {
				put(t, x.s, k, v)
			}
			late := objects("late")
			_, restore := apply(t, x.mems, away)
			start := time.Now()
			for k, v := range late {
				put(t, x.s, k, v)
				if !degraded[k] {
					t.Fatalf("%v %v: %s written degraded without notice", l, away, k)
				}
			}
			restore()
			if d := time.Since(start); d > 10*time.Second {
				t.Fatalf("writes took %v", d)
			}
			all := map[string][]byte{}
			for _, m := range []map[string][]byte{old, late} {
				for k, v := range m {
					all[k] = v
				}
			}
			// The members come back, others go away, and nothing is healed.
			// Hanging members are covered by TestSimUnavailable.
			for _, set := range outages(len(x.mems), l[1], erroring, emptied) {
				view, restore := apply(t, x.mems, set)
				readable := func(key string) bool {
					holders := 0
					for m := range len(x.mems) {
						lacks := strings.HasSuffix(key, "late") && slices.ContainsFunc(away, func(o outage) bool { return o.member == m })
						if !lacks && !slices.ContainsFunc(set, func(o outage) bool { return o.member == m }) {
							holders++
						}
					}
					return holders >= x.s.layout(key).data
				}
				check(t, fmt.Sprint(l, " away ", away, " then ", set), openSim(t, view, x.s.o), all, readable)
				restore()
			}
		}
	}
}

// With a member that never answers, every operation still ends.
func TestSimHangingMemberIsBounded(t *testing.T) {
	for _, l := range simLayouts {
		x := newSim(t, l)
		put(t, x.s, "config", []byte("settings"))
		put(t, x.s, "data/a", random(100_000))
		_, restore := apply(t, x.mems, []outage{{0, hanging}})
		start := time.Now()
		err := x.s.Put(ctx, "data/b", random(100_000))
		if (err == nil) != (x.s.o.MinWrite < len(x.mems)) || errors.Is(err, storage.ErrPermanent) {
			t.Fatalf("%v: Put: %v", l, err)
		}
		if err := x.s.Delete(ctx, "data/a"); err == nil || errors.Is(err, storage.ErrPermanent) {
			t.Fatalf("%v: Delete: %v", l, err)
		}
		if _, err := x.s.Health(ctx); err != nil {
			t.Fatalf("%v: Health: %v", l, err)
		}
		if _, err := x.s.Heal(ctx, HealOptions{Verify: true}); err != nil {
			t.Fatalf("%v: Heal: %v", l, err)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Fatalf("%v: took %v", l, d)
		}
		cctx, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
		if err := x.s.Put(cctx, "data/c", []byte("x")); x.s.o.MinWrite == len(x.mems) && !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("%v: cancelled Put: %v", l, err)
		}
		cancel()
		restore()
	}
}

func TestSimNewSet(t *testing.T) {
	x := newCalmSim(t, [2]int{2, 1})
	if got, err := listSizes(x.s); err != nil || len(got) != 0 {
		t.Fatal(got, err)
	}
	if _, err := x.s.Get(ctx, "config", 0, -1); !errors.Is(err, storage.ErrNotExist) {
		t.Fatal(err)
	}
	x.mems[0].SetHook(down)
	if _, err := listSizes(x.s); err == nil {
		t.Fatal("listed a set with no config and a member down")
	}
}

// config is what marks a member as healed, so it comes last and not at all if
// anything else could not be restored.
func TestHealRestoresConfigLast(t *testing.T) {
	for _, l := range simLayouts {
		x := newCalmSim(t, l)
		put(t, x.s, "config", []byte("settings"))
		for k, v := range objects("a") {
			put(t, x.s, k, v)
		}
		has := func() bool { _, err := x.mems[0].Stat(ctx, "config"); return err == nil }

		x.mems[0] = storage.NewMem()
		var puts []string
		x.mems[0].SetHook(func(op, key string) error {
			if op == "put" {
				puts = append(puts, key)
				if key == "snapshots/a" {
					return errDown
				}
			}
			return nil
		})
		s := open(t, x.mems, x.s.o)
		rep, err := s.Heal(ctx, HealOptions{})
		if err != nil || len(rep.Failed) != 2 || slices.Contains(puts, "config") || has() {
			t.Fatalf("%v: %+v %v, wrote %v", l, rep, err, puts)
		}
		x.mems[0].SetHook(func(op, key string) error {
			if op == "put" {
				puts = append(puts, key)
			}
			return nil
		})
		puts = nil
		if rep, err = s.Heal(ctx, HealOptions{}); err != nil || len(rep.Failed) != 0 || !has() {
			t.Fatalf("%v: %+v %v", l, rep, err)
		}
		if puts[len(puts)-1] != "config" {
			t.Fatalf("%v: wrote %v", l, puts)
		}

		// With a member unreachable there is no telling what is missing.
		x.mems[0] = storage.NewMem()
		x.mems[1].SetHook(down)
		rep, err = open(t, x.mems, x.s.o).Heal(ctx, HealOptions{})
		if err != nil || has() {
			t.Fatalf("%v: %+v %v", l, rep, err)
		}
		x.mems[1].SetHook(nil)
	}
}

// Of two writes in quick succession the second is the newer one.
func TestQuickRewrites(t *testing.T) {
	x := newCalmSim(t, [2]int{2, 1})
	for i := range 200 {
		put(t, x.s, "config", []byte("older"))
		x.mems[i%3].SetHook(down)
		put(t, x.s, "config", []byte("newer"))
		x.mems[i%3].SetHook(nil)
		if got, err := x.s.Get(ctx, "config", 0, -1); err != nil || string(got) != "newer" {
			t.Fatalf("round %d: %q %v", i, got, err)
		}
	}
}

// A member that missed a write and answers first does not win over the others,
// however slow they are.
func TestSlowMembersHaveTheNewest(t *testing.T) {
	for _, l := range simLayouts {
		x := newCalmSim(t, l)
		n := len(x.mems)
		behind := n - x.s.o.MinWrite // how many may miss a write
		for _, key := range []string{"config", "locks/a"} {
			put(t, x.s, "config", []byte("older"))
			put(t, x.s, key, []byte("older"))
			for _, m := range x.mems[:behind] {
				m.SetHook(down)
			}
			put(t, x.s, key, []byte("newer"))
			for i, m := range x.mems {
				m.SetHook(nil)
				if i >= behind {
					m.SetHook(func(string, string) error { time.Sleep(20 * x.s.o.HedgeDelay); return nil })
				}
			}
			if got, err := x.s.Get(ctx, key, 0, -1); err != nil || string(got) != "newer" {
				t.Fatalf("%v %s: %q %v", l, key, got, err)
			}
			for _, m := range x.mems {
				m.SetHook(nil)
			}
		}
	}
}

// The remains of a write that never reached quorum do not keep a replaced
// member from being healed.
func TestHealIgnoresFailedWrites(t *testing.T) {
	x := newCalmSim(t, [2]int{3, 2})
	put(t, x.s, "config", []byte("settings"))
	for _, m := range []int{1, 2, 3, 4} {
		x.mems[m].SetHook(func(op, _ string) error {
			if op == "put" {
				return errDown
			}
			return nil
		})
	}
	if err := x.s.Put(ctx, "data/partial", random(1000)); err == nil {
		t.Fatal("Put succeeded")
	}
	for _, m := range x.mems {
		m.SetHook(nil)
	}
	x.mems[1] = storage.NewMem()
	rep, err := open(t, x.mems, x.s.o).Heal(ctx, HealOptions{})
	if err != nil || len(rep.Unrecoverable) != 1 || len(rep.Failed) != 0 {
		t.Fatalf("%+v %v", rep, err)
	}
	if _, err := x.mems[1].Stat(ctx, "config"); err != nil {
		t.Fatal("member not healed:", err)
	}
}

// A replaced member is empty and so the first to answer. The others, which have
// everything to list, must still get their time.
func TestHealWaitsForFullMembers(t *testing.T) {
	for _, l := range simLayouts {
		x := newCalmSim(t, l)
		put(t, x.s, "config", []byte("settings"))
		for k, v := range objects("a") {
			put(t, x.s, k, v)
		}
		x.mems[0] = storage.NewMem()
		for _, m := range x.mems[1:] {
			m.SetHook(func(op, _ string) error {
				if op == "list" {
					time.Sleep(50 * x.s.o.HedgeDelay)
				}
				return nil
			})
		}
		s := open(t, x.mems, x.s.o)
		health, err := s.Health(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for m, h := range health {
			if !h.Reachable {
				t.Errorf("%v: Health: member %d: %v", l, m, h.Err)
			}
		}
		rep, err := s.Heal(ctx, HealOptions{})
		if err != nil || len(rep.Unreachable) > 0 || len(rep.Failed) > 0 {
			t.Errorf("%v: Heal: %+v %v", l, rep, err)
		}
		if _, err := x.mems[0].Stat(ctx, "config"); err != nil {
			t.Errorf("%v: not marked as healed: %v", l, err)
		}
	}
}
