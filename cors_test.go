package main

import (
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBucketCORSConfigurationAndPreflight(t *testing.T) {
	st, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.createBucket("test-bucket"); err != nil {
		t.Fatal(err)
	}
	cfg := config{accessKey: "test-access", secretKey: "test-secret", region: "us-east-1"}
	handler := &s3Handler{store: st, auth: cfg}

	body := `<CORSConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><CORSRule><AllowedOrigin>https://*.example.test</AllowedOrigin><AllowedMethod>PUT</AllowedMethod><AllowedMethod>GET</AllowedMethod><AllowedHeader>content-type</AllowedHeader><AllowedHeader>x-amz-*</AllowedHeader><ExposeHeader>ETag</ExposeHeader><MaxAgeSeconds>600</MaxAgeSeconds></CORSRule></CORSConfiguration>`
	put := httptest.NewRequest(http.MethodPut, "http://example.test/test-bucket?cors", strings.NewReader(body))
	signTestRequest(put, cfg)
	putResponse := httptest.NewRecorder()
	handler.ServeHTTP(putResponse, put)
	if putResponse.Code != http.StatusOK {
		t.Fatalf("put CORS config: status %d, body %s", putResponse.Code, putResponse.Body.String())
	}

	get := httptest.NewRequest(http.MethodGet, "http://example.test/test-bucket?cors", nil)
	signTestRequest(get, cfg)
	getResponse := httptest.NewRecorder()
	handler.ServeHTTP(getResponse, get)
	if getResponse.Code != http.StatusOK {
		t.Fatalf("get CORS config: status %d, body %s", getResponse.Code, getResponse.Body.String())
	}
	var got corsConfiguration
	if err := xml.Unmarshal(getResponse.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Rules) != 1 || got.Rules[0].AllowedMethods[0] != http.MethodPut {
		t.Fatalf("unexpected CORS configuration: %+v", got)
	}

	preflight := httptest.NewRequest(http.MethodOptions, "http://example.test/test-bucket/object.txt", nil)
	preflight.Header.Set("Origin", "https://app.example.test")
	preflight.Header.Set("Access-Control-Request-Method", http.MethodPut)
	preflight.Header.Set("Access-Control-Request-Headers", "content-type, x-amz-date")
	preflightResponse := httptest.NewRecorder()
	handler.ServeHTTP(preflightResponse, preflight)
	if preflightResponse.Code != http.StatusOK {
		t.Fatalf("preflight: status %d, body %s", preflightResponse.Code, preflightResponse.Body.String())
	}
	wantHeaders := map[string]string{
		"Access-Control-Allow-Origin":   "https://app.example.test",
		"Access-Control-Allow-Methods":  "PUT, GET",
		"Access-Control-Allow-Headers":  "content-type, x-amz-date",
		"Access-Control-Expose-Headers": "ETag",
		"Access-Control-Max-Age":        "600",
	}
	for name, want := range wantHeaders {
		if got := preflightResponse.Header().Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if got := preflightResponse.Header().Values("Vary"); len(got) != 3 {
		t.Errorf("Vary headers = %v, want Origin and both Access-Control-Request headers", got)
	}

	actual := httptest.NewRequest(http.MethodGet, "http://example.test/test-bucket/missing", nil)
	actual.Header.Set("Origin", "https://app.example.test")
	signTestRequest(actual, cfg)
	actualResponse := httptest.NewRecorder()
	handler.ServeHTTP(actualResponse, actual)
	if actualResponse.Code != http.StatusNotFound ||
		actualResponse.Header().Get("Access-Control-Allow-Origin") != "https://app.example.test" {
		t.Fatalf("actual CORS response: status %d, headers %v", actualResponse.Code, actualResponse.Header())
	}

	if err := st.deleteBucketCORS("test-bucket"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.getBucketCORS("test-bucket"); err != errNoSuchCORSConfiguration {
		t.Fatalf("get deleted config error = %v, want %v", err, errNoSuchCORSConfiguration)
	}
}

func TestBucketCORSRejectsInvalidRules(t *testing.T) {
	st, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.createBucket("test-bucket"); err != nil {
		t.Fatal(err)
	}
	cfg := config{accessKey: "test-access", secretKey: "test-secret", region: "us-east-1"}
	body := `<CORSConfiguration><CORSRule><AllowedOrigin>*</AllowedOrigin><AllowedMethod>TRACE</AllowedMethod></CORSRule></CORSConfiguration>`
	req := httptest.NewRequest(http.MethodPut, "http://example.test/test-bucket?cors", strings.NewReader(body))
	signTestRequest(req, cfg)
	response := httptest.NewRecorder()
	(&s3Handler{store: st, auth: cfg}).ServeHTTP(response, req)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("invalid config status = %d, want %d: %s", response.Code, http.StatusBadRequest, response.Body.String())
	}
	if _, err := os.Stat(filepath.Join(st.bucketPath("test-bucket"), "cors.xml")); !os.IsNotExist(err) {
		t.Fatalf("invalid config should not be saved: %v", err)
	}
}

func TestCORSPreflightRejectsUnmatchedOrigin(t *testing.T) {
	st, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.createBucket("test-bucket"); err != nil {
		t.Fatal(err)
	}
	if err := st.putBucketCORS("test-bucket", corsConfiguration{Rules: []corsRule{{
		AllowedOrigins: []string{"https://allowed.example.test"},
		AllowedMethods: []string{http.MethodGet},
	}}}); err != nil {
		t.Fatal(err)
	}
	handler := &s3Handler{store: st}
	for _, test := range []struct {
		name    string
		origin  string
		headers string
	}{
		{name: "origin"},
		{name: "requested header", origin: "https://allowed.example.test", headers: "x-secret"},
	} {
		t.Run(test.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodOptions, "http://example.test/test-bucket/key", nil)
			origin := test.origin
			if origin == "" {
				origin = "https://other.example.test"
			}
			req.Header.Set("Origin", origin)
			req.Header.Set("Access-Control-Request-Method", http.MethodGet)
			req.Header.Set("Access-Control-Request-Headers", test.headers)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, req)
			if response.Code != http.StatusForbidden {
				t.Fatalf("preflight status = %d, want %d", response.Code, http.StatusForbidden)
			}
		})
	}
}
