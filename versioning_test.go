package main

import (
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

const bucketVersioningBody = `<VersioningConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Status>%s</Status></VersioningConfiguration>`

type versioningHarness struct {
	t       *testing.T
	store   *store
	handler *s3Handler
	cfg     config
}

func newVersioningHarness(t *testing.T) *versioningHarness {
	t.Helper()
	st, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := config{accessKey: "test-access", secretKey: "test-secret", region: "us-east-1"}
	h := &versioningHarness{t: t, store: st, handler: &s3Handler{store: st, auth: cfg}, cfg: cfg}
	if got := h.do(http.MethodPut, "/test-bucket", "").Code; got != http.StatusOK {
		t.Fatalf("create bucket: status %d", got)
	}
	return h
}

func (h *versioningHarness) do(method, path, body string) *httptest.ResponseRecorder {
	h.t.Helper()
	req := httptest.NewRequest(method, "http://example.test"+path, strings.NewReader(body))
	signTestRequest(req, h.cfg)
	recorder := httptest.NewRecorder()
	h.handler.ServeHTTP(recorder, req)
	return recorder
}

func (h *versioningHarness) setVersioning(status string) {
	h.t.Helper()
	if got := h.do(http.MethodPut, "/test-bucket?versioning", fmt.Sprintf(bucketVersioningBody, status)).Code; got != http.StatusOK {
		h.t.Fatalf("set versioning %s: status %d", status, got)
	}
}

// put writes an object and returns its version ID header (empty if unversioned).
func (h *versioningHarness) put(key, body string) string {
	h.t.Helper()
	response := h.do(http.MethodPut, "/test-bucket/"+key, body)
	if response.Code != http.StatusOK {
		h.t.Fatalf("put %s: status %d: %s", key, response.Code, response.Body.String())
	}
	return response.Header().Get("x-amz-version-id")
}

func (h *versioningHarness) expectBody(path string, want string, wantVersion string) {
	h.t.Helper()
	response := h.do(http.MethodGet, path, "")
	if response.Code != http.StatusOK || response.Body.String() != want {
		h.t.Fatalf("GET %s: status %d, body %q; want %q", path, response.Code, response.Body.String(), want)
	}
	if got := response.Header().Get("x-amz-version-id"); got != wantVersion {
		h.t.Fatalf("GET %s: version %q, want %q", path, got, wantVersion)
	}
}

func (h *versioningHarness) expectError(method, path string, status int, code string) *httptest.ResponseRecorder {
	h.t.Helper()
	response := h.do(method, path, "")
	if response.Code != status || (code != "" && !strings.Contains(response.Body.String(), "<Code>"+code+"</Code>")) {
		h.t.Fatalf("%s %s: status %d, body %s; want %d %s", method, path, response.Code, response.Body.String(), status, code)
	}
	return response
}

func (h *versioningHarness) listVersions(query string) listVersionsResult {
	h.t.Helper()
	response := h.do(http.MethodGet, "/test-bucket?versions"+query, "")
	if response.Code != http.StatusOK {
		h.t.Fatalf("list versions: status %d: %s", response.Code, response.Body.String())
	}
	var result listVersionsResult
	if err := xml.Unmarshal(response.Body.Bytes(), &result); err != nil {
		h.t.Fatal(err)
	}
	return result
}

func (h *versioningHarness) listCurrentKeys() []string {
	h.t.Helper()
	response := h.do(http.MethodGet, "/test-bucket?list-type=2", "")
	var result listBucketResult
	if err := xml.Unmarshal(response.Body.Bytes(), &result); err != nil {
		h.t.Fatal(err)
	}
	keys := make([]string, 0, len(result.Contents))
	for _, object := range result.Contents {
		keys = append(keys, object.Key)
	}
	return keys
}

func TestBucketVersioningConfiguration(t *testing.T) {
	h := newVersioningHarness(t)

	initial := h.do(http.MethodGet, "/test-bucket?versioning", "")
	if initial.Code != http.StatusOK || strings.Contains(initial.Body.String(), "<Status>") ||
		!strings.Contains(initial.Body.String(), `xmlns="http://s3.amazonaws.com/doc/2006-03-01/"`) {
		t.Fatalf("new bucket should report no status in the S3 namespace: %d %s", initial.Code, initial.Body.String())
	}
	for _, status := range []string{"Enabled", "Suspended"} {
		h.setVersioning(status)
		got := h.do(http.MethodGet, "/test-bucket?versioning", "")
		if !strings.Contains(got.Body.String(), "<Status>"+status+"</Status>") {
			t.Fatalf("expected %s, got %s", status, got.Body.String())
		}
	}

	bad := h.do(http.MethodPut, "/test-bucket?versioning", fmt.Sprintf(bucketVersioningBody, "Bogus"))
	if bad.Code != http.StatusBadRequest || !strings.Contains(bad.Body.String(), "MalformedXML") {
		t.Fatalf("invalid status: %d %s", bad.Code, bad.Body.String())
	}
	mfa := h.do(http.MethodPut, "/test-bucket?versioning",
		`<VersioningConfiguration><Status>Enabled</Status><MfaDelete>Enabled</MfaDelete></VersioningConfiguration>`)
	if mfa.Code != http.StatusNotImplemented {
		t.Fatalf("MFA delete should be unsupported, got %d", mfa.Code)
	}
	if got := h.do(http.MethodPut, "/test-bucket?versioning", "").Code; got != http.StatusBadRequest {
		t.Fatalf("empty body: status %d", got)
	}
	if got := h.do(http.MethodPut, "/missing-bucket?versioning", fmt.Sprintf(bucketVersioningBody, "Enabled")).Code; got != http.StatusNotFound {
		t.Fatalf("missing bucket: status %d", got)
	}
	h.expectError(http.MethodGet, "/test-bucket/key?versioning", http.StatusBadRequest, "InvalidArgument")
	h.expectError(http.MethodPost, "/test-bucket?versions", http.StatusMethodNotAllowed, "")
}

func TestUnversionedBucketBehaviorIsUnchanged(t *testing.T) {
	h := newVersioningHarness(t)
	if version := h.put("a.txt", "one"); version != "" {
		t.Fatalf("unversioned PUT should not report a version, got %q", version)
	}
	h.put("a.txt", "two")
	h.expectBody("/test-bucket/a.txt", "two", "")
	h.expectBody("/test-bucket/a.txt?versionId=null", "two", "")
	h.expectError(http.MethodGet, "/test-bucket/a.txt?versionId="+strings.Repeat("a", 32), http.StatusNotFound, "NoSuchVersion")

	deleted := h.do(http.MethodDelete, "/test-bucket/a.txt", "")
	if deleted.Code != http.StatusNoContent || deleted.Header().Get("x-amz-delete-marker") != "" {
		t.Fatalf("unversioned delete: %d %v", deleted.Code, deleted.Header())
	}
	h.expectError(http.MethodGet, "/test-bucket/a.txt", http.StatusNotFound, "NoSuchKey")
	if got := h.do(http.MethodDelete, "/test-bucket", "").Code; got != http.StatusNoContent {
		t.Fatalf("empty bucket delete: status %d", got)
	}
}

func TestVersionedOverwriteKeepsEveryVersion(t *testing.T) {
	h := newVersioningHarness(t)
	h.setVersioning("Enabled")
	first := h.put("doc.txt", "one")
	second := h.put("doc.txt", "second")
	if !validVersionID(first) || !validVersionID(second) || first == second || first == nullVersionID {
		t.Fatalf("unexpected version IDs %q and %q", first, second)
	}

	h.expectBody("/test-bucket/doc.txt", "second", second)
	h.expectBody("/test-bucket/doc.txt?versionId="+first, "one", first)
	h.expectBody("/test-bucket/doc.txt?versionId="+second, "second", second)
	head := h.do(http.MethodHead, "/test-bucket/doc.txt?versionId="+first, "")
	if head.Code != http.StatusOK || head.Header().Get("Content-Length") != "3" || head.Header().Get("x-amz-version-id") != first {
		t.Fatalf("HEAD old version: %d %v", head.Code, head.Header())
	}
	h.expectError(http.MethodGet, "/test-bucket/doc.txt?versionId="+strings.Repeat("0", 32), http.StatusNotFound, "NoSuchVersion")
	h.expectError(http.MethodGet, "/test-bucket/doc.txt?versionId=..%2Fescape", http.StatusBadRequest, "InvalidArgument")
	h.expectError(http.MethodGet, "/test-bucket/doc.txt?versionId=", http.StatusBadRequest, "InvalidArgument")
	h.expectError(http.MethodPut, "/test-bucket/doc.txt?versionId="+first, http.StatusBadRequest, "InvalidArgument")

	listing := h.listVersions("")
	if len(listing.Versions) != 2 || len(listing.DeleteMarkers) != 0 {
		t.Fatalf("unexpected versions: %+v", listing)
	}
	if listing.Versions[0].VersionID != second || !listing.Versions[0].IsLatest ||
		listing.Versions[1].VersionID != first || listing.Versions[1].IsLatest ||
		listing.Versions[0].Size != 6 || listing.Versions[1].Size != 3 {
		t.Fatalf("versions listed in the wrong order or with wrong attributes: %+v", listing.Versions)
	}
	if keys := h.listCurrentKeys(); len(keys) != 1 || keys[0] != "doc.txt" {
		t.Fatalf("ListObjectsV2 should show only the latest version: %v", keys)
	}
}

func TestDeleteMarkerHidesObjectAndCanBeRemoved(t *testing.T) {
	h := newVersioningHarness(t)
	h.setVersioning("Enabled")
	original := h.put("doc.txt", "one")

	deleted := h.do(http.MethodDelete, "/test-bucket/doc.txt", "")
	marker := deleted.Header().Get("x-amz-version-id")
	if deleted.Code != http.StatusNoContent || deleted.Header().Get("x-amz-delete-marker") != "true" || !validVersionID(marker) {
		t.Fatalf("delete should create a marker: %d %v", deleted.Code, deleted.Header())
	}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		response := h.expectError(method, "/test-bucket/doc.txt", http.StatusNotFound, "")
		if response.Header().Get("x-amz-delete-marker") != "true" || response.Header().Get("x-amz-version-id") != marker {
			t.Fatalf("%s latest marker headers: %v", method, response.Header())
		}
	}
	if keys := h.listCurrentKeys(); len(keys) != 0 {
		t.Fatalf("deleted key must not be listed: %v", keys)
	}
	listing := h.listVersions("")
	if len(listing.Versions) != 1 || listing.Versions[0].IsLatest || listing.Versions[0].VersionID != original ||
		len(listing.DeleteMarkers) != 1 || !listing.DeleteMarkers[0].IsLatest || listing.DeleteMarkers[0].VersionID != marker {
		t.Fatalf("unexpected listing with marker: %+v", listing)
	}

	response := h.expectError(http.MethodGet, "/test-bucket/doc.txt?versionId="+marker, http.StatusMethodNotAllowed, "MethodNotAllowed")
	if response.Header().Get("x-amz-delete-marker") != "true" {
		t.Fatalf("version-specific marker read should flag the marker: %v", response.Header())
	}
	h.expectBody("/test-bucket/doc.txt?versionId="+original, "one", original)

	// A second delete stacks another marker; removing both restores the object.
	again := h.do(http.MethodDelete, "/test-bucket/doc.txt", "").Header().Get("x-amz-version-id")
	if again == marker {
		t.Fatal("each delete must create a distinct marker")
	}
	for _, id := range []string{again, marker} {
		removed := h.do(http.MethodDelete, "/test-bucket/doc.txt?versionId="+id, "")
		if removed.Code != http.StatusNoContent || removed.Header().Get("x-amz-delete-marker") != "true" ||
			removed.Header().Get("x-amz-version-id") != id {
			t.Fatalf("remove marker %s: %d %v", id, removed.Code, removed.Header())
		}
	}
	h.expectBody("/test-bucket/doc.txt", "one", original)
	if keys := h.listCurrentKeys(); len(keys) != 1 {
		t.Fatalf("restored object should be listed: %v", keys)
	}
}

