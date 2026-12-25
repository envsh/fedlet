// Package tlsclient exposes an optional browser-impersonating HTTP doer.
//
// Go's default transport has a distinctive TLS and HTTP/2 fingerprint. When
// TLS_CLIENT is enabled this package hands requests to a browser-impersonating
// backend (bogdanfinn/tls-client by default; curl-impersonate when built with
// -tags curlfp), so the wire fingerprint matches the User-Agent and header set
// the caller sends. It is opt-in and generic: any protocol can use it.
package tlsclient

import (
	"compress/gzip"
	"compress/zlib"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/andybalholm/brotli"
)

// Doer is the net/http-shaped interface a protocol needs.
type Doer interface {
	Do(req *http.Request) (*http.Response, error)
	CloseIdleConnections()
}

// Config describes one impersonating client.
type Config struct {
	Timeout     time.Duration
	Profile     string         // TLS_CLIENT_PROFILE override, e.g. "chrome_131"
	HeaderOrder []string       // lowercase header names in wire order
	ProxyURL    string         // optional explicit proxy
	NoRedirect  bool           // surface 3xx instead of following it
	Jar         http.CookieJar // optional jar applied around each request
	// Redirect, when set, replaces the internal redirect handling with
	// net/http's CheckRedirect semantics.
	Redirect func(req *http.Request, via []*http.Request) error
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
	return newDoer(cfg)
}

// EnvOn reports whether an environment switch is enabled (1/true/yes/on).
func EnvOn(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// followRedirects reproduces net/http's CheckRedirect semantics on top of the
// non-following transport: the callback sees the next request (with
// req.Response set to the 3xx) and can stop with http.ErrUseLastResponse.
func followRedirects(do func(*http.Request) (*http.Response, error), check func(*http.Request, []*http.Request) error, req *http.Request) (*http.Response, error) {
	var via []*http.Request
	for i := 0; ; i++ {
		resp, err := do(req)
		if err != nil {
			return nil, err
		}
		loc := resp.Header.Get("Location")
		if resp.StatusCode < 300 || resp.StatusCode > 399 || loc == "" {
			return resp, nil
		}
		if i >= 10 {
			resp.Body.Close()
			return nil, errors.New("stopped after 10 redirects")
		}
		next, err := nextRedirect(req, resp)
		if err != nil {
			resp.Body.Close()
			return nil, err
		}
		if err := check(next, via); err != nil {
			if err == http.ErrUseLastResponse {
				return resp, nil
			}
			resp.Body.Close()
			return nil, err
		}
		via = append(via, req)
		resp.Body.Close()
		req = next
	}
}

// nextRedirect builds the follow-up request (net/http rules: 301/302/303 turn
// a non-GET/HEAD into GET; 307/308 keep method and body).
func nextRedirect(req *http.Request, resp *http.Response) (*http.Request, error) {
	u, err := req.URL.Parse(resp.Header.Get("Location"))
	if err != nil {
		return nil, err
	}
	next := *req
	next.URL = u
	next.Response = resp
	next.Header = req.Header.Clone()
	if u.Host != req.URL.Host {
		next.Header.Del("Authorization")
		next.Header.Del("Cookie")
	}
	if resp.StatusCode == 301 || resp.StatusCode == 302 || resp.StatusCode == 303 {
		if req.Method != "GET" && req.Method != "HEAD" {
			next.Method = "GET"
			next.Body = nil
			next.ContentLength = 0
		}
	}
	return &next, nil
}

// decodeBody wraps a body according to Content-Encoding. Some backends do not
// decode automatically, so callers normalize here.
func decodeBody(enc string, body io.ReadCloser) io.ReadCloser {
	switch strings.ToLower(strings.TrimSpace(enc)) {
	case "gzip":
		zr, err := gzip.NewReader(body)
		if err != nil {
			return body
		}
		return zr
	case "br":
		return io.NopCloser(brotli.NewReader(body))
	case "deflate":
		zr, err := zlib.NewReader(body)
		if err != nil {
			return body
		}
		return zr
	}
	return body
}
