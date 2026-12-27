package ntfs

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"
	"time"

	"stowaway/internal/ntfs/ntfstest"
)

type (
	file2 = ntfstest.File
	name2 = ntfstest.Name
)

func names(list []Entry) string {
	var s []string
	for _, e := range list {
		s = append(s, fmt.Sprintf("%s=%d", e.Name, e.Size))
	}
	return strings.Join(s, " ")
}

func sample() []byte {
	day := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	one := func(parent uint32, name string) []name2 { return []name2{{Parent: parent, Name: name}} }
	return ntfstest.Image([]file2{
		{Names: one(5, "Users"), Dir: true, Security: 7},                                                // 16
		{Names: one(16, "Zoë 🐟"), Dir: true},                                                            // 17
		{Names: one(17, "big.bin"), Size: 5 << 40, Modified: day, Attrs: 0x40022, StreamToo: true},      // 18
		{Names: one(17, "small.txt"), Size: 300, Resident: true},                                        // 19
		{Names: append(one(17, "long name.txt"), name2{Parent: 17, Name: "LONGNA~1.TXT", Short: true})}, // 20
		{Names: append(one(17, "twice"), name2{Parent: 16, Name: "again"}), Size: 9},                    // 21
		{Names: one(17, "gone"), Size: 1, Deleted: true},                                                // 22
		{Names: one(17, "torn"), Size: 1, Torn: true},                                                   // 23
		{Names: one(16, "split"), Size: 77, Split: true},                                                // 24
		{Names: one(16, "link"), Dir: true, Tag: 0xA0000003},                                            // 25
		{Names: one(25, "behind the link"), Size: 1},                                                    // 26
		{Names: one(18, "in a file"), Size: 1},                                                          // 27
		{Names: one(16, "Case"), Dir: true},                                                             // 28
		{Names: one(16, "case"), Dir: true},                                                             // 29
		{Names: one(28, "upper"), Size: 1},                                                              // 30
		{Names: one(29, "lower"), Size: 1},                                                              // 31
	}, 6)
}

func TestFoldersInEachOther(t *testing.T) {
	x, err := Read(t.Context(), bytes.NewReader(ntfstest.Image([]file2{
		{Names: []name2{{Parent: 5, Name: "a"}, {Parent: 17, Name: "a"}}, Dir: true},
		{Names: []name2{{Parent: 16, Name: "b"}}, Dir: true},
	}, 1)))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := x.Reader().List(`a\b\a`); ok || x.Files() != 2 {
		t.Error("a folder is in itself")
	}
}

