//go:build curlfp

package tlsclient

/*
#include <curl/curl.h>

*/
import "C"

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kitech/touse/curlfp"
)

const curlOptNoSignal = int(C.CURLOPT_NOSIGNAL)

var curlfpInitOnce sync.Once

// curlfpTargets maps the bogdanfinn profile names used across fedlet to the
// closest curl-impersonate target. Any other value is passed through so
// TLS_CLIENT_PROFILE can name a curl-impersonate target directly.
var curlfpTargets = map[string]string{
	"chrome_131":         "chrome131",
	"chrome_131_android": "chrome131_android",
	"safari_ios_17_0":    "safari17_2_ios",
	"safari_17_0":        "safari17_0",
	"okhttp4_android_10": "chrome131_android",
	"firefox_133":        "firefox133",
}

func curlfpTarget(profile string) string {
	if t, ok := curlfpTargets[profile]; ok {
		return t
	}
	return profile
}

func newDoer(cfg Config) (Doer, error) {
	curlfpInitOnce.Do(func() {
		if code := curlfp.Global_init(curlfp.CURL_GLOBAL_DEFAULT); code != curlfp.CURLE_OK {
			log.Printf("tlsclient: curlfp global init: %s", curlfp.Easy_strerror(code))
		}
	})
	target := curlfpTarget(cfg.Profile)
	e := curlfp.Easy_init()
	if e == nil {
		return nil, fmt.Errorf("tlsclient: curlfp easy init failed")
	}
	if code := e.Impersonate(target, true); code != curlfp.CURLE_OK {
		e.Cleanup()
		return nil, fmt.Errorf("tlsclient: curlfp impersonate %q: %s", target, curlfp.Easy_strerror(code))
	}
	return &doer{
		e:        e,
		target:   target,
		timeout:  cfg.Timeout,
		proxy:    cfg.ProxyURL,
		order:    cfg.HeaderOrder,
		jar:      cfg.Jar,
		follow:   !cfg.NoRedirect && cfg.Redirect == nil,
		redirect: cfg.Redirect,
	}, nil
}

type doer struct {
	mu       sync.Mutex
	e        *curlfp.Easy
	target   string
	timeout  time.Duration
	proxy    string
	order    []string
	jar      http.CookieJar
	follow   bool
	redirect func(req *http.Request, via []*http.Request) error
}

func (d *doer) CloseIdleConnections() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.e == nil {
		return
	}
	d.e.Cleanup()
	d.e = curlfp.Easy_init()
	if d.e != nil {
		if code := d.e.Impersonate(d.target, true); code != curlfp.CURLE_OK {
			log.Printf("tlsclient: curlfp re-impersonate %q: %s", d.target, curlfp.Easy_strerror(code))
			d.e.Cleanup()
			d.e = nil
		}
	}
}

func (d *doer) Do(req *http.Request) (*http.Response, error) {
	if d.redirect != nil {
		return followRedirects(d.roundTrip, d.redirect, req)
	}
	return d.roundTrip(req)
}

// roundTrip performs one request on the shared easy handle. libcurl easy
// handles are not concurrency-safe, so the whole exchange is serialized.
func (d *doer) roundTrip(req *http.Request) (*http.Response, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.e == nil {
		return nil, fmt.Errorf("tlsclient: curlfp easy handle unavailable")
	}
	if d.jar != nil {
		for _, ck := range d.jar.Cookies(req.URL) {
			req.AddCookie(ck)
		}
	}
	d.e.Reset()
	if code := d.e.Impersonate(d.target, true); code != curlfp.CURLE_OK {
		return nil, fmt.Errorf("tlsclient: curlfp impersonate %q: %s", d.target, curlfp.Easy_strerror(code))
	}
	list, err := d.setopt(req)
	if err != nil {
		return nil, err
	}
	if list != nil {
		defer list.Free()
	}
	var body, headers bytes.Buffer
	if code := d.e.Setopt(curlfp.CURLOPT_WRITEFUNCTION, curlfp.WriteCallback(func(data []byte) int {
		n, _ := body.Write(data)
		return n
	})); code != curlfp.CURLE_OK {
		return nil, fmt.Errorf("tlsclient: curlfp write callback: %s", curlfp.Easy_strerror(code))
	}
	if code := d.e.Setopt(curlfp.CURLOPT_HEADERFUNCTION, curlfp.HeaderCallback(func(data []byte) int {
		n, _ := headers.Write(data)
		return n
	})); code != curlfp.CURLE_OK {
		return nil, fmt.Errorf("tlsclient: curlfp header callback: %s", curlfp.Easy_strerror(code))
	}
	if code := d.e.Perform(); code != curlfp.CURLE_OK {
		return nil, fmt.Errorf("tlsclient: curlfp perform: %s", curlfp.Easy_strerror(code))
	}
	resp := parseCurlResponse(headers.Bytes(), req)
	resp.Body = decodeBody(resp.Header.Get("Content-Encoding"), io.NopCloser(bytes.NewReader(body.Bytes())))
	if d.jar != nil {
		d.jar.SetCookies(req.URL, resp.Cookies())
	}
	return resp, nil
}

