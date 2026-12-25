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
	"errors"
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
	if cfg.NoRedirect || cfg.Redirect != nil {
		c.SetFollowRedirect(false)
	}
	return &doer{client: c, headerOrder: cfg.HeaderOrder, jar: cfg.Jar, redirect: cfg.Redirect}, nil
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
	jar         http.CookieJar
	redirect    func(req *http.Request, via []*http.Request) error
}

func (d *doer) CloseIdleConnections() { d.client.CloseIdleConnections() }

func (d *doer) Do(req *http.Request) (*http.Response, error) {
	if d.redirect != nil {
		return followRedirects(d.roundTrip, d.redirect, req)
	}
	return d.roundTrip(req)
}

// roundTrip performs one request, applying the optional cookie jar.
func (d *doer) roundTrip(req *http.Request) (*http.Response, error) {
	if d.jar != nil {
		for _, ck := range d.jar.Cookies(req.URL) {
			req.AddCookie(ck)
		}
	}
	fr, err := toFHTTP(req, d.headerOrder)
	if err != nil {
		return nil, err
	}
	fresp, err := d.client.Do(fr)
	if err != nil {
		return nil, err
	}
	resp := fromFHTTP(fresp, req)
	if d.jar != nil {
		d.jar.SetCookies(req.URL, resp.Cookies())
	}
	return resp, nil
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
