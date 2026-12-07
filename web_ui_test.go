package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWebUIAssetsAreEmbeddedAndUnprotected(t *testing.T) {
	handler := &s3Handler{}
	request := httptest.NewRequest(http.MethodGet, "http://example.test/ui/", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("GET /ui/: status %d, body %s", response.Code, response.Body.String())
	}
	if !strings.Contains(response.Body.String(), "Tinio Storage Console") {
		t.Fatal("UI document was not served")
	}
	if got := response.Header().Get("Content-Security-Policy"); got == "" {
		t.Fatal("UI response is missing Content-Security-Policy")
	}

	request = httptest.NewRequest(http.MethodGet, "http://example.test/ui/app.js", nil)
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "signedRequest") {
		t.Fatalf("GET /ui/app.js: status %d, body %s", response.Code, response.Body.String())
	}

	request = httptest.NewRequest(http.MethodPost, "http://example.test/ui/", nil)
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /ui/: status %d, want %d", response.Code, http.StatusMethodNotAllowed)
	}
}
