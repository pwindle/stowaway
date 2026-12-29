package server

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"time"

	"stowaway/internal/app"
	"stowaway/internal/crypto"
	"stowaway/internal/repo"
	"stowaway/internal/storage"
)

type okBody struct {
	OK bool `json:"ok"`
}

// apiRoutes lists every route of docs/HTTP_API.md. Authentication, CSRF and
// size limits are applied by secure, around all of them.
func (s *Server) apiRoutes() http.Handler {
	mux := http.NewServeMux()
	handle := func(pattern string, h func(http.ResponseWriter, *http.Request) (any, error)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			v, err := h(w, r)
			if err != nil {
				s.fail(w, r, err)
				return
			}
			writeJSON(w, http.StatusOK, v)
		})
	}

	handle("GET /api/status", func(w http.ResponseWriter, r *http.Request) (any, error) {
		return s.svc.Status(r.Context())
	})
	mux.HandleFunc("GET /api/events", s.events)
	handle("GET /api/config", func(w http.ResponseWriter, r *http.Request) (any, error) {
		return s.svc.Config(), nil
	})
	handle("PUT /api/config", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var c app.Config
		if err := decode(r, &c); err != nil {
			return nil, err
		}
		if err := s.svc.UpdateConfig(c); err != nil {
			return nil, err
		}
		return s.svc.Config(), nil
	})
	handle("GET /api/settings-file", func(w http.ResponseWriter, r *http.Request) (any, error) {
		return s.svc.ExportSettings()
	})
	handle("POST /api/settings-file", func(w http.ResponseWriter, r *http.Request) (any, error) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		read, err := app.ParseSettings(b)
		if err != nil {
			return nil, badRequest("%s.", sentence(err.Error()))
		}
		return read, nil
	})
	mux.HandleFunc("POST /api/kit", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Secrets map[string]map[string]string `json:"secrets"`
		}
		if err := decode(r, &q); err != nil {
			s.fail(w, r, err)
			return
		}
		unlimited(w)
		k, err := s.svc.RecoveryKit(r.Context(), q.Secrets)
		if err != nil {
			var ds []app.DestinationInput
			for _, v := range q.Secrets {
				ds = append(ds, app.DestinationInput{Secrets: v})
			}
			s.fail(w, r, err, secretsOf(ds...)...)
			return
		}
		writeJSON(w, http.StatusOK, k)
	})
	handle("POST /api/kit/read", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var q struct {
			Text string `json:"text"`
		}
		if err := decode(r, &q); err != nil {
			return nil, err
		}
		k, err := app.ParseKit(q.Text)
		if err != nil {
			return nil, badRequest("%s.", sentence(err.Error()))
		}
		return k, nil
	})
	handle("GET /api/storage-types", func(w http.ResponseWriter, r *http.Request) (any, error) {
		return list(storage.Types()), nil
	})
	handle("GET /api/suggest", func(w http.ResponseWriter, r *http.Request) (any, error) {
		home, _ := os.UserHomeDir() // "" if unknown
		return struct {
			Sources         []string            `json:"sources"`
			Passphrase      string              `json:"passphrase"`
			DefaultExcludes []string            `json:"default_excludes"`
			ExcludeGroups   []repo.ExcludeGroup `json:"exclude_groups"`
			Home            string              `json:"home"`
			History         []app.HistoryChoice `json:"history"`
			DefaultHistory  string              `json:"default_history"`
			BackupApps      []app.BackupApp     `json:"backup_apps"`
			FastScan        bool                `json:"fast_scan"`
		}{
			list(s.svc.SuggestedSources()), crypto.SuggestPassphrase(), list(defaultExcludes()), repo.ExcludeGroups(), home,
			app.HistoryChoices(), app.DefaultHistory, list(s.svc.BackupApps()), home != "" && s.svc.CanScanFast([]string{home}),
		}, nil
	})
	handle("GET /api/fs", s.listDir)
	handle("POST /api/recommend", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var q app.RecommendRequest
		if err := decode(r, &q); err != nil {
			return nil, err
		}
		return s.svc.Recommend(q)
	})
	handle("POST /api/scan", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var q struct {
			Sources  []string `json:"sources"`
			Excludes []string `json:"excludes"`
		}
		if err := decode(r, &q); err != nil {
			return nil, err
		}
		unlimited(w)
		return s.svc.Scan(r.Context(), q.Sources, q.Excludes, nil)
	})
	handle("POST /api/usage", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var q struct {
			Sources  []string `json:"sources"`
			Excludes []string `json:"excludes"`
			Fast     *bool    `json:"fast"` // missing: whatever needs no new question
		}
		if err := decode(r, &q); err != nil {
			return nil, err
		}
		unlimited(w)
		if q.Fast != nil && !*q.Fast {
			s.svc.ForgetFastScan()
		}
		return s.svc.Usage(r.Context(), q.Sources, q.Excludes, q.Fast != nil && *q.Fast, nil)
	})
	handle("GET /api/backup-apps/{app}", func(w http.ResponseWriter, r *http.Request) (any, error) {
		return s.svc.BackupAppSettings(r.PathValue("app"))
	})
	handle("POST /api/backup-apps/{app}/history", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var q struct {
			Sources  []string `json:"sources"`
			Excludes []string `json:"excludes"`
		}
		if err := decode(r, &q); err != nil {
			return nil, err
		}
		unlimited(w)
		return s.svc.BackupAppHistory(r.Context(), r.PathValue("app"), q.Sources, q.Excludes)
	})

	handle("GET /api/backup-apps/{app}/progress", func(w http.ResponseWriter, r *http.Request) (any, error) {
		return s.svc.BackupAppProgress(), nil
	})
	handle("POST /api/passphrase", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var q struct {
			Entropy string `json:"entropy"`
		}
		if err := decode(r, &q); err != nil {
			return nil, err
		}
		return struct {
			Passphrase string `json:"passphrase"`
		}{crypto.SuggestPassphraseWith([]byte(q.Entropy))}, nil
	})

	mux.HandleFunc("POST /api/test-destination", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			app.DestinationInput
			ReadOnly bool `json:"read_only"`
		}
		if err := decode(r, &q); err != nil {
			s.fail(w, r, err)
			return
		}
		unlimited(w)
		look := s.svc.TestDestination
		if q.ReadOnly {
			look = s.svc.FindBackup
		}
		exists, err := look(r.Context(), q.DestinationInput)
		if err != nil {
			s.fail(w, r, err, secretsOf(q.DestinationInput)...)
			return
		}
		writeJSON(w, http.StatusOK, struct {
			OK     bool `json:"ok"`
			Exists bool `json:"exists"`
		}{true, exists})
	})
	mux.HandleFunc("POST /api/setup", func(w http.ResponseWriter, r *http.Request) {
		var q app.SetupRequest
		if err := decode(r, &q); err != nil {
			s.fail(w, r, err)
			return
		}
		unlimited(w)
		res, err := s.svc.Setup(r.Context(), q)
		if err != nil {
			s.fail(w, r, err, append(secretsOf(q.Destinations...), q.Passphrase, q.RecoveryKey, q.Entropy)...)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})
	mux.HandleFunc("PUT /api/destinations/{name}/secrets", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Secrets map[string]string `json:"secrets"`
		}
		if err := decode(r, &q); err != nil {
			s.fail(w, r, err)
			return
		}
		name := r.PathValue("name")
		if !s.svc.Configured() {
			s.fail(w, r, app.ErrNotConfigured)
			return
		}
		if !slices.ContainsFunc(s.svc.Config().Destinations, func(d app.Destination) bool { return d.Name == name }) {
			s.fail(w, r, notFound("There is no destination with this name."))
			return
		}
		unlimited(w)
		if err := s.svc.UpdateSecrets(r.Context(), name, q.Secrets); err != nil {
			s.fail(w, r, err, secretsOf(app.DestinationInput{Secrets: q.Secrets})...)
			return
		}
		writeJSON(w, http.StatusOK, okBody{true})
	})

	handle("GET /api/cost", func(w http.ResponseWriter, r *http.Request) (any, error) {
		return s.svc.Cost(r.Context())
	})
	handle("GET /api/jobs", func(w http.ResponseWriter, r *http.Request) (any, error) {
		return list(s.svc.Jobs()), nil
	})
	handle("GET /api/jobs/{id}", func(w http.ResponseWriter, r *http.Request) (any, error) {
		j, ok := s.svc.Job(r.PathValue("id"))
		if !ok {
			return nil, notFound("There is no such job.")
		}
		return j, nil
	})
	handle("POST /api/jobs/{id}/cancel", func(w http.ResponseWriter, r *http.Request) (any, error) {
		id := r.PathValue("id")
		if _, ok := s.svc.Job(id); !ok {
			return nil, notFound("There is no such job.")
		}
		return okBody{true}, s.svc.Cancel(id)
	})
	handle("POST /api/backup", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var q struct {
			Force bool `json:"force"`
		}
		if err := decode(r, &q); err != nil {
			return nil, err
		}
		return s.svc.StartBackup("user", q.Force)
	})
	handle("POST /api/restore", s.restore)
	handle("POST /api/check", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var q struct {
			ReadData bool  `json:"read_data"`
			SampleMB int64 `json:"sample_mb"`
		}
		if err := decode(r, &q); err != nil {
			return nil, err
		}
		if q.SampleMB < 0 || q.SampleMB > 1<<40 {
			return nil, badRequest("sample_mb is out of range.")
		}
		return s.svc.StartCheck("user", repo.CheckOptions{ReadData: q.ReadData, SampleBytes: q.SampleMB << 20})
	})
	handle("POST /api/prune", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var q struct {
			DryRun bool `json:"dry_run"`
		}
		if err := decode(r, &q); err != nil {
			return nil, err
		}
		return s.svc.StartPrune("user", q.DryRun)
	})
	handle("POST /api/heal", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var q struct {
			Verify bool `json:"verify"`
		}
		if err := decode(r, &q); err != nil {
			return nil, err
		}
		return s.svc.StartHeal(q.Verify)
	})
	mux.HandleFunc("POST /api/move", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Destinations []app.DestinationInput `json:"destinations"`
			Redundancy   app.Redundancy         `json:"redundancy"`
		}
		if err := decode(r, &q); err != nil {
			s.fail(w, r, err)
			return
		}
		unlimited(w)
		j, err := s.svc.StartMove(q.Destinations, q.Redundancy)
		if err != nil {
			s.fail(w, r, err, secretsOf(q.Destinations...)...)
			return
		}
		writeJSON(w, http.StatusOK, j)
	})
	mux.HandleFunc("POST /api/replace", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Name string               `json:"name"`
			With app.DestinationInput `json:"with"`
		}
		if err := decode(r, &q); err != nil {
			s.fail(w, r, err)
			return
		}
		if q.Name == "" {
			s.fail(w, r, badRequest("name is required."))
			return
		}
		unlimited(w)
		j, err := s.svc.StartReplace(q.Name, q.With)
		if err != nil {
			s.fail(w, r, err, secretsOf(q.With)...)
			return
		}
		writeJSON(w, http.StatusOK, j)
	})
	mux.HandleFunc("POST /api/copies", func(w http.ResponseWriter, r *http.Request) {
		var d app.DestinationInput
		if err := decode(r, &d); err != nil {
			s.fail(w, r, err)
			return
		}
		unlimited(w)
		if err := s.svc.AddCopy(r.Context(), d); err != nil {
			s.fail(w, r, err, secretsOf(d)...)
			return
		}
		writeJSON(w, http.StatusOK, okBody{true})
	})
	handle("DELETE /api/copies/{name}", func(w http.ResponseWriter, r *http.Request) (any, error) {
		return okBody{true}, s.svc.RemoveCopy(r.PathValue("name"))
	})
	handle("POST /api/copies/sync", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var q struct {
			Name   string `json:"name"`
			Verify bool   `json:"verify"`
		}
		if err := decode(r, &q); err != nil {
			return nil, err
		}
		return s.svc.StartCopy(q.Name, q.Verify)
	})
	handle("POST /api/copies/adopt", func(w http.ResponseWriter, r *http.Request) (any, error) {
		name, err := decodeName(r)
		if err != nil {
			return nil, err
		}
		return s.svc.StartAdopt(name)
	})
	handle("POST /api/copies/let-go", func(w http.ResponseWriter, r *http.Request) (any, error) {
		name, err := decodeName(r)
		if err != nil {
			return nil, err
		}
		return okBody{true}, s.svc.LetGo(r.Context(), name)
	})
	handle("POST /api/retention/preview", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var p repo.Policy
		if err := decode(r, &p); err != nil {
			return nil, err
		}
		return s.svc.PreviewRetention(r.Context(), p)
	})
	handle("GET /api/history/usage", func(w http.ResponseWriter, r *http.Request) (any, error) {
		unlimited(w)
		return s.svc.HistoryUsage(r.Context())
	})
	decodeExcludes := func(r *http.Request) ([]string, error) {
		var q struct {
			Excludes []string `json:"excludes"`
		}
		err := decode(r, &q)
		return q.Excludes, err
	}
	handle("POST /api/history/strip/preview", func(w http.ResponseWriter, r *http.Request) (any, error) {
		ex, err := decodeExcludes(r)
		if err != nil {
			return nil, err
		}
		unlimited(w)
		return s.svc.PreviewStrip(r.Context(), ex)
	})
	handle("POST /api/history/strip", func(w http.ResponseWriter, r *http.Request) (any, error) {
		ex, err := decodeExcludes(r)
		if err != nil {
			return nil, err
		}
		return s.svc.StartStrip(ex)
	})
	handle("POST /api/vanished/dismiss", func(w http.ResponseWriter, r *http.Request) (any, error) {
		return okBody{true}, s.svc.DismissVanished()
	})
	handle("POST /api/alarm/dismiss", func(w http.ResponseWriter, r *http.Request) (any, error) {
		return okBody{true}, s.svc.DismissAlarm()
	})
	mux.HandleFunc("POST /api/notify/test", func(w http.ResponseWriter, r *http.Request) {
		var n app.Notify
		if err := decode(r, &n); err != nil {
			s.fail(w, r, err)
			return
		}
		unlimited(w)
		if err := s.svc.TestNotify(r.Context(), n); err != nil {
			s.fail(w, r, err, n.URL) // the address is often a secret in itself
			return
		}
		writeJSON(w, http.StatusOK, okBody{true})
	})
	handle("POST /api/downloads", s.downloadLink)
	handle("POST /api/pause", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var q struct {
			Paused *bool `json:"paused"`
		}
		if err := decode(r, &q); err != nil {
			return nil, err
		}
		if q.Paused == nil {
			return nil, badRequest("paused is required.")
		}
		return okBody{true}, s.svc.SetPaused(*q.Paused)
	})

	type enabled struct {
		Enabled bool `json:"enabled"`
	}
	handle("GET /api/autostart", func(w http.ResponseWriter, r *http.Request) (any, error) {
		on, err := s.svc.Autostart()
		return enabled{on}, err
	})
	handle("PUT /api/autostart", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var q struct {
			Enabled *bool `json:"enabled"`
		}
		if err := decode(r, &q); err != nil {
			return nil, err
		}
		if q.Enabled == nil {
			return nil, badRequest("enabled is required.")
		}
		return enabled{*q.Enabled}, s.svc.SetAutostart(*q.Enabled)
	})

	handle("POST /api/login-link", func(w http.ResponseWriter, r *http.Request) (any, error) {
		// Only for the CLI: a session must not be able to mint further sessions.
		if !usedBearer(r) {
			return nil, &apiError{http.StatusForbidden, "unauthorized", "This needs the API token."}
		}
		return struct {
			URL string `json:"url"`
		}{s.loginURL(linkTTL(runtime.GOOS, r.URL.Query().Get("browser") == "1"))}, nil
	})

	handle("POST /api/quit", func(w http.ResponseWriter, r *http.Request) (any, error) {
		// Like a login link, for programs of this computer only.
		if !usedBearer(r) || s.quit == nil {
			return nil, &apiError{http.StatusForbidden, "unauthorized", "This needs the API token."}
		}
		time.AfterFunc(100*time.Millisecond, s.quit) // after the answer
		return okBody{true}, nil
	})
	handle("GET /api/update", func(w http.ResponseWriter, r *http.Request) (any, error) {
		return s.updateStatus(), nil
	})
	handle("POST /api/update/check", func(w http.ResponseWriter, r *http.Request) (any, error) {
		if s.updates == nil {
			return nil, badRequest("Updates are not available here.")
		}
		if err := s.updates.CheckUpdates(r.Context()); err != nil {
			return nil, badRequest("Could not look for updates: %v.", err)
		}
		return s.updateStatus(), nil
	})
	handle("POST /api/update/install", func(w http.ResponseWriter, r *http.Request) (any, error) {
		if s.updates == nil {
			return nil, badRequest("Updates are not available here.")
		}
		if err := s.updates.InstallUpdate(true); err != nil {
			return nil, badRequest("The update cannot be installed: %v.", err)
		}
		return s.updateStatus(), nil
	})

	s.snapshotRoutes(mux, handle)

	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		s.fail(w, r, notFound("There is no such API route."))
	})
	return mux
}