func TestDeletingCurrentVersionPromotesPreviousVersion(t *testing.T) {
	h := newVersioningHarness(t)
	h.setVersioning("Enabled")
	first := h.put("doc.txt", "one")
	second := h.put("doc.txt", "two")
	third := h.put("doc.txt", "three")

	removed := h.do(http.MethodDelete, "/test-bucket/doc.txt?versionId="+third, "")
	if removed.Code != http.StatusNoContent || removed.Header().Get("x-amz-delete-marker") != "" {
		t.Fatalf("permanent delete: %d %v", removed.Code, removed.Header())
	}
	h.expectBody("/test-bucket/doc.txt", "two", second)

	// Deleting a middle, archived version leaves the current version alone.
	h.do(http.MethodDelete, "/test-bucket/doc.txt?versionId="+first, "")
	h.expectBody("/test-bucket/doc.txt", "two", second)
	if listing := h.listVersions(""); len(listing.Versions) != 1 || listing.Versions[0].VersionID != second {
		t.Fatalf("unexpected versions after deletes: %+v", listing)
	}

	// Deleting a version that does not exist is idempotent.
	if got := h.do(http.MethodDelete, "/test-bucket/doc.txt?versionId="+first, "").Code; got != http.StatusNoContent {
		t.Fatalf("repeat delete: status %d", got)
	}

	// A bucket still holding any version or marker cannot be deleted.
	h.do(http.MethodDelete, "/test-bucket/doc.txt", "")
	h.expectError(http.MethodDelete, "/test-bucket", http.StatusConflict, "BucketNotEmpty")
	for _, entry := range h.listVersions("").DeleteMarkers {
		h.do(http.MethodDelete, "/test-bucket/doc.txt?versionId="+entry.VersionID, "")
	}
	h.do(http.MethodDelete, "/test-bucket/doc.txt?versionId="+second, "")
	if listing := h.listVersions(""); len(listing.Versions)+len(listing.DeleteMarkers) != 0 {
		t.Fatalf("expected no versions left: %+v", listing)
	}
	if got := h.do(http.MethodDelete, "/test-bucket", "").Code; got != http.StatusNoContent {
		t.Fatalf("bucket with no versions should be deletable, got %d", got)
	}
}