func (d *doer) setopt(req *http.Request) (*curlfp.Slist, error) {
	set := func(opt int, val any) error {
		if code := d.e.Setopt(opt, val); code != curlfp.CURLE_OK {
			return fmt.Errorf("tlsclient: curlfp setopt %d: %s", opt, curlfp.Easy_strerror(code))
		}
		return nil
	}
	if err := set(curlfp.CURLOPT_URL, req.URL.String()); err != nil {
		return nil, err
	}
	if err := set(curlOptNoSignal, 1); err != nil {
		return nil, err
	}
	if err := set(curlfp.CURLOPT_FOLLOWLOCATION, d.follow); err != nil {
		return nil, err
	}
	if d.follow {
		if err := set(curlfp.CURLOPT_MAXREDIRS, 10); err != nil {
			return nil, err
		}
	}
	if d.timeout > 0 {
		if err := set(curlfp.CURLOPT_TIMEOUT_MS, int64(d.timeout/time.Millisecond)); err != nil {
			return nil, err
		}
	}
	if d.proxy != "" {
		if err := set(int(C.CURLOPT_PROXY), d.proxy); err != nil {
			return nil, err
		}
	}
	var list *curlfp.Slist
	if req.Host != "" && req.Host != req.URL.Host {
		list = buildHeaderList(req, d.order, "Host: "+req.Host)
	} else {
		list = buildHeaderList(req, d.order, "")
	}
	if list != nil {
		if err := set(curlfp.CURLOPT_HTTPHEADER, list); err != nil {
			return nil, err
		}
	}
	var payload []byte
	if req.Body != nil {
		var err error
		payload, err = io.ReadAll(req.Body)
		req.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("tlsclient: read request body: %w", err)
		}
	}
	switch req.Method {
	case "GET", "":
		if err := set(curlfp.CURLOPT_HTTPGET, 1); err != nil {
			return nil, err
		}
	case "HEAD":
		if err := set(curlfp.CURLOPT_NOBODY, 1); err != nil {
			return nil, err
		}
	case "POST":
		if err := set(curlfp.CURLOPT_POST, 1); err != nil {
			return nil, err
		}
	default:
		if err := set(curlfp.CURLOPT_CUSTOMREQUEST, req.Method); err != nil {
			return nil, err
		}
	}
	if payload != nil {
		if err := set(curlfp.CURLOPT_POSTFIELDS, payload); err != nil {
			return nil, err
		}
		if err := set(curlfp.CURLOPT_POSTFIELDSIZE, len(payload)); err != nil {
			return nil, err
		}
	}
	return list, nil
}

// buildHeaderList turns req.Header into a curl slist, respecting HeaderOrder
// and avoiding zstd (which the decodeBody helper does not unpack).
func buildHeaderList(req *http.Request, order []string, extra string) *curlfp.Slist {
	keys := make([]string, 0, len(req.Header)+2)
	for k := range req.Header {
		keys = append(keys, k)
	}
	rank := make(map[string]int, len(order))
	for i, k := range order {
		rank[strings.ToLower(k)] = i
	}
	sort.Slice(keys, func(i, j int) bool {
		ri, oki := rank[strings.ToLower(keys[i])]
		rj, okj := rank[strings.ToLower(keys[j])]
		if oki || okj {
			if !oki {
				ri = len(order)
			}
			if !okj {
				rj = len(order)
			}
			if ri != rj {
				return ri < rj
			}
		}
		return keys[i] < keys[j]
	})
	var list *curlfp.Slist
	for _, k := range keys {
		if strings.EqualFold(k, "Host") || strings.EqualFold(k, "Content-Length") {
			continue
		}
		for _, v := range req.Header[k] {
			list = list.Append(k + ": " + v)
		}
	}
	if req.Header.Get("Accept-Encoding") == "" {
		list = list.Append("Accept-Encoding: gzip, deflate, br")
	}
	if extra != "" {
		list = list.Append(extra)
	}
	return list
}

// parseCurlResponse extracts the final HTTP status and headers collected by
// CURLOPT_HEADERFUNCTION (redirect chains leave multiple response blocks).
func parseCurlResponse(raw []byte, req *http.Request) *http.Response {
	status := "200 OK"
	statusCode := 200
	proto := "HTTP/1.1"
	h := make(http.Header)
	var lastKey string
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "HTTP/") {
			fields := strings.Fields(line)
			proto = fields[0]
			statusCode = 200
			reason := ""
			if len(fields) > 1 {
				if n, err := strconv.Atoi(fields[1]); err == nil {
					statusCode = n
				}
			}
			if len(fields) > 2 {
				reason = strings.Join(fields[2:], " ")
			}
			status = proto + " " + strconv.Itoa(statusCode)
			if reason != "" {
				status += " " + reason
			}
			h = make(http.Header)
			lastKey = ""
			continue
		}
		if line[0] == ' ' || line[0] == '\t' {
			if lastKey != "" {
				h[lastKey] = append(h[lastKey], strings.TrimSpace(line))
			}
			continue
		}
		idx := strings.IndexByte(line, ':')
		if idx <= 0 {
			continue
		}
		lastKey = http.CanonicalHeaderKey(strings.TrimSpace(line[:idx]))
		h.Add(lastKey, strings.TrimSpace(line[idx+1:]))
	}
	major, minor := 1, 1
	if strings.HasPrefix(proto, "HTTP/2") {
		major, minor = 2, 0
	}
	contentLength := int64(-1)
	if v := h.Get("Content-Length"); v != "" {
		if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
			contentLength = n
		}
	}
	return &http.Response{
		Status:        status,
		StatusCode:    statusCode,
		Proto:         proto,
		ProtoMajor:    major,
		ProtoMinor:    minor,
		Header:        h,
		ContentLength: contentLength,
		Request:       req,
	}
}
