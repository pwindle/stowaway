package server

import (
	"net/http"
	"slices"

	"stowaway/internal/crypto"
	"stowaway/internal/repo"
)

type handleFunc = func(string, func(http.ResponseWriter, *http.Request) (any, error))

// snapshotRoutes are the routes that need the open repository.
func (s *Server) snapshotRoutes(mux *http.ServeMux, handle handleFunc) {
	withRepo := func(pattern string, h func(*http.Request, Repository) (any, error)) {
		handle(pattern, func(w http.ResponseWriter, r *http.Request) (any, error) {
			rp, err := s.svc.Repo(r.Context())
			if err != nil {
				return nil, err
			}
			return h(r, rp)
		})
	}
	required := func(r *http.Request, name string) (string, error) {
		v := r.URL.Query().Get(name)
		if v == "" {
			return "", badRequest("%s is required.", name)
		}
		return v, nil
	}

	withRepo("GET /api/snapshots", func(r *http.Request, rp Repository) (any, error) {
		v, err := rp.Snapshots(r.Context())
		return list(v), err
	})
	withRepo("DELETE /api/snapshots/{id}", func(r *http.Request, rp Repository) (any, error) {
		if s.svc.Config().AppendOnly {
			return nil, &apiError{http.StatusForbidden, "bad_request", "This computer is set to append-only, so backups cannot be deleted from it."}
		}
		id := r.PathValue("id")
		snap, err := rp.Snapshot(r.Context(), id)
		if err != nil {
			return nil, err
		}
		if snap.ID != id { // no prefixes or "latest" when deleting
			return nil, badRequest("Deleting needs the full snapshot ID.")
		}
		return okBody{true}, rp.RemoveSnapshots(r.Context(), []string{id})
	})
	handle("GET /api/snapshots/removed", func(w http.ResponseWriter, r *http.Request) (any, error) {
		v, err := s.svc.RemovedSnapshots(r.Context())
		return list(v), err
	})
	handle("POST /api/snapshots/restore", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var q struct {
			IDs []string `json:"ids"`
		}
		if err := decode(r, &q); err != nil {
			return nil, err
		}
		if len(q.IDs) == 0 {
			return nil, badRequest("ids is required.")
		}
		unlimited(w)
		return okBody{true}, s.svc.RestoreRemoved(r.Context(), q.IDs)
	})
	handle("POST /api/snapshots/{id}/pin", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var q struct {
			On bool `json:"on"`
		}
		if err := decode(r, &q); err != nil {
			return nil, err
		}
		return okBody{true}, s.svc.Pin(r.Context(), r.PathValue("id"), q.On)
	})
	withRepo("GET /api/snapshots/{id}/ls", func(r *http.Request, rp Repository) (any, error) {
		p := r.URL.Query().Get("path")
		if p == "" {
			p = "/"
		}
		v, err := rp.List(r.Context(), r.PathValue("id"), p)
		return list(v), err
	})
	withRepo("GET /api/snapshots/{id}/search", func(r *http.Request, rp Repository) (any, error) {
		q, err := required(r, "q")
		if err != nil {
			return nil, err
		}
		v, err := rp.Search(r.Context(), r.PathValue("id"), q, 0)
		return list(v), err
	})
	withRepo("GET /api/snapshots/{id}/diff", func(r *http.Request, rp Repository) (any, error) {
		older, err := required(r, "with")
		if err != nil {
			return nil, err
		}
		v, err := rp.Diff(r.Context(), older, r.PathValue("id"))
		return list(v), err
	})
	mux.HandleFunc("GET /api/snapshots/{id}/file", s.downloadFile)
	mux.HandleFunc("GET /api/snapshots/{id}/zip", s.downloadZip)
	withRepo("GET /api/versions", func(r *http.Request, rp Repository) (any, error) {
		p, err := required(r, "path")
		if err != nil {
			return nil, err
		}
		v, err := rp.Versions(r.Context(), p)
		return list(v), err
	})

	withRepo("GET /api/keys", func(r *http.Request, rp Repository) (any, error) {
		v, err := rp.Keys(r.Context())
		return list(v), err
	})
	handle("POST /api/keys", s.addKey)
	withRepo("DELETE /api/keys/{id}", func(r *http.Request, rp Repository) (any, error) {
		id := r.PathValue("id")
		keys, err := rp.Keys(r.Context())
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(keys, func(k repo.KeyInfo) bool { return k.ID == id && k.Current }) {
			return nil, badRequest("This computer uses this key: without it backups would stop. Remove it from another computer.")
		}
		return okBody{true}, rp.RemoveKey(r.Context(), id)
	})
}

func (s *Server) addKey(w http.ResponseWriter, r *http.Request) (any, error) {
	var q struct {
		Kind       string `json:"kind"`
		Label      string `json:"label"`
		Passphrase string `json:"passphrase"`
	}
	if err := decode(r, &q); err != nil {
		return nil, err
	}
	switch q.Kind {
	case crypto.SlotPassphrase:
		if err := crypto.CheckPassphrase(q.Passphrase); err != nil {
			return nil, badRequest("%s", sentence(scrub(err.Error(), q.Passphrase)))
		}
	case crypto.SlotRecovery:
	default:
		return nil, badRequest("kind must be passphrase or recovery.")
	}
	rp, err := s.svc.Repo(r.Context())
	if err != nil {
		return nil, err
	}
	unlimited(w) // deriving a key is deliberately slow
	var res struct {
		Key         repo.KeyInfo `json:"key"`
		RecoveryKey string       `json:"recovery_key,omitempty"`
	}
	if q.Kind == crypto.SlotRecovery {
		res.RecoveryKey, res.Key, err = rp.AddRecoveryKey(r.Context())
	} else {
		res.Key, err = rp.AddPassphrase(r.Context(), q.Label, q.Passphrase)
		if err != nil {
			// Never repeat the passphrase, whatever the error says.
			return nil, redacted(err, q.Passphrase)
		}
	}
	if err != nil {
		return nil, err
	}
	return res, nil
}

// redactedError keeps the identity of an error and changes its text.
type redactedError struct {
	err  error
	text string
}

func (e redactedError) Error() string { return e.text }
func (e redactedError) Unwrap() error { return e.err }

func redacted(err error, secrets ...string) error {
	return redactedError{err, scrub(err.Error(), secrets...)}
}