func TestEnablingVersioningPreservesExistingObjectAsNullVersion(t *testing.T) {
	h := newVersioningHarness(t)
	h.put("doc.txt", "legacy")
	h.setVersioning("Enabled")
	h.expectBody("/test-bucket/doc.txt", "legacy", "null")

	current := h.put("doc.txt", "versioned")
	h.expectBody("/test-bucket/doc.txt", "versioned", current)
	h.expectBody("/test-bucket/doc.txt?versionId=null", "legacy", "null")
	listing := h.listVersions("")
	if len(listing.Versions) != 2 || listing.Versions[0].VersionID != current || listing.Versions[1].VersionID != "null" {
		t.Fatalf("null version should follow the new version: %+v", listing.Versions)
	}

	h.setVersioning("Suspended")
	h.expectBody("/test-bucket/doc.txt", "versioned", current)
	if version := h.put("doc.txt", "suspended"); version != "null" {
		t.Fatalf("suspended PUT should create the null version, got %q", version)
	}
	// The new null version replaces the old one; the enabled-era version stays.
	h.expectBody("/test-bucket/doc.txt", "suspended", "null")
	h.expectBody("/test-bucket/doc.txt?versionId=null", "suspended", "null")
	h.expectBody("/test-bucket/doc.txt?versionId="+current, "versioned", current)
	if listing := h.listVersions(""); len(listing.Versions) != 2 || listing.Versions[0].VersionID != "null" || !listing.Versions[0].IsLatest {
		t.Fatalf("unexpected suspended listing: %+v", listing.Versions)
	}

	// Overwriting the null version again does not create another entry.
	h.put("doc.txt", "suspended-again")
	if listing := h.listVersions(""); len(listing.Versions) != 2 {
		t.Fatalf("null overwrite must not add versions: %+v", listing.Versions)
	}

	// A suspended delete writes a null delete marker in place of the null version.
	deleted := h.do(http.MethodDelete, "/test-bucket/doc.txt", "")
	if deleted.Header().Get("x-amz-version-id") != "null" || deleted.Header().Get("x-amz-delete-marker") != "true" {
		t.Fatalf("suspended delete headers: %v", deleted.Header())
	}
	h.expectError(http.MethodGet, "/test-bucket/doc.txt", http.StatusNotFound, "NoSuchKey")
	listing = h.listVersions("")
	if len(listing.DeleteMarkers) != 1 || listing.DeleteMarkers[0].VersionID != "null" || len(listing.Versions) != 1 {
		t.Fatalf("unexpected listing after suspended delete: %+v", listing)
	}
	h.do(http.MethodDelete, "/test-bucket/doc.txt?versionId=null", "")
	h.expectBody("/test-bucket/doc.txt", "versioned", current)
}

