package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"stowaway/internal/app"
	"stowaway/internal/backupapp"
	"stowaway/internal/repo"
	"stowaway/internal/storage/sftpstore"
)

type errorBody struct {
	Error       string `json:"error"`
	Code        string `json:"code"`
	Fingerprint string `json:"fingerprint,omitempty"`
	Host        string `json:"host,omitempty"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		status = http.StatusInternalServerError
		b = []byte(`{"error":"The answer could not be encoded.","code":"internal"}`)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	w.Write(append(b, '\n'))
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, errorBody{Error: message, Code: code})
}

// apiError is an error whose status and wording are already decided.
type apiError struct {
	status  int
	code    string
	message string
}

func (e *apiError) Error() string { return e.message }

func badRequest(format string, args ...any) error {
	return &apiError{http.StatusBadRequest, "bad_request", fmt.Sprintf(format, args...)}
}

func notFound(message string) error {
	return &apiError{http.StatusNotFound, "not_found", message}
}

// fail answers with err. secrets are values from the request that must not
// appear in the answer or the log.
func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error, secrets ...string) {
	var (
		ae      *apiError
		locked  *repo.LockedError
		hostKey *sftpstore.UnknownHostKeyError
		tooBig  *http.MaxBytesError
	)
	body := errorBody{Error: sentence(scrub(err.Error(), secrets...))}
	status := http.StatusInternalServerError
	switch {
	case errors.As(err, &ae):
		status, body.Code = ae.status, ae.code
	case errors.As(err, &hostKey):
		status, body.Code = http.StatusConflict, "host_key"
		body.Fingerprint, body.Host = hostKey.Fingerprint, hostKey.Host
	case errors.Is(err, app.ErrBusy):
		status, body.Code = http.StatusConflict, "busy"
	case errors.Is(err, app.ErrNotConfigured):
		status, body.Code = http.StatusConflict, "not_configured"
	case errors.As(err, &locked):
		status, body.Code = http.StatusConflict, "locked"
	case errors.Is(err, repo.ErrNotFound), errors.Is(err, repo.ErrNoRepository), errors.Is(err, backupapp.ErrNotFound):
		status, body.Code = http.StatusNotFound, "not_found"
	case errors.Is(err, repo.ErrExists):
		status, body.Code = http.StatusConflict, "bad_request"
	case errors.As(err, &tooBig):
		status, body.Code = http.StatusRequestEntityTooLarge, "bad_request"
		body.Error = "The request is too large."
	default:
		body.Code = "internal"
		if r.Context().Err() == nil {
			s.logf("server: %s %q: %s", r.Method, r.URL.Path, body.Error)
		}
	}
	writeJSON(w, status, body)
}

var scrubPatterns = []struct {
	re   *regexp.Regexp
	with string
}{
	// user:password@ in URLs
	{regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)[^/\s"']*@`), "${1}[redacted]@"},
	{regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9+/=._~-]{8,}`), "${1} [redacted]"},
	// name=value and name: value, including signed query strings
	{regexp.MustCompile(`(?i)([a-z0-9_-]*(?:password|passwd|passphrase|secret|token|signature|credential|authorization|api[_-]?key|access[_-]?key|account[_-]?key|recovery[_-]?key)[a-z0-9_-]*["']?\s*[=:]\s*)("[^"]*"|'[^']*'|[^\s&,;"']+)`), "${1}[redacted]"},
}

// scrub removes secrets from the text of an error: those given, and anything
// that looks like one.
func scrub(msg string, secrets ...string) string {
	for _, v := range secrets {
		if len(v) >= 3 {
			msg = strings.ReplaceAll(msg, v, "[redacted]")
		}
	}
	for _, p := range scrubPatterns {
		msg = p.re.ReplaceAllString(msg, p.with)
	}
	const limit = 1000
	if len(msg) > limit {
		cut := limit
		for cut > 0 && !utf8.RuneStart(msg[cut]) {
			cut--
		}
		msg = msg[:cut] + "..."
	}
	return msg
}

// sentence capitalises an error message for people.
func sentence(s string) string {
	r, n := utf8.DecodeRuneInString(s)
	if n == 0 {
		return s
	}
	return string(unicode.ToUpper(r)) + s[n:]
}

func toString(v any) string { return fmt.Sprint(v) }

// decode reads exactly one JSON object with no unknown fields.
func decode(r *http.Request, v any) error {
	data, err := io.ReadAll(r.Body)
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			return err
		}
		return badRequest("The request could not be read.")
	}
	text := strings.TrimSpace(string(data))
	if !strings.HasPrefix(text, "{") {
		return badRequest("The request body must be a JSON object.")
	}
	dec := json.NewDecoder(strings.NewReader(text))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		// Syntax and type errors name fields and offsets, never values.
		return badRequest("Bad JSON: %s", strings.TrimPrefix(err.Error(), "json: "))
	}
	if dec.InputOffset() != int64(len(text)) {
		return badRequest("Bad JSON: there is something after the object.")
	}
	return nil
}
