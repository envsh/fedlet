//go:build !curlfp

package tlsclient

import (
	"fmt"
	"net/http"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
	tls_client "github.com/bogdanfinn/tls-client"
	"github.com/bogdanfinn/tls-client/profiles"
)

func newDoer(cfg Config) (Doer, error) {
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
		Body:          decodeBody(fresp.Header.Get("Content-Encoding"), fresp.Body),
		ContentLength: fresp.ContentLength,
		Request:       req,
	}
}
