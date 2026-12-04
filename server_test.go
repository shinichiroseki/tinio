package main

import (
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestBucketAndObjectLifecycle(t *testing.T) {
	root := t.TempDir()
	st, err := newStore(root)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config{accessKey: "test-access", secretKey: "test-secret", region: "us-east-1"}
	handler := &s3Handler{store: st, auth: cfg}

	request := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://example.test"+path, strings.NewReader(body))
		signTestRequest(req, cfg)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)
		return recorder
	}

	if got := request(http.MethodPut, "/test-bucket", "").Code; got != http.StatusOK {
		t.Fatalf("create bucket: status %d", got)
	}
	if got := request(http.MethodPut, "/test-bucket/greeting.txt", "hello").Code; got != http.StatusOK {
		t.Fatalf("put object: status %d", got)
	}
	get := request(http.MethodGet, "/test-bucket/greeting.txt", "")
	if get.Code != http.StatusOK || get.Body.String() != "hello" {
		t.Fatalf("get object: status %d, body %q", get.Code, get.Body.String())
	}
	list := request(http.MethodGet, "/test-bucket?list-type=2", "")
	if list.Code != http.StatusOK {
		t.Fatalf("list objects: status %d, body %s", list.Code, list.Body.String())
	}
	var result listBucketResult
	if err := xml.Unmarshal(list.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Contents) != 1 || result.Contents[0].Key != "greeting.txt" {
		t.Fatalf("unexpected object listing: %+v", result.Contents)
	}
	if got := request(http.MethodDelete, "/test-bucket", "").Code; got != http.StatusConflict {
		t.Fatalf("delete nonempty bucket: status %d", got)
	}
	if got := request(http.MethodDelete, "/test-bucket/greeting.txt", "").Code; got != http.StatusNoContent {
		t.Fatalf("delete object: status %d", got)
	}
	if got := request(http.MethodDelete, "/test-bucket", "").Code; got != http.StatusNoContent {
		t.Fatalf("delete empty bucket: status %d", got)
	}
	if _, err := os.Stat(st.bucketPath("test-bucket")); !os.IsNotExist(err) {
		t.Fatalf("bucket directory still exists: %v", err)
	}
}

func TestObjectWriteRejectsInvalidPayloadHash(t *testing.T) {
	st, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.createBucket("test-bucket"); err != nil {
		t.Fatal(err)
	}
	cfg := config{accessKey: "test-access", secretKey: "test-secret", region: "us-east-1"}
	req := httptest.NewRequest(http.MethodPut, "http://example.test/test-bucket/key", strings.NewReader("payload"))
	signTestRequest(req, cfg)
	req.Body = io.NopCloser(strings.NewReader("changed"))
	recorder := httptest.NewRecorder()
	(&s3Handler{store: st, auth: cfg}).ServeHTTP(recorder, req)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("expected bad digest response, got %d: %s", recorder.Code, recorder.Body.String())
	}
	dataPath, metadataPath := st.objectPaths("test-bucket", "key")
	if _, err := os.Stat(dataPath); !os.IsNotExist(err) {
		t.Fatalf("object data should not be committed: %v", err)
	}
	if _, err := os.Stat(metadataPath); !os.IsNotExist(err) {
		t.Fatalf("object metadata should not be committed: %v", err)
	}
}

func TestListObjectsV2Pagination(t *testing.T) {
	st, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.createBucket("test-bucket"); err != nil {
		t.Fatal(err)
	}
	cfg := config{accessKey: "test-access", secretKey: "test-secret", region: "us-east-1"}
	handler := &s3Handler{store: st, auth: cfg}
	request := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://example.test"+path, strings.NewReader(body))
		signTestRequest(req, cfg)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)
		return recorder
	}
	for _, key := range []string{"a.txt", "b.txt"} {
		if got := request(http.MethodPut, "/test-bucket/"+key, key).Code; got != http.StatusOK {
			t.Fatalf("put %s: status %d", key, got)
		}
	}

	first := request(http.MethodGet, "/test-bucket?list-type=2&max-keys=1", "")
	if first.Code != http.StatusOK {
		t.Fatalf("first page: status %d: %s", first.Code, first.Body.String())
	}
	var firstPage listBucketResult
	if err := xml.Unmarshal(first.Body.Bytes(), &firstPage); err != nil {
		t.Fatal(err)
	}
	if !firstPage.IsTruncated || firstPage.KeyCount != 1 || firstPage.NextContinuationToken == "" {
		t.Fatalf("expected a continuation token, got %+v", firstPage)
	}

	next := request(http.MethodGet, "/test-bucket?list-type=2&max-keys=1&continuation-token="+firstPage.NextContinuationToken, "")
	if next.Code != http.StatusOK {
		t.Fatalf("next page: status %d: %s", next.Code, next.Body.String())
	}
	var nextPage listBucketResult
	if err := xml.Unmarshal(next.Body.Bytes(), &nextPage); err != nil {
		t.Fatal(err)
	}
	if nextPage.IsTruncated || nextPage.KeyCount != 1 || len(nextPage.Contents) != 1 ||
		nextPage.Contents[0].Key != "b.txt" {
		t.Fatalf("unexpected second page: %+v", nextPage)
	}
}

