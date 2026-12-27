// Package pluginstore stores objects through a user-supplied program that
// speaks a small framed protocol on stdin and stdout. See docs/PLUGINS.md.
//
// The program is started directly, never through a shell. Its configuration is
// sent in the first frame on stdin, never in argv or the environment. Each
// process handles one request at a time; a pool of processes gives
// parallelism. Any protocol violation, crash or cancellation kills the process
// involved, and the pool starts a new one on the next request.
package pluginstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"stowaway/internal/storage"
)

func init() {
	storage.Register(storage.Type{
		Name:  "plugin",
		Title: "Custom plugin (any program)",
		Help:  "Store objects through your own program. See docs/PLUGINS.md.",
		Fields: []storage.Field{
			{Key: "command", Label: "Plugin program", Help: "Path to an executable. For a script, give the interpreter here and the script in args.", Required: true},
			{Key: "args", Label: "Arguments", Help: `JSON array of strings, e.g. ["C:\\plugins\\folder.py"]. Visible to other users of this computer: no secrets.`},
			{Key: "config", Label: "Plugin configuration", Help: "JSON object passed to the plugin on stdin.", Secret: true},
			{Key: "processes", Label: "Parallel processes", Default: "4"},
		},
		Open: open,
	})
}

const (
	maxProcs         = 64
	handshakeTimeout = 30 * time.Second
	closeGrace       = 2 * time.Second
)

var errClosed = errors.New("plugin backend is closed")

type store struct {
	path    string
	args    []string
	config  json.RawMessage
	secrets []string
	name    string // from the first handshake

	slots   chan *proc // one per pool position; nil means "not started"
	closing chan struct{}
	base    context.Context // cancelled to abort requests during Close
	abort   context.CancelFunc
	once    sync.Once
}

func open(ctx context.Context, cfg storage.Config) (storage.Backend, error) {
	s := &store{config: json.RawMessage("{}")}
	n := 4
	if v := cfg.Get("processes"); v != "" {
		i, err := strconv.Atoi(v)
		if err != nil || i < 1 || i > maxProcs {
			return nil, storage.Permanent(fmt.Errorf("plugin: processes must be a number from 1 to %d", maxProcs))
		}
		n = i
	}
	if v := cfg.Get("args"); v != "" {
		if err := json.Unmarshal([]byte(v), &s.args); err != nil {
			return nil, storage.Permanent(errors.New("plugin: args must be a JSON array of strings"))
		}
	}
	if v := cfg.Get("config"); v != "" {
		// The decoder's error is dropped: it could quote part of a secret.
		var obj map[string]any
		if err := json.Unmarshal([]byte(v), &obj); err != nil || obj == nil {
			return nil, storage.Permanent(errors.New("plugin: config must be a JSON object"))
		}
		s.config = json.RawMessage(v)
		s.secrets = secretsIn(v, obj)
	}
	command := cfg.Get("command")
	if command == "" {
		return nil, storage.Permanent(errors.New("plugin: command is required"))
	}
	path, err := exec.LookPath(command)
	if err != nil {
		return nil, storage.Permanent(fmt.Errorf("plugin: %w", err))
	}
	// Windows runs batch files through cmd.exe, which re-parses the arguments.
	if ext := strings.ToLower(filepath.Ext(path)); runtime.GOOS == "windows" && (ext == ".bat" || ext == ".cmd") {
		return nil, storage.Permanent(errors.New("plugin: batch files are not supported; name the interpreter or an .exe as the command"))
	}
	s.path = path

	p, name, err := s.start(ctx)
	if err != nil {
		return nil, err
	}
	s.name = name
	s.closing = make(chan struct{})
	s.base, s.abort = context.WithCancel(context.Background())
	s.slots = make(chan *proc, n)
	s.slots <- p
	for i := 1; i < n; i++ {
		s.slots <- nil
	}
	return s, nil
}

// secretsIn lists the strings that must never appear in an error message.
func secretsIn(raw string, obj any) []string {
	out := []string{raw}
	var walk func(any)
	walk = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			for _, x := range v {
				walk(x)
			}
		case []any:
			for _, x := range v {
				walk(x)
			}
		case string:
			if len(v) >= 4 {
				out = append(out, v)
				if q, err := json.Marshal(v); err == nil {
					out = append(out, string(q[1:len(q)-1]))
				}
			}
		}
	}
	walk(obj)
	// Longest first, so that a secret containing another is removed whole.
	slices.SortFunc(out, func(a, b string) int { return len(b) - len(a) })
	return out
}

func (s *store) redact(msg string) string {
	for _, x := range s.secrets {
		msg = strings.ReplaceAll(msg, x, "[redacted]")
	}
	return msg
}

// pluginError is a well-formed error reply. The process stays usable.
type pluginError struct {
	code, msg string
}

func (e *pluginError) Error() string { return e.msg }

func (e *pluginError) Unwrap() error {
	switch e.code {
	case "not_exist":
		return storage.ErrNotExist
	case "permanent", "range":
		return storage.ErrPermanent
	}
	return nil // "temporary" and anything unknown are retried
}

