package webdavstore

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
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
	c := newClient()
	c.Transport.(*http.Transport).TLSClientConfig = trust(c.Transport.(*http.Transport).TLSClientConfig, srv)
	res, err := c.Get(srv.URL)
	if err == nil {
		res.Body.Close()
	}
	if got := tls.CurveID(curve.Load()); got != tls.X25519MLKEM768 {
		t.Errorf("the key exchange is %v", got)
	}
}
