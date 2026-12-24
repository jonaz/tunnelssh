package wsdial

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

const day = 24 * time.Hour

// handshakeDelay makes the servers' TLS handshake slow. Set it before serve.
var handshakeDelay time.Duration

type ca struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newCert(t *testing.T, tmpl *x509.Certificate, signer *ca) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	parent, parentKey := tmpl, key
	if signer != nil {
		parent, parentKey = signer.cert, signer.key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &key.PublicKey, parentKey)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert, key
}

func newCA(t *testing.T) *ca {
	t.Helper()
	cert, key := newCert(t, &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now().Add(-3650 * day), NotAfter: time.Now().Add(3650 * day),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}, nil)
	return &ca{cert, key}
}

// trust makes both of DialAnyTime's attempts trust only c.
func trust(t *testing.T, c *ca) {
	t.Helper()
	pool := x509.NewCertPool()
	pool.AddCert(c.cert)
	oldClient, oldRoots := httpClient, rootCAs
	httpClient, rootCAs = newHTTPClient(&tls.Config{RootCAs: pool}), pool
	t.Cleanup(func() { httpClient, rootCAs = oldClient, oldRoots })
}

// serve is a websocket server on 127.0.0.1 with a certificate from signer.
func serve(t *testing.T, signer *ca, from, to time.Time, ip string) string {
	t.Helper()
	cert, key := newCert(t, &x509.Certificate{
		SerialNumber: big.NewInt(2), NotBefore: from, NotAfter: to,
		IPAddresses: []net.IP{net.ParseIP(ip)},
		KeyUsage:    x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, signer)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c, err := websocket.Accept(w, r, nil); err == nil {
			_ = c.Write(r.Context(), websocket.MessageText, []byte("hello"))
			c.Close(websocket.StatusNormalClosure, "")
		}
	}))
	srv.TLS = &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{cert.Raw}, PrivateKey: key}},
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			time.Sleep(handshakeDelay)
			return nil, nil
		},
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return "wss" + strings.TrimPrefix(srv.URL, "https")
}

func dialAnyTime(ctx context.Context, u string, header http.Header) (*websocket.Conn, *http.Response, error) {
	return DialAnyTime(ctx, 5*time.Second, u, header)
}

func TestDialAnyTime(t *testing.T) {
	now := time.Now()
	trusted, other := newCA(t), newCA(t)
	tests := []struct {
		name     string
		signer   *ca
		from, to time.Time
		ip       string
		dial     bool // Dial connects
		anyTime  bool // DialAnyTime connects
	}{
		{"valid", trusted, now.Add(-day), now.Add(day), "127.0.0.1", true, true},
		{"not yet valid, as with a slow clock", trusted, now.Add(9 * day), now.Add(99 * day), "127.0.0.1", false, true},
		{"expired, as with a fast clock", trusted, now.Add(-99 * day), now.Add(-9 * day), "127.0.0.1", false, true},
		{"other CA", other, now.Add(-day), now.Add(day), "127.0.0.1", false, false},
		{"other host", trusted, now.Add(-day), now.Add(day), "127.0.0.2", false, false},
		{"not yet valid and other CA", other, now.Add(9 * day), now.Add(99 * day), "127.0.0.1", false, false},
		{"not yet valid and other host", trusted, now.Add(9 * day), now.Add(99 * day), "127.0.0.2", false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			trust(t, trusted)
			u := serve(t, tt.signer, tt.from, tt.to, tt.ip)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			for _, d := range []struct {
				name string
				dial func(context.Context, string, http.Header) (*websocket.Conn, *http.Response, error)
				want bool
			}{{"Dial", Dial, tt.dial}, {"DialAnyTime", dialAnyTime, tt.anyTime}} {
				c, _, err := d.dial(ctx, u, nil)
				if err == nil {
					c.CloseNow()
				}
				if (err == nil) != d.want {
					t.Errorf("%s: err = %v, want connected = %v", d.name, err, d.want)
				}
			}
		})
	}
}

// Each attempt has the whole timeout, and the connection outlives it.
func TestDialAnyTimeOnASlowLink(t *testing.T) {
	const timeout = time.Second
	handshakeDelay = timeout * 6 / 10
	t.Cleanup(func() { handshakeDelay = 0 })
	trusted := newCA(t)
	trust(t, trusted)
	u := serve(t, trusted, time.Now().Add(9*day), time.Now().Add(99*day), "127.0.0.1")
	c, _, err := DialAnyTime(context.Background(), timeout, u, nil)
	if err != nil {
		t.Fatalf("dial: %s", err)
	}
	defer c.CloseNow()
	time.Sleep(timeout)
	if _, msg, err := c.Read(context.Background()); err != nil || string(msg) != "hello" {
		t.Fatalf("read %q, %v after the timeout", msg, err)
	}
}
