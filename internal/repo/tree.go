package repo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"stowaway/internal/crypto"
)

// stamp is a time as [seconds, nanoseconds] since 1970. Unlike a single 64-bit
// nanosecond count it holds the odd dates that real file systems contain.
type stamp [2]int64

func toStamp(t time.Time) stamp {
	if t.IsZero() {
		return stamp{}
	}
	return stamp{t.Unix(), int64(t.Nanosecond())}
}

func (s stamp) time() time.Time {
	if s == (stamp{}) {
		return time.Time{}
	}
	return time.Unix(s[0], s[1])
}

// node is one directory entry inside a tree blob.
type node struct {
	Name    string `json:"n"`
	RawName []byte `json:"rn,omitempty"` // set when the name is not valid UTF-8
	Type    string `json:"t"`
	Mode    uint32 `json:"m,omitempty"` // Unix permission bits
	Attrs   uint32 `json:"a,omitempty"` // Windows file attributes
	UID     uint32 `json:"u,omitempty"`
	GID     uint32 `json:"g,omitempty"`
	Size    int64  `json:"s,omitempty"`
	MTime   stamp  `json:"mt,omitzero"`
	CTime   stamp  `json:"ct,omitzero"` // change time: detects edits that keep the mtime
	BTime   stamp  `json:"bt,omitzero"` // creation time
	Inode   uint64 `json:"i,omitempty"`

	Target    string `json:"l,omitempty"` // symlink target
	RawTarget []byte `json:"rl,omitempty"`

	Content []crypto.ID `json:"c,omitempty"` // file: its chunks in order
	Subtree crypto.ID   `json:"d,omitzero"`  // directory: its tree
	Stale   bool        `json:"stale,omitempty"`
}

func (n *node) name() string {
	if n.RawName != nil {
		return string(n.RawName)
	}
	return n.Name
}

func (n *node) setName(s string) {
	n.Name, n.RawName = s, nil
	if !utf8.ValidString(s) {
		n.Name, n.RawName = jsonString(s), []byte(s)
	}
}

func (n *node) target() string {
	if n.RawTarget != nil {
		return string(n.RawTarget)
	}
	return n.Target
}

func (n *node) setTarget(s string) {
	n.Target, n.RawTarget = s, nil
	if !utf8.ValidString(s) {
		n.Target, n.RawTarget = jsonString(s), []byte(s)
	}
}

// jsonString is s as it looks after a trip through JSON.
func jsonString(s string) string { return string([]rune(s)) }

func (n *node) entry(parent string) Entry {
	return Entry{Name: n.name(), Path: path.Join(parent, n.name()), Type: n.Type, Size: n.Size,
		ModTime: n.MTime.time(), Mode: n.Mode, LinkTarget: n.target(), Stale: n.Stale}
}

// tree is a directory listing. A large one is stored as a list of parts, which
// are chunks of its JSON, so that one new file in a huge directory does not
// store the whole listing again.
type tree struct {
	Nodes []*node     `json:"nodes,omitempty"` // sorted by name
	Parts []crypto.ID `json:"parts,omitempty"`
}

const splitTreeAbove = 4 << 20

func (t *tree) find(name string) *node {
	if t == nil {
		return nil
	}
	i := sort.Search(len(t.Nodes), func(i int) bool { return t.Nodes[i].name() >= name })
	if i < len(t.Nodes) && t.Nodes[i].name() == name {
		return t.Nodes[i]
	}
	return nil
}

func (s *saver) saveTree(nodes []*node) (crypto.ID, error) {
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].name() < nodes[j].name() })
	id, err := s.storeTree(nodes)
	if err == nil && s.listings != nil {
		names := namesOf(nodes)
		s.mu.Lock()
		s.listings[id] = names
		s.mu.Unlock()
	}
	return id, err
}

func (s *saver) storeTree(nodes []*node) (crypto.ID, error) {
	js, err := json.Marshal(tree{Nodes: nodes})
	if err != nil {
		return crypto.ID{}, err
	}
	if len(js) <= splitTreeAbove {
		return s.save(crypto.Tree, js)
	}
	var parts []crypto.ID
	for c := s.r.chunks.reader(bytes.NewReader(js)); ; {
		chunk, err := c.next()
		if err == io.EOF {
			break
		} else if err != nil {
			return crypto.ID{}, err
		}
		id, err := s.save(crypto.Tree, chunk)
		if err != nil {
			return crypto.ID{}, err
		}
		parts = append(parts, id)
	}
	if js, err = json.Marshal(tree{Parts: parts}); err != nil {
		return crypto.ID{}, err
	}
	return s.save(crypto.Tree, js)
}

