// Package rclonestore stores objects through the rclone command-line tool,
// which gives access to every provider rclone supports.
//
// It starts one rclone process per operation. The alternatives keep a server
// running (rcd, or serve webdav/s3/restic) and are faster for many small
// requests, but each is weaker where it matters here: "serve restic" only
// accepts restic's file names; "serve webdav" and "serve s3" go through a
// layer with its own directory and write caches, so a write can be
// acknowledged, or a listing answered, from stale local state; and all of them
// add a listening port and credentials to protect. With one process per
// operation the exit status describes exactly that operation:
//
//   - Put writes the data to a private temporary file and runs "copyto". It
//     does not use "rcat", which would take the end of its input, including
//     this process dying, to mean the object was complete. copyto knows the
//     size in advance, and on backends without atomic uploads (local, sftp,
//     ftp) it uploads under a temporary name and renames.
//   - List runs "lsjson", and accepts the output only if rclone exits 0 and
//     the JSON array is complete.
//   - Get first asks for the object's size ("lsjson --stat"), because "cat"
//     succeeds with no output for a missing object on some backends, then
//     requires "cat --offset --count" to return exactly the range asked for.
//
// The price is one process start, and provider login, per operation (two for
// Get). The data in the temporary file is already encrypted.
package rclonestore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"time"

	"stowaway/internal/storage"
)

const website = "https://rclone.org/downloads/"

// partialSuffix names rclone's in-progress uploads, so that List can hide any
// left behind by an interrupted run. It needs a release with --partial-suffix.
const partialSuffix = ".stwpart"

// parallel caps the number of rclone processes running at once.
const parallel = 8

func init() {
	storage.Register(storage.Type{
		Name:  "rclone",
		Title: "Anything rclone supports (70+ providers)",
		Help:  "Uses your installed rclone and its configured remotes. Get rclone at " + website,
		Fields: []storage.Field{
			{Key: "remote", Label: "Remote and path", Help: `As rclone writes it, e.g. gdrive:backups. Set up remotes with "rclone config"; do not put passwords in this field.`, Required: true},
			{Key: "rclone_path", Label: "rclone program", Default: "rclone"},
			{Key: "config_file", Label: "rclone config file", Help: "Leave empty for rclone's default."},
		},
		Open: open,
	})
}

type store struct {
	path, remote, configFile string
	sem                      chan struct{}
	// sawConfig is set once the object "config" is known to be stored. rclone
	// reports an unplugged drive or a deleted bucket like a missing file, so
	// while the flag is set "not found" is only believed if config is there.
	sawConfig atomic.Bool
}

func (s *store) saw(key string) {
	if key == "config" {
		s.sawConfig.Store(true)
	}
}

// absent returns an error if "not found" cannot be believed. The error must not
// read as storage.ErrNotExist.
func (s *store) absent(ctx context.Context) error {
	if !s.sawConfig.Load() {
		return nil
	}
	if _, err := s.stat(ctx, "config"); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("rclone: %s no longer holds its config (drive not mounted?): %v", s.Location(), err)
	}
	return nil
}

func open(ctx context.Context, cfg storage.Config) (storage.Backend, error) {
	s := &store{remote: cfg.Get("remote"), configFile: cfg.Get("config_file"), sem: make(chan struct{}, parallel)}
	// Without a colon rclone would silently use a local folder of that name.
	if !strings.Contains(s.remote, ":") || strings.HasPrefix(s.remote, "-") {
		return nil, storage.Permanent(errors.New(`rclone: remote must look like "name:path"`))
	}
	program := cfg.Get("rclone_path")
	if program == "" {
		program = "rclone"
	}
	path, err := exec.LookPath(program)
	if err != nil {
		return nil, storage.Permanent(fmt.Errorf("rclone is not installed (%w); get it from the official site, %s", err, website))
	}
	s.path = path
	if s.configFile != "" {
		if _, err := os.Stat(s.configFile); err != nil {
			return nil, storage.Permanent(fmt.Errorf("rclone: config file: %w", err))
		}
	}
	// Check that the program runs and the remote is configured and reachable.
	if _, err := s.run(ctx, "lsjson", "--stat", "--no-mimetype", "--no-modtime", "--", s.remote); err != nil && !isMissing(err) {
		return nil, fmt.Errorf("rclone: cannot open %s: %w", s.Location(), err)
	}
	return s, nil
}

// exitError is a failed rclone run.
type exitError struct {
	code   int
	stderr string
}

func (e *exitError) Error() string {
	return fmt.Sprintf("rclone exit status %d: %q", e.code, e.stderr)
}

