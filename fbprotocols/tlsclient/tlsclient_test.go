package tlsclient

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/andybalholm/brotli"
	fhttp "github.com/bogdanfinn/fhttp"
)

func TestEnvOn(t *testing.T) {
	t.Setenv("TLS_CLIENT", "1")
	if !EnvOn("TLS_CLIENT") {
		t.Fatal("1 must be on")
	}
	t.Setenv("TLS_CLIENT", "off")
	if EnvOn("TLS_CLIENT") {
		t.Fatal("off must be off")
	}
}

func TestFromEnvDisabled(t *testing.T) {
	t.Setenv("TLS_CLIENT", "")
	d, err := FromEnv(Config{})
	if err != nil || d != nil {
		t.Fatalf("d=%v err=%v, want nil/nil", d, err)
	}
}

func TestFromEnvUnknownProfile(t *testing.T) {
	t.Setenv("TLS_CLIENT", "1")
	t.Setenv("TLS_CLIENT_PROFILE", "no_such_browser")
	if _, err := FromEnv(Config{}); err == nil {
		t.Fatal("unknown profile must error")
	}
}

func TestFromEnvNoRedirect(t *testing.T) {
	t.Setenv("TLS_CLIENT", "1")
	d, err := FromEnv(Config{NoRedirect: true})
	if err != nil || d == nil {
		t.Fatalf("d=%v err=%v", d, err)
	}
	if d.(*doer).client.GetFollowRedirect() {
		t.Fatal("NoRedirect must disable redirect following")
	}
}

func TestToFHTTPPinsOrder(t *testing.T) {
	req, err := http.NewRequest("POST", "https://example.com/api?x=1", strings.NewReader(`{"a":1}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Test", "v")
	req.Header.Set("Accept", "application/json")
	fr, err := toFHTTP(req, []string{"accept", "x-test"})
	if err != nil {
		t.Fatal(err)
	}
	if fr.Method != "POST" || fr.URL.String() != "https://example.com/api?x=1" {
		t.Fatalf("request = %s %s", fr.Method, fr.URL)
	}
	if got := fr.Header.Get("X-Test"); got != "v" {
		t.Fatalf("X-Test = %q", got)
	}
	order := fr.Header[fhttp.HeaderOrderKey]
	if len(order) != 2 || order[0] != "accept" || order[1] != "x-test" {
		t.Fatalf("order = %v", order)
	}
}

func TestFromFHTTPDecodes(t *testing.T) {
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write([]byte("gzip-body"))
	_ = zw.Close()

	var df bytes.Buffer
	dw := zlib.NewWriter(&df)
	_, _ = dw.Write([]byte("deflate-body"))
	_ = dw.Close()

	var br bytes.Buffer
	bw := brotli.NewWriter(&br)
	_, _ = bw.Write([]byte("br-body"))
	_ = bw.Close()

	cases := []struct {
		enc  string
		body []byte
		want string
	}{
		{"gzip", gz.Bytes(), "gzip-body"},
		{"deflate", df.Bytes(), "deflate-body"},
		{"br", br.Bytes(), "br-body"},
		{"", []byte("plain"), "plain"},
	}
	for _, tc := range cases {
		h := fhttp.Header{}
		if tc.enc != "" {
			h.Set("Content-Encoding", tc.enc)
		}
		resp := fromFHTTP(&fhttp.Response{StatusCode: 200, Header: h, Body: io.NopCloser(bytes.NewReader(tc.body))}, nil)
		got, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("%s: %v", tc.enc, err)
		}
		if string(got) != tc.want {
			t.Fatalf("%s: got %q want %q", tc.enc, got, tc.want)
		}
	}
}
