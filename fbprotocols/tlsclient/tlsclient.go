// Package tlsclient exposes an optional browser-impersonating HTTP doer.
//
// Go's default transport has a distinctive TLS and HTTP/2 fingerprint. When
// TLS_CLIENT is enabled this package hands requests to bogdanfinn/tls-client
// with a real browser profile, so the wire fingerprint matches the User-Agent
// and header set the caller sends. It is opt-in and generic: any protocol can
// use it.
package tlsclient

import (
	"compress/gzip"
	"compress/zlib"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/andybalholm/brotli"
	fhttp "github.com/bogdanfinn/fhttp"
	tls_client "github.com/bogdanfinn/tls-client"
	"github.com/bogdanfinn/tls-client/profiles"
)

// Doer is the net/http-shaped interface a protocol needs.
type Doer interface {
	Do(req *http.Request) (*http.Response, error)
}

// Config describes one impersonating client.
type Config struct {
	Timeout     time.Duration
	Profile     string   // TLS_CLIENT_PROFILE override, e.g. "chrome_131"
	HeaderOrder []string // lowercase header names in wire order
	ProxyURL    string   // optional explicit proxy
	NoRedirect  bool     // surface 3xx instead of following it
}

// FromEnv builds a Doer from TLS_CLIENT / TLS_CLIENT_PROFILE. It returns
// (nil, nil) when TLS_CLIENT is not enabled, so callers keep their default
// client.
func FromEnv(cfg Config) (Doer, error) {
	if !EnvOn("TLS_CLIENT") {
		return nil, nil
	}
	if v := strings.TrimSpace(os.Getenv("TLS_CLIENT_PROFILE")); v != "" {
		cfg.Profile = v
	}
	if cfg.Profile == "" {
		cfg.Profile = "chrome_131"
	}
	profile, ok := profiles.MappedTLSClients[cfg.Profile]
	if !ok {
		return nil, fmt.Errorf("tlsclient: unknown profile %q", cfg.Profile)
	}
	opts := []tls_client.HttpClientOption{
		tls_client.WithClientProfile(profile),
		tls_client.WithRandomTLSExtensionOrder(),
	}
	if cfg.Timeout > 0 {
		opts = append(opts, tls_client.WithTimeoutSeconds(int(cfg.Timeout/time.Second)))
	}
	if cfg.ProxyURL != "" {
		opts = append(opts, tls_client.WithProxyUrl(cfg.ProxyURL))
	}
	c, err := tls_client.NewHttpClient(tls_client.NewNoopLogger(), opts...)
	if err != nil {
		return nil, fmt.Errorf("tlsclient: %w", err)
	}
	if cfg.NoRedirect {
		c.SetFollowRedirect(false)
	}
	return &doer{client: c, headerOrder: cfg.HeaderOrder}, nil
}

// EnvOn reports whether an environment switch is enabled (1/true/yes/on).
func EnvOn(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

type doer struct {
	client      tls_client.HttpClient
	headerOrder []string
}

func (d *doer) Do(req *http.Request) (*http.Response, error) {
	fr, err := toFHTTP(req, d.headerOrder)
	if err != nil {
		return nil, err
	}
	fresp, err := d.client.Do(fr)
	if err != nil {
		return nil, err
	}
	return fromFHTTP(fresp, req), nil
}

// toFHTTP converts a net/http request into the fhttp request the impersonating
// client needs, pinning the regular-header order when one is configured.
func toFHTTP(req *http.Request, order []string) (*fhttp.Request, error) {
	fr, err := fhttp.NewRequest(req.Method, req.URL.String(), req.Body)
	if err != nil {
		return nil, err
	}
	fr.Host = req.Host
	for k, vv := range req.Header {
		fr.Header[k] = vv
	}
	if len(order) > 0 {
		fr.Header[fhttp.HeaderOrderKey] = order
	}
	return fr, nil
}

// fromFHTTP converts the response back to net/http and undoes any
// content-encoding the impersonating client did not decode itself.
func fromFHTTP(fresp *fhttp.Response, req *http.Request) *http.Response {
	return &http.Response{
		Status:        fresp.Status,
		StatusCode:    fresp.StatusCode,
		Proto:         fresp.Proto,
		ProtoMajor:    fresp.ProtoMajor,
		ProtoMinor:    fresp.ProtoMinor,
		Header:        http.Header(fresp.Header),
		Body:          decodedBody(fresp),
		ContentLength: fresp.ContentLength,
		Request:       req,
	}
}

// decodedBody wraps the response body according to Content-Encoding: fhttp,
// unlike net/http's Transport, does not decode automatically.
func decodedBody(resp *fhttp.Response) io.ReadCloser {
	switch strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding"))) {
	case "gzip":
		zr, err := gzip.NewReader(resp.Body)
		if err != nil {
			return resp.Body
		}
		return zr
	case "br":
		return io.NopCloser(brotli.NewReader(resp.Body))
	case "deflate":
		zr, err := zlib.NewReader(resp.Body)
		if err != nil {
			return resp.Body
		}
		return zr
	}
	return resp.Body
}
