package migrate

import (
	"context"
	"slices"
	"strings"
	"testing"

	"stowaway/internal/storage"
)

func TestExtras(t *testing.T) {
	ctx := context.Background()
	src, dst := source(t), storage.NewMem()
	if _, err := Copy(ctx, src, dst, Options{}); err != nil {
		t.Fatal(err)
	}
	if got, err := Extras(ctx, src, dst); err != nil || len(got) != 0 {
		t.Fatal(got, err)
	}
	for _, key := range []string{"config", "snapshots/s1", "index/i1", pack("one")} {
		if err := src.Delete(ctx, key); err != nil {
			t.Fatal(err)
		}
	}
	put(t, dst, "locks/l", "someone")
	got, err := Extras(ctx, src, dst)
	if want := []string{"snapshots/s1", "index/i1", pack("one")}; err != nil || !slices.Equal(got, want) {
		t.Fatalf("%v, want %v (%v)", got, want, err)
	}
}

func TestVerifyReplacesDamage(t *testing.T) {
	ctx := context.Background()
	src, dst := source(t), storage.NewMem()
	if _, err := Copy(ctx, src, dst, Options{}); err != nil {
		t.Fatal(err)
	}
	put(t, dst, pack("one"), "0ne") // same size, so Copy does not see it
	if res, err := Copy(ctx, src, dst, Options{}); err != nil || res.Copied != 0 {
		t.Fatal(res, err)
	}
	put(t, dst, "index/i1", "rotten")
	res, err := Verify(ctx, src, dst, 1<<30, nil)
	if err != nil || !slices.Equal(res.Replaced, []string{pack("one")}) || len(res.Failed) != 0 {
		t.Fatalf("sample: %+v %v", res, err)
	}
	res, err = Verify(ctx, src, dst, 0, nil)
	if err != nil || !slices.Equal(res.Replaced, []string{"index/i1"}) {
		t.Fatalf("all: %+v %v", res, err)
	}
	if res, err = Verify(ctx, src, dst, 0, nil); err != nil || len(res.Replaced) != 0 {
		t.Fatalf("again: %+v %v", res, err)
	}
	if res, err = Verify(ctx, src, dst, 1, nil); err != nil || res.Objects != 1 {
		t.Fatalf("small sample: %+v %v", res, err)
	}

	put(t, dst, pack("two"), "tw0")
	put(t, src, pack("two"), "2wo")
	res, err = Verify(ctx, src, dst, 0, nil)
	if err != nil || len(res.Failed) != 1 || !strings.Contains(res.Failed[0], "damaged") {
		t.Fatalf("both damaged: %+v %v", res, err)
	}
}
