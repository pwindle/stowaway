package s3store

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"stowaway/internal/storage"
)

func trust(c *tls.Config, srv *httptest.Server) *tls.Config {
	if c == nil {
		c = &tls.Config{}
	}
	c = c.Clone()
	c.RootCAs = x509.NewCertPool()
	c.RootCAs.AddCert(srv.Certificate())
	return c
}

// A connection that is recorded today must not be readable by the quantum
// computers of tomorrow, if the server can do that.
func TestQuantumSafeConnection(t *testing.T) {
	var curve atomic.Uint32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		curve.Store(uint32(r.TLS.CurveID))
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	b, err := open(t.Context(), storage.Config{Params: map[string]string{"endpoint": srv.URL, "bucket": "vault", "access_key": "a", "region": "r"}, Secrets: map[string]string{"secret_key": "s"}},
		func(tr *http.Transport) { tr.TLSClientConfig = trust(tr.TLSClientConfig, srv) })
	if err == nil {
		err = b.List(t.Context(), "", func(storage.Info) error { return nil })
	}
	if err == nil {
		t.Error("the server refuses everything")
	}
	if got := tls.CurveID(curve.Load()); got != tls.X25519MLKEM768 {
		t.Errorf("the key exchange is %v (%v)", got, err)
	}
}