func (e *exitError) Unwrap() error {
	switch {
	// 2: usage, 6: not worth retrying, 7: fatal.
	case e.code == 2, e.code == 6, e.code == 7,
		strings.Contains(e.stderr, "didn't find section in config file"):
		return storage.ErrPermanent
	}
	return nil
}

// isMissing reports rclone's "directory not found" and "file not found".
func isMissing(err error) bool {
	var e *exitError
	return errors.As(err, &e) && (e.code == 3 || e.code == 4)
}

// tail keeps the end of rclone's error output.
type tail []byte

func (t *tail) Write(p []byte) (int, error) {
	*t = append(*t, p...)
	if len(*t) > 1024 {
		*t = append((*t)[:0], (*t)[len(*t)-1024:]...)
	}
	return len(p), nil
}

// environment drops settings that would make rclone skip, hide or expose
// objects behind our back. Credentials and backend settings are kept.
func environment() []string {
	var env []string
next:
	for _, kv := range os.Environ() {
		name := strings.ToUpper(kv)
		for _, bad := range []string{"RCLONE_DRY_RUN=", "RCLONE_INPLACE=", "RCLONE_EXCLUDE", "RCLONE_INCLUDE",
			"RCLONE_FILTER", "RCLONE_FILES_FROM", "RCLONE_MIN_", "RCLONE_MAX_", "RCLONE_IGNORE_EXISTING="} {
			if strings.HasPrefix(name, bad) {
				continue next
			}
		}
		env = append(env, kv)
	}
	return env
}