func (s *Server) updateStatus() UpdateStatus {
	if s.updates == nil {
		return UpdateStatus{Version: repo.Version}
	}
	return s.updates.Updates()
}

func (s *Server) restore(w http.ResponseWriter, r *http.Request) (any, error) {
	var q struct {
		SnapshotID string   `json:"snapshot_id"`
		Paths      []string `json:"paths"`
		Target     string   `json:"target"`
		Overwrite  string   `json:"overwrite"`
		DryRun     bool     `json:"dry_run"`
		From       string   `json:"from"`
	}
	if err := decode(r, &q); err != nil {
		return nil, err
	}
	switch q.Overwrite {
	case "", repo.OverwriteNever, repo.OverwriteChanged, repo.OverwriteAlways:
	default:
		return nil, badRequest("overwrite must be never, changed or always.")
	}
	if q.SnapshotID == "" {
		return nil, badRequest("snapshot_id is required.")
	}
	// A relative target would depend on where the service happens to run.
	if q.Target != "" && !filepath.IsAbs(q.Target) {
		return nil, badRequest("target must be a full path.")
	}
	return s.svc.StartRestoreFrom(q.From, repo.RestoreOptions{
		SnapshotID: q.SnapshotID, Paths: q.Paths, Target: q.Target,
		Overwrite: q.Overwrite, DryRun: q.DryRun,
	})
}