func (s *store) replyError(r *response) error {
	msg := s.redact(r.Error)
	if len(msg) > stderrQuote {
		msg = msg[:stderrQuote] + "..."
	}
	if msg == "" {
		msg = "no message"
	}
	code := r.Code
	switch code {
	case "not_exist", "permanent", "temporary", "range":
	default:
		code = "temporary"
	}
	return &pluginError{code, code + ": " + msg}
}

// send writes one request frame.
func send(p *proc, req map[string]any, body []byte) error {
	h, err := json.Marshal(req)
	if err != nil {
		return err
	}
	return writeFrame(p.in, h, body)
}

// reply reads one response header. An error reply is returned as *pluginError.
// A body is only allowed when wantBody is true.
func (s *store) reply(p *proc, wantBody bool) (*response, error) {
	r, err := readHeader(p.r)
	if err != nil {
		return nil, err
	}
	if !*r.OK {
		if r.Size != nil {
			return nil, errors.New("protocol violation: error reply with a body")
		}
		return nil, s.replyError(r)
	}
	if !wantBody && r.Size != nil {
		return nil, errors.New("protocol violation: unexpected body")
	}
	return r, nil
}

// start launches a process and performs the handshake.
func (s *store) start(ctx context.Context) (*proc, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	p, err := startProc(s.path, s.args)
	if err != nil {
		return nil, "", fmt.Errorf("plugin: %w", err)
	}
	hctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	var name string
	err = s.exchange(hctx, p, func() error {
		if err := send(p, map[string]any{"op": "init", "protocol": Version, "config": s.config}, nil); err != nil {
			return err
		}
		r, err := s.reply(p, false)
		if err != nil {
			return err
		}
		if r.Protocol != Version {
			return storage.Permanent(fmt.Errorf("plugin speaks protocol version %d, this program needs %d", r.Protocol, Version))
		}
		if r.Name == "" {
			return errors.New("protocol violation: handshake without a plugin name")
		}
		name = s.redact(r.Name)
		return nil
	})
	if err != nil {
		p.reap()
		if ctx.Err() == nil && hctx.Err() != nil {
			err = fmt.Errorf("no handshake within %s", handshakeTimeout)
		}
		return nil, "", fmt.Errorf("plugin init: %w%s", err, p.diagnostics(s.redact))
	}
	return p, name, nil
}

// exchange runs fn, which talks to p, killing p if ctx is cancelled. It returns
// ctx.Err() for a cancelled request. A nil or *pluginError result with p still
// alive means p can be reused; otherwise it has been killed.
func (s *store) exchange(ctx context.Context, p *proc, fn func() error) error {
	stop := context.AfterFunc(ctx, p.kill)
	err := fn()
	cancelled := !stop()
	var pe *pluginError
	healthy := err == nil || errors.As(err, &pe)
	if healthy && p.r.Buffered() > 0 {
		healthy = false
		err = errors.New("protocol violation: data after the end of the reply")
	}
	if !healthy || cancelled {
		p.reap()
	}
	if cancelled && err != nil {
		return ctx.Err()
	}
	return err
}

// do runs one request on a pooled process.
func (s *store) do(ctx context.Context, op, key string, fn func(p *proc) error) error {
	wrap := func(err error) error { return fmt.Errorf("plugin %s: %s %q: %w", s.name, op, key, err) }
	if err := ctx.Err(); err != nil {
		return wrap(err)
	}
	var p *proc
	select {
	case <-s.closing:
		return wrap(errClosed)
	default:
	}
	select {
	case p = <-s.slots:
	case <-s.closing:
		return wrap(errClosed)
	case <-ctx.Done():
		return wrap(ctx.Err())
	}
	defer func() {
		if p != nil && !p.alive() {
			p.kill()
			p = nil
		}
		s.slots <- p
	}()

	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(s.base, cancel)()

	if p != nil && !p.alive() {
		p.kill()
		p = nil
	}
	if p == nil {
		np, _, err := s.start(rctx)
		if err != nil {
			return wrap(err)
		}
		p = np
	}

	err := s.exchange(rctx, p, func() error { return fn(p) })
	if err == nil {
		return nil
	}
	var pe *pluginError
	switch {
	case errors.As(err, &pe):
		if pe.code != "not_exist" {
			return fmt.Errorf("%w%s", wrap(err), p.tail(s.redact))
		}
		return wrap(err)
	case rctx.Err() != nil && errors.Is(err, rctx.Err()):
		if ctx.Err() == nil {
			return wrap(errClosed)
		}
		return wrap(err)
	}
	p.reap()
	dead := p
	p = nil
	return fmt.Errorf("%w%s", wrap(err), dead.diagnostics(s.redact))
}

func checkKey(key string) error {
	if !storage.ValidKey(key) {
		return storage.Permanent(fmt.Errorf("invalid object key %q", key))
	}
	return nil
}

