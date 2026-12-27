package migrate

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"

	"stowaway/internal/storage"
)

// Extras lists the objects of dst that src does not have, in an order in which
// they can be deleted: nothing goes before what refers to it.
func Extras(ctx context.Context, src, dst storage.Backend) ([]string, error) {
	// dst first: an object that arrives meanwhile is then never an extra.
	to, err := list(ctx, dst)
	if err != nil {
		return nil, err
	}
	from, err := list(ctx, src)
	if err != nil {
		return nil, err
	}
	extras := []string{}
	for key := range to {
		if _, ok := from[key]; !ok && key != configKey {
			extras = append(extras, key)
		}
	}
	slices.SortFunc(extras, func(a, b string) int {
		if d := group(b) - group(a); d != 0 {
			return d
		}
		return strings.Compare(a, b)
	})
	return extras, nil
}

// VerifyResult says what Verify found.
type VerifyResult struct {
	Objects  int      `json:"objects"` // read at the copy
	Bytes    int64    `json:"bytes"`
	Replaced []string `json:"replaced,omitempty"` // damaged at the copy, and written again
	Failed   []string `json:"failed,omitempty"`   // damaged and could not be replaced, with the reason
}

// Verify reads what dst holds and replaces damaged objects by those of src. It
// reads packs at random until sample bytes are done; with sample <= 0 it reads
// everything, and compares what does not carry its own checksum with src.
func Verify(ctx context.Context, src, dst storage.Backend, sample int64, progress func(Progress)) (VerifyResult, error) {
	var res VerifyResult
	from, err := list(ctx, src)
	if err != nil {
		return res, err
	}
	to, err := list(ctx, dst)
	if err != nil {
		return res, err
	}
	var keys []string
	p := Progress{}
	for key, size := range to {
		if _, ok := from[key]; !ok || sample > 0 && !strings.HasPrefix(key, "data/") {
			continue
		}
		keys = append(keys, key)
		p.BytesTotal += size
	}
	slices.Sort(keys)
	rand.Shuffle(len(keys), func(i, j int) { keys[i], keys[j] = keys[j], keys[i] })
	p.ObjectsTotal = int64(len(keys))
	if sample > 0 {
		p.BytesTotal, p.ObjectsTotal = 0, 0
		for i, key := range keys {
			p.BytesTotal, p.ObjectsTotal = p.BytesTotal+to[key], p.ObjectsTotal+1
			if p.BytesTotal >= sample {
				keys = keys[:i+1]
				break
			}
		}
	}
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		data, err := dst.Get(ctx, key, 0, -1)
		if err == nil {
			res.Objects++
			res.Bytes += int64(len(data))
			if strings.HasPrefix(key, "data/") {
				err = verifyPack(key, data)
			} else {
				err = sameAt(ctx, src, key, data)
			}
		}
		if err != nil {
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			n, cerr := copyOne(ctx, src, dst, key)
			switch {
			case cerr != nil:
				res.Failed = append(res.Failed, fmt.Sprintf("%s: %v", key, cerr))
			case n >= 0:
				res.Replaced = append(res.Replaced, key)
			}
		}
		p.ObjectsDone++
		p.BytesDone += to[key]
		if progress != nil {
			progress(p)
		}
	}
	return res, nil
}

func sameAt(ctx context.Context, src storage.Backend, key string, data []byte) error {
	want, err := src.Get(ctx, key, 0, -1)
	if err != nil {
		return err
	}
	if !bytes.Equal(want, data) {
		return fmt.Errorf("%s differs", key)
	}
	return nil
}