func check(t *testing.T, x *Index) {
	t.Helper()
	r := x.Reader()
	for path, want := range map[string]string{
		`\`:                "Users=0",
		`\Users`:           "Zoë 🐟=0 again=9 split=77 link=0 Case=0 case=0",
		`\users\zoË 🐟\`:    "big.bin=5497558138880 small.txt=300 long name.txt=0 twice=9",
		`\Users\Case`:      "upper=1",
		`\Users\case`:      "lower=1",
		`\Users\link`:      "?",
		`\Users\split`:     "?",
		`\Users\none\more`: "?",
	} {
		list, ok := r.List(path)
		got := map[string]bool{}
		for _, s := range list {
			got[fmt.Sprintf("%s=%d", s.Name, s.Size)] = true
		}
		n := 0
		for g := range got {
			if strings.Contains(" "+want+" ", " "+g+" ") {
				n++
			}
		}
		if want == "?" {
			if ok {
				t.Errorf("%s: known", path)
			}
		} else if !ok || n != len(list) || len(names(list)) != len(want) {
			t.Errorf("%s: %v %s", path, ok, names(list))
		}
	}
	list, _ := r.List(`\Users\Zoë 🐟`)
	for _, e := range list {
		if e.Name == "big.bin" && (e.Attrs != 0x22 || e.Modified != 134221104000000000 || e.ID != 3<<48|18) {
			t.Errorf("%+v", e)
		}
	}
	if r.Permissions(`\Users`) != 7 || r.Permissions(`\`) != 6 || r.Permissions(`\none`) != 0 {
		t.Error("permissions")
	}
	if x.Skipped != 1 {
		t.Errorf("%d skipped", x.Skipped)
	}
}

func TestRead(t *testing.T) {
	x, err := Read(t.Context(), bytes.NewReader(sample()))
	if err != nil {
		t.Fatal(err)
	}
	check(t, x)

	var b bytes.Buffer
	if err := x.write(&b); err != nil {
		t.Fatal(err)
	}
	whole := bytes.Clone(b.Bytes())
	y, err := readIndex(bufio.NewReader(&b))
	if err != nil || !reflect.DeepEqual(x.files, y.files) {
		t.Fatal(err)
	}
	check(t, y)
	for _, n := range []int{0, 10, 40, 60, len(whole) / 2, len(whole) - 1} {
		if _, err := readIndex(bufio.NewReader(bytes.NewReader(whole[:n]))); err == nil {
			t.Errorf("%d bytes were enough", n)
		}
	}
}

func TestMany(t *testing.T) {
	files := []file2{{Names: []name2{{Parent: 5, Name: "d"}}, Dir: true}}
	want := int64(0)
	for i := range 20000 { // more than one piece
		files = append(files, file2{Names: []name2{{Parent: 16, Name: fmt.Sprint("f", i)}}, Size: int64(i), Split: i%50 == 0})
		want += int64(i)
	}
	x, err := Read(t.Context(), bytes.NewReader(ntfstest.Image(files, 1)))
	if err != nil {
		t.Fatal(err)
	}
	list, _ := x.Reader().List(`d`)
	got, seen := int64(0), map[string]bool{}
	for _, e := range list {
		got += e.Size
		seen[e.Name] = true
	}
	if got != want || len(seen) != 20000 || len(list) != 20000 {
		t.Errorf("%d bytes in %d files, not %d", got, len(list), want)
	}
}

type failing struct{ *bytes.Reader }

func (f failing) ReadAt(b []byte, off int64) (int, error) {
	if len(b) > 100<<10 {
		return 0, errors.New("bad sector")
	}
	return f.Reader.ReadAt(b, off)
}

func TestReadFails(t *testing.T) {
	img := sample()
	if _, err := Read(t.Context(), bytes.NewReader(make([]byte, 1<<20))); err == nil {
		t.Error("an empty drive")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Read(ctx, bytes.NewReader(img)); !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
	var files []file2
	for i := range 3000 {
		files = append(files, file2{Names: []name2{{Parent: 5, Name: fmt.Sprint(i)}}})
	}
	if _, err := Read(t.Context(), failing{bytes.NewReader(ntfstest.Image(files, 1))}); err == nil || !strings.Contains(err.Error(), "bad sector") {
		t.Error(err)
	}
}

// A damaged or hostile drive must not crash the program or use up its memory.
func TestDamaged(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	good := sample()
	for i := range 6000 {
		img := bytes.Clone(good)
		for range 1 + r.IntN(6) {
			at := 4*4096 + r.IntN(17*4096)
			switch r.IntN(4) {
			case 0:
				at = r.IntN(80)
			case 1: // the beginning of a record, where the structure is
				at = 4*4096 + 1024*r.IntN(60) + r.IntN(400)
			}
			img[at] = byte(r.Uint32())
		}
		x, err := Read(t.Context(), bytes.NewReader(img[:len(img)-r.IntN(2)*r.IntN(len(img))]))
		if err != nil {
			continue
		}
		rd := x.Reader()
		var walk func(path string, depth int)
		walk = func(path string, depth int) {
			list, _ := rd.List(path)
			for _, e := range list {
				if depth < 6 {
					walk(path+`\`+e.Name, depth+1)
				}
			}
		}
		walk("", 0)
		if i%10 == 0 {
			var b bytes.Buffer
			x.write(&b)
			raw := b.Bytes()
			for range 4 {
				raw[r.IntN(len(raw))] = byte(r.Uint32())
			}
			copy(raw, wireMagic)
			if y, err := readIndex(bufio.NewReader(bytes.NewReader(raw))); err == nil {
				y.Reader().List(`Users`)
			}
		}
	}
}