// secretsOf collects the values that error messages must not repeat.
func secretsOf(ds ...app.DestinationInput) []string {
	var out []string
	for _, d := range ds {
		for _, v := range d.Secrets {
			out = append(out, v)
		}
	}
	return out
}

// list makes sure that an empty list is encoded as [] and not null.
func list[T any](v []T) []T {
	if v == nil {
		return []T{}
	}
	return v
}

// unlimited lifts the write timeout for requests that may take very long.
func unlimited(w http.ResponseWriter) {
	// Fails only for writers without deadlines, which have no timeout either.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
}

// events streams Service events as Server-Sent Events.
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	if r.Method == http.MethodHead {
		return
	}
	s.streams.Add(1)
	defer s.streams.Add(-1)
	ch, unsubscribe := s.svc.Subscribe() // first, so that nothing is missed
	defer unsubscribe()

	rc := http.NewResponseController(w)
	send := func(text string) bool {
		_ = rc.SetWriteDeadline(time.Now().Add(30 * time.Second))
		if _, err := w.Write([]byte(text)); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	event := func(name string, data any) bool {
		b, err := json.Marshal(data) // one line: JSON escapes newlines
		if err != nil {
			s.logf("server: event %q: %v", name, err)
			return true
		}
		return send("event: " + eventName(name) + "\ndata: " + string(b) + "\n\n")
	}

	hello := ": connected\n\n"
	if !send(hello) {
		return
	}
	if st, err := s.svc.Status(r.Context()); err == nil {
		if !event("status", st) {
			return
		}
	}
	tick := time.NewTicker(s.heartbeat)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case e, ok := <-ch:
			if !ok || !event(e.Type, e.Data) {
				return
			}
		case <-tick.C:
			if !send(": heartbeat\n\n") {
				return
			}
		}
	}
}

// eventName keeps an event type on its line.
func eventName(s string) string {
	for _, c := range s {
		if c < 0x20 || c == 0x7f {
			return "message"
		}
	}
	return s
}

// defaultExcludes returns the patterns that backups skip by default.
func defaultExcludes() []string { return repo.DefaultExcludes() }

func decodeName(r *http.Request) (string, error) {
	var q struct {
		Name string `json:"name"`
	}
	if err := decode(r, &q); err != nil {
		return "", err
	}
	if q.Name == "" {
		return "", badRequest("name is required.")
	}
	return q.Name, nil
}