func (s *store) Put(ctx context.Context, key string, data []byte) error {
	if err := checkKey(key); err != nil {
		return err
	}
	if int64(len(data)) > maxBody {
		return storage.Permanent(fmt.Errorf("plugin: object of %d bytes exceeds the %d byte limit", len(data), maxBody))
	}
	return s.do(ctx, "put", key, func(p *proc) error {
		if err := send(p, map[string]any{"op": "put", "key": key, "size": len(data)}, data); err != nil {
			return err
		}
		_, err := s.reply(p, false)
		return err
	})
}

func (s *store) Get(ctx context.Context, key string, offset, length int64) (out []byte, err error) {
	if err := checkKey(key); err != nil {
		return nil, err
	}
	if offset < 0 {
		return nil, storage.Permanent(fmt.Errorf("%s: negative offset %d", key, offset))
	}
	length = max(length, -1)
	err = s.do(ctx, "get", key, func(p *proc) error {
		if err := send(p, map[string]any{"op": "get", "key": key, "offset": offset, "length": length}, nil); err != nil {
			return err
		}
		r, err := s.reply(p, true)
		if err != nil {
			return err
		}
		if r.Size == nil || r.Total == nil {
			return errors.New(`protocol violation: get reply needs "size" and "total"`)
		}
		size, total := *r.Size, *r.Total
		want := length
		if length < 0 {
			want = total - offset
		}
		if size != want || offset > total || size > total-offset {
			return fmt.Errorf("protocol violation: got %d bytes of a %d byte object for offset %d length %d", size, total, offset, length)
		}
		out, err = readBody(p.r, size)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func toInfo(key string, e entry) (storage.Info, error) {
	if e.Size == nil || *e.Size < 0 {
		return storage.Info{}, fmt.Errorf("protocol violation: no valid size for %q", key)
	}
	i := storage.Info{Key: key, Size: *e.Size}
	if e.MTime > 0 {
		i.ModTime = time.Unix(0, int64(e.MTime*1e9))
	}
	return i, nil
}

func (s *store) Stat(ctx context.Context, key string) (out storage.Info, err error) {
	if err := checkKey(key); err != nil {
		return out, err
	}
	err = s.do(ctx, "stat", key, func(p *proc) error {
		if err := send(p, map[string]any{"op": "stat", "key": key}, nil); err != nil {
			return err
		}
		r, err := s.reply(p, false)
		if err != nil {
			return err
		}
		if r.Info == nil {
			return errors.New(`protocol violation: stat reply without "info"`)
		}
		out, err = toInfo(key, *r.Info)
		return err
	})
	return out, err
}

// List gathers the whole listing before calling fn, so that fn never sees a
// listing that turns out to be incomplete, and may itself use the backend.
func (s *store) List(ctx context.Context, prefix string, fn func(storage.Info) error) error {
	var all []storage.Info
	err := s.do(ctx, "list", prefix, func(p *proc) error {
		if err := send(p, map[string]any{"op": "list", "prefix": prefix}, nil); err != nil {
			return err
		}
		seen := map[string]bool{}
		for {
			r, err := s.reply(p, false)
			if err != nil {
				return err
			}
			for _, e := range r.Entries {
				if !storage.ValidKey(e.Key) || !strings.HasPrefix(e.Key, prefix) {
					return errors.New("protocol violation: listing contains an invalid key or one outside the prefix")
				}
				info, err := toInfo(e.Key, e)
				if err != nil {
					return err
				}
				if !seen[e.Key] {
					seen[e.Key] = true
					all = append(all, info)
				}
			}
			if r.Done {
				return nil
			}
		}
	})
	if err != nil {
		return err
	}
	for _, i := range all {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(i); err != nil {
			return err
		}
	}
	return nil
}

func (s *store) Delete(ctx context.Context, key string) error {
	if err := checkKey(key); err != nil {
		return err
	}
	err := s.do(ctx, "delete", key, func(p *proc) error {
		if err := send(p, map[string]any{"op": "delete", "key": key}, nil); err != nil {
			return err
		}
		_, err := s.reply(p, false)
		return err
	})
	if errors.Is(err, storage.ErrNotExist) {
		return nil
	}
	return err
}

func (s *store) Location() string {
	return fmt.Sprintf("plugin %s (%s)", s.name, filepath.Base(s.path))
}

// Close asks every process to exit and kills those that do not.
func (s *store) Close() error {
	s.once.Do(func() {
		close(s.closing)
		t := time.AfterFunc(closeGrace, s.abort)
		var wg sync.WaitGroup
		for range cap(s.slots) {
			p := <-s.slots
			if p == nil {
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				shutdown(p)
			}()
		}
		wg.Wait()
		t.Stop()
		s.abort()
	})
	return nil
}

func shutdown(p *proc) {
	t := time.AfterFunc(closeGrace, p.kill)
	defer t.Stop()
	if p.alive() && send(p, map[string]any{"op": "close"}, nil) == nil {
		readHeader(p.r)
		p.in.Close()
		<-p.done // the timer bounds this
	}
	p.reap()
}