// run executes one rclone command and returns its output. On failure the
// output gathered so far is returned too.
func (s *store) run(ctx context.Context, command string, args ...string) ([]byte, error) {
	select {
	case s.sem <- struct{}{}:
		defer func() { <-s.sem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	// --retries 1: retrying is the caller's job.
	full := []string{command, "--ask-password=false", "--retries=1"}
	if s.configFile != "" {
		full = append(full, "--config="+s.configFile)
	}
	cmd := exec.CommandContext(ctx, s.path, append(full, args...)...)
	var stdout bytes.Buffer
	var stderr tail
	cmd.Stdout, cmd.Stderr = &stdout, io.Writer(&stderr)
	cmd.Env = environment()
	cmd.WaitDelay = 2 * time.Second
	err := cmd.Run()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return stdout.Bytes(), &exitError{ee.ExitCode(), strings.TrimSpace(string(stderr))}
	}
	if err != nil {
		return nil, fmt.Errorf("running rclone: %w", err)
	}
	return stdout.Bytes(), nil
}

// target is the rclone path of key.
func (s *store) target(key string) string {
	if strings.HasSuffix(s.remote, ":") || strings.HasSuffix(s.remote, "/") {
		return s.remote + key
	}
	return s.remote + "/" + key
}

func check(key string) error {
	if !storage.ValidKey(key) {
		return storage.Permanent(fmt.Errorf("invalid object key %q", key))
	}
	return nil
}

func (s *store) Put(ctx context.Context, key string, data []byte) error {
	if err := check(key); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	f, err := os.CreateTemp("", "stowaway-rclone-*") // mode 0600
	if err != nil {
		return fmt.Errorf("rclone put %s: %w", key, err)
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err = errors.Join(err, f.Close()); err != nil {
		return fmt.Errorf("rclone put %s: %w", key, err)
	}
	// --ignore-times: always upload, even if size and time look unchanged.
	// --error-on-no-transfer: never report success without an upload.
	_, err = s.run(ctx, "copyto", "--ignore-times", "--no-traverse", "--error-on-no-transfer",
		"--partial-suffix="+partialSuffix, "--", f.Name(), s.target(key))
	if err != nil {
		return fmt.Errorf("rclone put %s: %w", key, err)
	}
	s.saw(key)
	return nil
}

type item struct {
	Path    string
	Size    *int64
	ModTime string
	IsDir   bool
}

func (i *item) info(key string) (storage.Info, error) {
	if i.Size == nil || *i.Size < 0 {
		return storage.Info{}, storage.Permanent(fmt.Errorf("%s: the remote does not report a size", key))
	}
	t, _ := time.Parse(time.RFC3339Nano, i.ModTime) // zero if absent
	return storage.Info{Key: key, Size: *i.Size, ModTime: t}, nil
}

func (s *store) stat(ctx context.Context, key string) (storage.Info, error) {
	out, err := s.run(ctx, "lsjson", "--stat", "--files-only", "--no-mimetype", "--use-server-modtime", "--", s.target(key))
	if isMissing(err) {
		return storage.Info{}, storage.ErrNotExist
	}
	if err != nil {
		return storage.Info{}, err
	}
	var it *item
	if err := json.Unmarshal(out, &it); err != nil {
		return storage.Info{}, fmt.Errorf("bad output from rclone lsjson: %w", err)
	}
	if it == nil || it.IsDir {
		return storage.Info{}, storage.ErrNotExist
	}
	return it.info(key)
}

// lookup is stat for the callers of the backend.
func (s *store) lookup(ctx context.Context, key string) (storage.Info, error) {
	info, err := s.stat(ctx, key)
	switch {
	case err == nil:
		s.saw(key)
	case errors.Is(err, storage.ErrNotExist):
		if aerr := s.absent(ctx); aerr != nil {
			return info, aerr
		}
	}
	return info, err
}

func (s *store) Stat(ctx context.Context, key string) (storage.Info, error) {
	if err := check(key); err != nil {
		return storage.Info{}, err
	}
	info, err := s.lookup(ctx, key)
	if err != nil {
		return info, fmt.Errorf("rclone stat %s: %w", key, err)
	}
	return info, nil
}

func (s *store) Get(ctx context.Context, key string, offset, length int64) ([]byte, error) {
	if err := check(key); err != nil {
		return nil, err
	}
	info, err := s.lookup(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("rclone get %s: %w", key, err)
	}
	n, err := storage.CheckRange(key, info.Size, offset, length)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return []byte{}, nil
	}
	out, err := s.run(ctx, "cat", fmt.Sprintf("--offset=%d", offset), fmt.Sprintf("--count=%d", n), "--", s.target(key))
	if err != nil {
		return nil, fmt.Errorf("rclone get %s: %w", key, err)
	}
	if int64(len(out)) != n {
		return nil, fmt.Errorf("rclone get %s: got %d bytes, wanted %d", key, len(out), n)
	}
	return out, nil
}

func (s *store) List(ctx context.Context, prefix string, fn func(storage.Info) error) error {
	// List the deepest folder named by the prefix, then filter.
	dir := prefix[:strings.LastIndexByte(prefix, '/')+1]
	target := s.remote
	if d := strings.TrimSuffix(dir, "/"); d != "" {
		if !storage.ValidKey(d) {
			return nil // no key can start with this prefix
		}
		target = s.target(d)
	}
	out, err := s.run(ctx, "lsjson", "--recursive", "--files-only", "--no-mimetype", "--use-server-modtime", "--", target)
	var items []item
	switch {
	case isMissing(err):
		// A folder that does not exist is empty, unless something was listed
		// before rclone found a folder missing.
		if t := strings.Join(strings.Fields(string(out)), ""); t != "" && t != "[" && t != "[]" {
			return fmt.Errorf("rclone list %q: incomplete: %w", prefix, err)
		}
		return s.absent(ctx)
	case err != nil:
		return fmt.Errorf("rclone list %q: %w", prefix, err)
	}
	// Unmarshal fails on a truncated array.
	if err := json.Unmarshal(out, &items); err != nil {
		return fmt.Errorf("rclone list %q: bad or incomplete output: %w", prefix, err)
	}
	var infos []storage.Info
	for _, it := range items {
		key := dir + it.Path
		// Anything that is not a valid key was not written by us.
		if it.IsDir || !storage.ValidKey(key) || !strings.HasPrefix(key, prefix) || strings.HasSuffix(key, partialSuffix) {
			continue
		}
		info, err := it.info(key)
		if err != nil {
			return fmt.Errorf("rclone list %q: %w", prefix, err)
		}
		infos = append(infos, info)
	}
	if len(infos) == 0 {
		return s.absent(ctx)
	}
	for _, i := range infos {
		s.saw(i.Key)
		if err := fn(i); err != nil {
			return err
		}
	}
	return nil
}

func (s *store) Delete(ctx context.Context, key string) error {
	if err := check(key); err != nil {
		return err
	}
	if key == "config" {
		s.sawConfig.Store(false)
	}
	_, err := s.run(ctx, "deletefile", "--", s.target(key))
	if err == nil {
		return nil
	}
	if isMissing(err) {
		return s.absent(ctx)
	}
	// Some backends report a missing file with a general error.
	if _, serr := s.lookup(ctx, key); errors.Is(serr, storage.ErrNotExist) {
		return nil
	}
	return fmt.Errorf("rclone delete %s: %w", key, err)
}

// Location hides the settings of an on-the-fly remote (":s3,key=...:path" or
// "name,key=...:path"), which may hold credentials.
func (s *store) Location() string {
	r := s.remote
	if i := strings.IndexByte(r, ','); i >= 0 {
		path := ""
		if j := strings.LastIndexByte(r, ':'); j > i {
			path = r[j+1:]
		}
		r = r[:i] + ",...:" + path
	}
	return "rclone " + r
}

func (s *store) Close() error { return nil }
