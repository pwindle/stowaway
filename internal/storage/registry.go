package storage

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
)

// Config selects and configures a backend. Secrets are kept apart from Params
// so that callers can store them in the OS keychain and never print them.
type Config struct {
	Type    string            `json:"type"`
	Params  map[string]string `json:"params,omitempty"`
	Secrets map[string]string `json:"-"`
}

// Get returns a parameter, or a secret if no parameter has that name.
func (c Config) Get(key string) string {
	if v, ok := c.Params[key]; ok {
		return v
	}
	return c.Secrets[key]
}

// Field describes one setting. The CLI and the web UI build their setup forms
// from these, so a new backend needs no UI work.
type Field struct {
	Key      string `json:"key"`
	Label    string `json:"label"`
	Help     string `json:"help,omitempty"`
	Default  string `json:"default,omitempty"`
	Secret   bool   `json:"secret,omitempty"`
	Required bool   `json:"required,omitempty"`
}

// Type is a registered kind of backend.
type Type struct {
	Name   string  `json:"name"`  // "s3"
	Title  string  `json:"title"` // "S3-compatible storage"
	Help   string  `json:"help,omitempty"`
	Fields []Field `json:"fields"`

	// Open connects to the destination. It should fail fast on bad settings.
	Open func(ctx context.Context, cfg Config) (Backend, error) `json:"-"`
}

var (
	regMu sync.RWMutex
	reg   = map[string]Type{}
)

// Register makes a backend type available. It is called from init functions.
func Register(t Type) {
	regMu.Lock()
	defer regMu.Unlock()
	if t.Name == "" || t.Open == nil {
		panic("storage: Register needs a name and an Open function")
	}
	if _, dup := reg[t.Name]; dup {
		panic("storage: backend registered twice: " + t.Name)
	}
	reg[t.Name] = t
}

// Types lists the registered backends by name.
func Types() []Type {
	regMu.RLock()
	defer regMu.RUnlock()
	out := make([]Type, 0, len(reg))
	for _, t := range reg {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Lookup finds a registered backend type.
func Lookup(name string) (Type, bool) {
	regMu.RLock()
	defer regMu.RUnlock()
	t, ok := reg[name]
	return t, ok
}

// Open validates cfg against the backend's fields, applies defaults, and opens it.
func Open(ctx context.Context, cfg Config) (Backend, error) {
	t, ok := Lookup(cfg.Type)
	if !ok {
		names := []string{}
		for _, t := range Types() {
			names = append(names, t.Name)
		}
		return nil, fmt.Errorf("unknown storage type %q (available: %s)", cfg.Type, strings.Join(names, ", "))
	}
	full := Config{Type: cfg.Type, Params: map[string]string{}, Secrets: map[string]string{}}
	for k, v := range cfg.Params {
		full.Params[k] = v
	}
	for k, v := range cfg.Secrets {
		full.Secrets[k] = v
	}
	for _, f := range t.Fields {
		if full.Get(f.Key) != "" {
			continue
		}
		if f.Default != "" {
			full.Params[f.Key] = f.Default
		} else if f.Required {
			return nil, fmt.Errorf("%s: missing setting %q (%s)", cfg.Type, f.Key, f.Label)
		}
	}
	return t.Open(ctx, full)
}
