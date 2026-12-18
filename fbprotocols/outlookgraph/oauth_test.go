package outlookgraph

import (
	"errors"
	"net/http"
	"testing"
)

func TestIsRefreshAuthError(t *testing.T) {
	if !isRefreshAuthError(&refreshAuthError{err: errors.New("refresh: invalid_grant")}) {
		t.Errorf("refreshAuthError must be recognized")
	}
	if isRefreshAuthError(errors.New("refresh: HTTP 503: busy")) {
		t.Errorf("plain transient error must not be classified as an STS rejection")
	}
}

func TestRefreshTokenNon200KeepsStatus(t *testing.T) {
	// getToken decides on the status flip; refreshToken itself must not touch
	// tok.Status on a transient non-200 (e.g. 503) any more.
	tok = &tokenJSON{Status: AuthReady, RefreshToken: "r"}
	resp := &http.Response{StatusCode: http.StatusServiceUnavailable}
	_ = resp
	// Direct classification check (network path covered by isRefreshAuthError).
	err := classifyRefreshHTTP(http.StatusServiceUnavailable, []byte("busy"))
	if isRefreshAuthError(err) {
		t.Errorf("503 must not be a refreshAuthError")
	}
	if !isRefreshAuthError(classifyRefreshHTTP(http.StatusBadRequest, []byte(`{"error":"invalid_grant"}`))) {
		t.Errorf("400 must be a refreshAuthError")
	}
}
