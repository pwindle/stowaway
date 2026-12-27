// Command go-template is a minimal Stowaway storage plugin that keeps objects
// as files in a folder. Copy it and replace the functions in the store section
// with calls to your service. The protocol is described in docs/PLUGINS.md.
//
// Settings: command = the built program, config = {"root": "/path/to/folder"}.
//
// A store held in memory would not work: the host runs several processes and
// restarts them, so objects must live somewhere they all share.
package main

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

type request struct {
	Op     string `json:"op"`
	Key    string `json:"key"`
	Prefix string `json:"prefix"`
	Offset int64  `json:"offset"`
	Length int64  `json:"length"`
	Size   int64  `json:"size"` // length of the body that follows
	Config struct {
		Root string `json:"root"`
	} `json:"config"`
}

type object struct {
	Key   string `json:"key,omitempty"`
	Size  int64  `json:"size"`
	MTime int64  `json:"mtime"`
}

type reply map[string]any

// codedError carries one of the protocol's error codes. Errors without one are
// reported as "temporary".
type codedError struct{ code, msg string }

func (e codedError) Error() string { return e.msg }

var (
	in   = bufio.NewReader(os.Stdin)
	out  = bufio.NewWriter(os.Stdout) // only frames go to stdout; log to stderr
	root string
)

func main() {
	for {
		var n uint32
		if binary.Read(in, binary.BigEndian, &n) != nil || n > 1<<20 {
			return // the host has gone away
		}
		header := make([]byte, n)
		var req request
		if _, err := io.ReadFull(in, header); err != nil || json.Unmarshal(header, &req) != nil {
			return
		}
		body := make([]byte, req.Size) // always consume the body before replying
		if _, err := io.ReadFull(in, body); err != nil {
			return
		}
		if err := handle(req, body); err != nil {
			code := "temporary"
			var c codedError
			if errors.As(err, &c) {
				code = c.code
			} else if errors.Is(err, fs.ErrNotExist) {
				code = "not_exist"
			}
			send(reply{"ok": false, "code": code, "error": err.Error()}, nil)
		}
		if req.Op == "close" {
			return
		}
	}
}

func send(h reply, body []byte) error {
	raw, err := json.Marshal(h)
	if err != nil {
		return err
	}
	binary.Write(out, binary.BigEndian, uint32(len(raw)))
	out.Write(raw)
	out.Write(body)
	return out.Flush()
}

func handle(req request, body []byte) error {
	switch req.Op {
	case "init":
		if root = req.Config.Root; root == "" {
			return codedError{"permanent", `config needs "root"`}
		}
		if err := os.MkdirAll(root, 0o700); err != nil {
			return codedError{"permanent", err.Error()}
		}
		return send(reply{"ok": true, "protocol": 1, "name": "go-folder"}, nil)
	case "put":
		if err := put(req.Key, body); err != nil {
			return err
		}
	case "get":
		return get(req.Key, req.Offset, req.Length)
	case "stat":
		o, err := stat(req.Key)
		if err != nil {
			return err
		}
		return send(reply{"ok": true, "info": o}, nil)
	case "list":
		return list(req.Prefix)
	case "delete":
		path, err := pathOf(req.Key)
		if err != nil {
			return err
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	case "close":
	default:
		return codedError{"permanent", "unknown operation"}
	}
	return send(reply{"ok": true}, nil)
}

// --- store ---

// pathOf refuses keys that could leave the root.
func pathOf(key string) (string, error) {
	if !filepath.IsLocal(key) || strings.ContainsAny(key, `\~:`) {
		return "", codedError{"permanent", "invalid key"}
	}
	return filepath.Join(root, filepath.FromSlash(key)), nil
}

func stat(key string) (object, error) {
	path, err := pathOf(key)
	if err != nil {
		return object{}, err
	}
	fi, err := os.Stat(path)
	if err != nil {
		return object{}, err
	}
	if fi.IsDir() {
		return object{}, codedError{"not_exist", "no such object"}
	}
	return object{Size: fi.Size(), MTime: fi.ModTime().Unix()}, nil
}

// put is atomic: a temporary file is flushed to disk and then renamed.
func put(key string, data []byte) error {
	path, err := pathOf(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	// "~" cannot occur in a key, so listings can skip leftover temporaries.
	f, err := os.CreateTemp(filepath.Dir(path), "put-*~")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // fails harmlessly after the rename
	_, err = f.Write(data)
	err = errors.Join(err, f.Sync(), f.Close())
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func get(key string, offset, length int64) error {
	o, err := stat(key)
	if err != nil {
		return err
	}
	if length < 0 {
		length = o.Size - offset
	}
	if offset < 0 || length < 0 || length > o.Size-offset {
		return codedError{"range", "range outside the object"}
	}
	path, err := pathOf(key)
	if err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	data := make([]byte, length)
	if _, err := f.ReadAt(data, offset); err != nil && !(errors.Is(err, io.EOF) && length == 0) {
		return err
	}
	return send(reply{"ok": true, "size": length, "total": o.Size}, data)
}

// list sends batches and then "done". Any error aborts: never skip silently.
func list(prefix string) error {
	batch := []object{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return errors.New(err.Error()) // not "not_exist": the listing failed
		}
		if d.IsDir() || strings.HasSuffix(path, "~") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		key := filepath.ToSlash(rel)
		if !strings.HasPrefix(key, prefix) {
			return nil
		}
		fi, err := d.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil // deleted while we were listing
		} else if err != nil {
			return err
		}
		batch = append(batch, object{Key: key, Size: fi.Size(), MTime: fi.ModTime().Unix()})
		if len(batch) == 500 {
			err = send(reply{"ok": true, "entries": batch}, nil)
			batch = batch[:0]
		}
		return err
	})
	if err != nil {
		return err
	}
	return send(reply{"ok": true, "entries": batch, "done": true}, nil)
}