// loadTree reads a directory listing. For a split one, Parts stays set.
func (r *Repo) loadTree(ctx context.Context, idx *index, id crypto.ID) (*tree, error) {
	js, err := r.loadBlob(ctx, idx, crypto.Tree, id)
	if err != nil {
		return nil, err
	}
	t := new(tree)
	if err := json.Unmarshal(js, t); err != nil {
		return nil, fmt.Errorf("directory listing %s: %w", id.Short(), err)
	}
	if t.Parts != nil {
		parts := t.Parts
		var all []byte
		for _, p := range parts {
			b, err := r.loadBlob(ctx, idx, crypto.Tree, p)
			if err != nil {
				return nil, err
			}
			all = append(all, b...)
		}
		t = new(tree)
		if err := json.Unmarshal(all, t); err != nil {
			return nil, fmt.Errorf("directory listing %s: %w", id.Short(), err)
		}
		t.Parts = parts
	}
	for _, n := range t.Nodes {
		if n == nil || !safeName(n.name()) {
			return nil, fmt.Errorf("directory listing %s holds an invalid name", id.Short())
		}
	}
	return t, nil
}

// safeName rejects names that could leave their directory when restored.
// Characters that only Windows forbids are checked when restoring there.
func safeName(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] == '/' || s[i] == 0 {
			return false
		}
	}
	return true
}

// errStopWalk ends a walk early without an error.
var errStopWalk = errors.New("stop")

// walkTree calls fn for every node below id, parents before children. If fn
// returns false for a directory, its contents are skipped.
func (r *Repo) walkTree(ctx context.Context, idx *index, id crypto.ID, dir string, fn func(dir string, n *node) (bool, error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	t, err := r.loadTree(ctx, idx, id)
	if err != nil {
		return fmt.Errorf("%s: %w", dir, err)
	}
	for _, n := range t.Nodes {
		into, err := fn(dir, n)
		if err != nil {
			return err
		}
		if into && n.Type == TypeDir {
			if err := r.walkTree(ctx, idx, n.Subtree, path.Join(dir, n.name()), fn); err != nil {
				return err
			}
		}
	}
	return nil
}

// lookupIn finds the node at a path of a snapshot. If the system it is from does
// not care about case, neither does this, unless that would be ambiguous.
func (r *Repo) lookupIn(ctx context.Context, idx *index, s *Snapshot, p string) (*node, error) {
	return r.lookup(ctx, idx, s.Tree, p, s.OS == "windows" || s.OS == "darwin")
}

// lookup finds the node at a snapshot path. The root yields a synthetic node.
func (r *Repo) lookup(ctx context.Context, idx *index, root crypto.ID, p string, anyCase bool) (*node, error) {
	cur := &node{Name: "/", Type: TypeDir, Subtree: root}
	for _, seg := range splitPath(p) {
		if cur.Type != TypeDir {
			return nil, fmt.Errorf("%s: %w", p, ErrNotFound)
		}
		t, err := r.loadTree(ctx, idx, cur.Subtree)
		if err != nil {
			return nil, err
		}
		next := t.find(seg)
		if strings.ContainsRune(seg, utf8.RuneError) {
			// The name may have been through JSON, which cannot carry every name.
			for _, n := range t.Nodes {
				if n.RawName == nil || n.Name != seg {
					continue
				}
				if next != nil {
					return nil, fmt.Errorf("%s: several files here have names that look like this; use the folder instead", p)
				}
				next = n
			}
		}
		if next == nil && anyCase {
			key := foldCase(seg)
			for _, n := range t.Nodes {
				if foldCase(n.name()) != key {
					continue
				}
				if next != nil {
					next = nil
					break
				}
				next = n
			}
		}
		if next == nil {
			return nil, fmt.Errorf("%s: %w", p, ErrNotFound)
		}
		cur = next
	}
	return cur, nil
}
