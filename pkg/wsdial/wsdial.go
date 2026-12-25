// Package wsdial dials websockets without reusing pooled HTTP connections.
package wsdial

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
	"time"

	"github.com/coder/websocket"
	"github.com/sirupsen/logrus"
)

// httpClient has keep-alives turned off. When a handshake fails with a short
// error body (a proxy's 502, say), the websocket library reads it to EOF and
// net/http would return the connection to the idle pool. The next dial would
// then reuse it, skip the DNS lookup and keep talking to the same, possibly
// stale, IP. A websocket connection is never reused for HTTP anyway, so
// nothing is lost by turning keep-alives off.
var httpClient = newHTTPClient(nil)

// rootCAs are the CAs trusted by DialAnyTime's second attempt, nil for the
// system's. Only tests set it.
var rootCAs *x509.CertPool

func newHTTPClient(tlsConfig *tls.Config) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DisableKeepAlives = true
	if tlsConfig != nil {
		tr.TLSClientConfig = tlsConfig
	}
	return &http.Client{Transport: tr}
}

// Dial is websocket.Dial with a client that dials a fresh connection, and
// resolves DNS again, every time.
func Dial(ctx context.Context, u string, header http.Header) (*websocket.Conn, *http.Response, error) {
	return dial(ctx, httpClient, u, header)
}

func dial(ctx context.Context, client *http.Client, u string, header http.Header) (*websocket.Conn, *http.Response, error) {
	return websocket.Dial(ctx, u, &websocket.DialOptions{
		HTTPClient: client,
		HTTPHeader: header,
	})
}

// DialAnyTime is Dial for a machine whose clock may be wrong. When the
// server's certificate is refused only because of its dates, it dials again
// and verifies the certificate as of the day it was issued. Everything else
// about it, its issuer and the host name included, is checked as usual.
//
// A machine without a battery-backed clock and without NTP can be weeks off,
// and the tunnel may be the only way in to fix it. The price is that a
// certificate that really has expired is accepted too.
//
// timeout is for each of the two attempts. Shared between them, a link where
// one takes more than half of it would never connect.
func DialAnyTime(ctx context.Context, timeout time.Duration, u string, header http.Header) (*websocket.Conn, *http.Response, error) {
	c, resp, err := dialTimeout(ctx, timeout, httpClient, u, header)
	issued, ok := refusedForDates(err)
	if !ok {
		return c, resp, err
	}
	logrus.Warnf("the clock (%s) or the server's certificate is wrong, connecting without checking the certificate's dates: %s",
		time.Now().UTC().Format(time.RFC3339), err)
	return dialTimeout(ctx, timeout, newHTTPClient(&tls.Config{
		RootCAs: rootCAs,
		Time:    func() time.Time { return issued },
	}), u, header)
}

// dialTimeout is dial with a timeout for the handshake. The connection
// outlives it.
func dialTimeout(ctx context.Context, timeout time.Duration, client *http.Client, u string, header http.Header) (*websocket.Conn, *http.Response, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return dial(ctx, client, u, header)
}

// refusedForDates reports whether err is a server certificate outside its
// validity period, and when that certificate was issued.
func refusedForDates(err error) (issued time.Time, ok bool) {
	var verify *tls.CertificateVerificationError
	var invalid x509.CertificateInvalidError
	if !errors.As(err, &verify) || len(verify.UnverifiedCertificates) == 0 ||
		!errors.As(verify.Err, &invalid) || invalid.Reason != x509.Expired {
		return time.Time{}, false
	}
	return verify.UnverifiedCertificates[0].NotBefore, true
}