func TestListObjectVersionsPrefixDelimiterAndPagination(t *testing.T) {
	h := newVersioningHarness(t)
	h.setVersioning("Enabled")
	h.put("a.txt", "a1")
	h.put("a.txt", "a2")
	h.put("b.txt", "b1")
	h.put("dir/x.txt", "x1")
	h.put("dir/y.txt", "y1")
	h.do(http.MethodDelete, "/test-bucket/b.txt", "")

	root := h.listVersions("&delimiter=%2F")
	if len(root.CommonPrefixes) != 1 || root.CommonPrefixes[0].Prefix != "dir/" ||
		len(root.Versions) != 3 || len(root.DeleteMarkers) != 1 {
		t.Fatalf("unexpected delimited listing: %+v", root)
	}
	inside := h.listVersions("&prefix=dir%2F&delimiter=%2F")
	if len(inside.Versions) != 2 || len(inside.CommonPrefixes) != 0 {
		t.Fatalf("unexpected prefix listing: %+v", inside)
	}

	for _, maxKeys := range []int{1, 2, 3} {
		type entry struct{ kind, key, version string }
		var seen []entry
		query := fmt.Sprintf("&delimiter=%%2F&max-keys=%d", maxKeys)
		for page := 0; ; page++ {
			if page > 10 {
				t.Fatalf("max-keys=%d: pagination did not terminate", maxKeys)
			}
			result := h.listVersions(query)
			for _, version := range result.Versions {
				seen = append(seen, entry{"version", version.Key, version.VersionID})
			}
			for _, marker := range result.DeleteMarkers {
				seen = append(seen, entry{"marker", marker.Key, marker.VersionID})
			}
			for _, prefix := range result.CommonPrefixes {
				seen = append(seen, entry{"prefix", prefix.Prefix, ""})
			}
			if !result.IsTruncated {
				break
			}
			if result.NextKeyMarker == "" {
				t.Fatalf("max-keys=%d: truncated result without a marker: %+v", maxKeys, result)
			}
			query = fmt.Sprintf("&delimiter=%%2F&max-keys=%d&key-marker=%s", maxKeys, url.QueryEscape(result.NextKeyMarker))
			if result.NextVersionIdMarker != "" {
				query += "&version-id-marker=" + result.NextVersionIdMarker
			}
		}
		unique := make(map[entry]bool)
		for _, item := range seen {
			unique[item] = true
		}
		if len(seen) != 5 || len(unique) != 5 {
			t.Fatalf("max-keys=%d: paging returned %d entries (%d unique): %+v", maxKeys, len(seen), len(unique), seen)
		}
	}

	h.expectError(http.MethodGet, "/test-bucket?versions&version-id-marker="+strings.Repeat("a", 32), http.StatusBadRequest, "InvalidArgument")
	h.expectError(http.MethodGet, "/test-bucket?versions&max-keys=1001", http.StatusBadRequest, "InvalidArgument")
	if empty := h.listVersions("&max-keys=0"); empty.IsTruncated || len(empty.Versions) != 0 {
		t.Fatalf("max-keys=0 should list nothing: %+v", empty)
	}
}

func TestConcurrentVersionedWritesAreAllRetained(t *testing.T) {
	h := newVersioningHarness(t)
	h.setVersioning("Enabled")

	const writers = 24
	var wg sync.WaitGroup
	versions := make(chan string, writers)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			info, err := h.store.putObject("test-bucket", "shared.txt", "text/plain", strings.NewReader(fmt.Sprintf("body-%d", i)))
			if err != nil {
				t.Errorf("put %d: %v", i, err)
				return
			}
			versions <- info.VersionID
		}(i)
	}
	wg.Wait()
	close(versions)

	unique := make(map[string]bool)
	for id := range versions {
		unique[id] = true
	}
	if len(unique) != writers {
		t.Fatalf("expected %d distinct versions, got %d", writers, len(unique))
	}
	listing := h.listVersions("")
	latest := 0
	for _, version := range listing.Versions {
		if version.IsLatest {
			latest++
		}
		if !unique[version.VersionID] {
			t.Fatalf("listed unknown version %s", version.VersionID)
		}
	}
	if len(listing.Versions) != writers || latest != 1 {
		t.Fatalf("expected %d versions with one latest, got %d with %d latest", writers, len(listing.Versions), latest)
	}
}
