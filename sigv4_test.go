package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"
)

func TestVerifyRequestSigV4(t *testing.T) {
	cfg := config{accessKey: "test-access", secretKey: "test-secret", region: "us-east-1"}
	req := httptest.NewRequest(http.MethodPut, "http://example.test/test-bucket/hello%20world?z=last&a=first", strings.NewReader("payload"))
	signTestRequest(req, cfg)

	if err := verifyRequest(req, cfg); err != nil {
		t.Fatalf("valid signature rejected: %v", err)
	}
}

func TestVerifyRequestAcceptsCurl776EmptyPayload(t *testing.T) {
	cfg := config{accessKey: "test-access", secretKey: "test-secret", region: "us-east-1"}
	req := httptest.NewRequest(http.MethodPut, "http://example.test/test-bucket", http.NoBody)
	req.ContentLength = 0
	signTestRequestWithPayloadHeader(req, cfg, false)

	if err := verifyRequest(req, cfg); err != nil {
		t.Fatalf("curl 7.76-style signature rejected: %v", err)
	}
}

func TestVerifyRequestAcceptsCurl776HostWithoutPort(t *testing.T) {
	cfg := config{accessKey: "test-access", secretKey: "test-secret", region: "us-east-1"}
	req := httptest.NewRequest(http.MethodPut, "http://example.test:9000/test-bucket", http.NoBody)
	req.ContentLength = 0
	requestHost := req.Host
	req.Host = "example.test"
	signTestRequestWithPayloadHeader(req, cfg, false)
	req.Host = requestHost

	if err := verifyRequest(req, cfg); err != nil {
		t.Fatalf("curl 7.76-style signature with omitted host port rejected: %v", err)
	}
}

func TestVerifyRequestRejectsMissingPayloadHashForBody(t *testing.T) {
	cfg := config{accessKey: "test-access", secretKey: "test-secret", region: "us-east-1"}
	req := httptest.NewRequest(http.MethodPut, "http://example.test/test-bucket/key", strings.NewReader("payload"))
	signTestRequestWithPayloadHeader(req, cfg, false)

	if err := verifyRequest(req, cfg); err != errInvalidAuth {
		t.Fatalf("expected invalid auth for a body without payload hash, got %v", err)
	}
}

func TestVerifyRequestRejectsChangedPayload(t *testing.T) {
	cfg := config{accessKey: "test-access", secretKey: "test-secret", region: "us-east-1"}
	req := httptest.NewRequest(http.MethodPut, "http://example.test/test-bucket/key", strings.NewReader("payload"))
	signTestRequest(req, cfg)
	req.Body = io.NopCloser(strings.NewReader("changed"))

	if err := verifyRequest(req, cfg); err != nil {
		t.Fatalf("signature should validate before body is consumed: %v", err)
	}
	_, err := io.ReadAll(req.Body)
	if err != errPayloadHash {
		t.Fatalf("expected payload hash error, got %v", err)
	}
}

func signTestRequest(req *http.Request, cfg config) {
	signTestRequestWithPayloadHeader(req, cfg, true)
}

func signTestRequestWithPayloadHeader(req *http.Request, cfg config, includePayloadHeader bool) {
	body, _ := io.ReadAll(req.Body)
	req.Body = io.NopCloser(bytes.NewReader(body))
	hash := sha256.Sum256(body)
	payloadHash := hex.EncodeToString(hash[:])
	signTestRequestWithPayloadHash(req, cfg, payloadHash, includePayloadHeader)
}

func signTestRequestWithPayloadHash(req *http.Request, cfg config, payloadHash string, includePayloadHeader bool) {
	headers := []string{"host", "x-amz-date"}
	if includePayloadHeader {
		headers = append(headers, "x-amz-content-sha256")
		req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	}
	signTestRequestWithHeaders(req, cfg, payloadHash, headers)
}

func signTestRequestWithHeaders(req *http.Request, cfg config, payloadHash string, headers []string) {
	body, _ := io.ReadAll(req.Body)
	req.Body = io.NopCloser(bytes.NewReader(body))
	now := time.Now().UTC()
	date := now.Format("20060102")
	amzDate := now.Format("20060102T150405Z")
	req.Header.Set("X-Amz-Date", amzDate)
	sort.Strings(headers)
	canonical, _ := canonicalHeaders(req, headers)
	query, _ := canonicalQueryString(req.URL)
	canonicalRequest := strings.Join([]string{
		req.Method,
		canonicalURI(req.URL),
		query,
		canonical,
		strings.Join(headers, ";"),
		payloadHash,
	}, "\n")
	scope := date + "/" + cfg.region + "/s3/aws4_request"
	requestHash := sha256.Sum256([]byte(canonicalRequest))
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		scope,
		hex.EncodeToString(requestHash[:]),
	}, "\n")
	signature := hex.EncodeToString(hmacSHA256(
		deriveSigningKey(cfg.secretKey, date, cfg.region, "s3"),
		[]byte(stringToSign),
	))
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+cfg.accessKey+"/"+scope+
		", SignedHeaders="+strings.Join(headers, ";")+", Signature="+signature)
}
