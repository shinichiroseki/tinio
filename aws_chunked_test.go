package main

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

func TestCRC64NVMECheckValue(t *testing.T) {
	if got, want := updateCRC64NVME(0, []byte("123456789")), uint64(0xae8b14860a799888); got != want {
		t.Fatalf("CRC64/NVME checksum = %016x, want %016x", got, want)
	}
}

func TestStreamingUnsignedPayloadTrailerUpload(t *testing.T) {
	st, cfg := newStreamingUploadTestStore(t)
	payload := []byte("streamed AWS CLI upload")
	request := newStreamingUploadRequest(t, cfg, encodeAWSChunked(payload, 7, crc64NVMETestChecksum(payload)), int64(len(payload)))

	recorder := httptest.NewRecorder()
	(&s3Handler{store: st, auth: cfg}).ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("streaming PUT: status %d, body %s", recorder.Code, recorder.Body.String())
	}

	_, body, err := st.getObject("test-bucket", "main.go")
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	got, err := io.ReadAll(body)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("stored object = %q, want %q", got, payload)
	}
}

func TestStreamingUnsignedPayloadTrailerRejectsBadChecksum(t *testing.T) {
	st, cfg := newStreamingUploadTestStore(t)
	payload := []byte("streamed AWS CLI upload")
	checksum := crc64NVMETestChecksum(payload)
	checksum[0] ^= 0xff
	request := newStreamingUploadRequest(t, cfg, encodeAWSChunked(payload, 7, checksum), int64(len(payload)))

	recorder := httptest.NewRecorder()
	(&s3Handler{store: st, auth: cfg}).ServeHTTP(recorder, request)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("bad checksum: status %d, body %s", recorder.Code, recorder.Body.String())
	}
	var response s3Error
	if err := xml.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Code != "BadDigest" {
		t.Fatalf("bad checksum error code = %q, want BadDigest", response.Code)
	}
	assertStreamingObjectNotCommitted(t, st)
}

func TestStreamingUnsignedPayloadTrailerRejectsMalformedChunk(t *testing.T) {
	st, cfg := newStreamingUploadTestStore(t)
	request := newStreamingUploadRequest(t, cfg, []byte("z\r\n"), 1)

	recorder := httptest.NewRecorder()
	(&s3Handler{store: st, auth: cfg}).ServeHTTP(recorder, request)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("malformed chunk: status %d, body %s", recorder.Code, recorder.Body.String())
	}
	assertStreamingObjectNotCommitted(t, st)
}

func newStreamingUploadTestStore(t *testing.T) (*store, config) {
	t.Helper()
	st, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.createBucket("test-bucket"); err != nil {
		t.Fatal(err)
	}
	return st, config{accessKey: "test-access", secretKey: "test-secret", region: "us-east-1"}
}

func newStreamingUploadRequest(t *testing.T, cfg config, encoded []byte, decodedLength int64) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodPut, "http://example.test/test-bucket/main.go", bytes.NewReader(encoded))
	req.Header.Set("Content-Encoding", "aws-chunked")
	req.Header.Set("X-Amz-Content-Sha256", streamingUnsignedPayloadTrailer)
	req.Header.Set("X-Amz-Decoded-Content-Length", fmt.Sprint(decodedLength))
	req.Header.Set("X-Amz-Trailer", crc64NVMETrailer)
	signTestRequestWithHeaders(req, cfg, streamingUnsignedPayloadTrailer, []string{
		"content-encoding",
		"content-length",
		"host",
		"x-amz-content-sha256",
		"x-amz-date",
		"x-amz-decoded-content-length",
		"x-amz-trailer",
	})
	return req
}

func encodeAWSChunked(payload []byte, chunkSize int, checksum []byte) []byte {
	var encoded bytes.Buffer
	for len(payload) > 0 {
		size := len(payload)
		if size > chunkSize {
			size = chunkSize
		}
		fmt.Fprintf(&encoded, "%x\r\n", size)
		encoded.Write(payload[:size])
		encoded.WriteString("\r\n")
		payload = payload[size:]
	}
	fmt.Fprintf(&encoded, "0\r\n%s:%s\r\n\r\n", crc64NVMETrailer, base64.StdEncoding.EncodeToString(checksum))
	return encoded.Bytes()
}

func crc64NVMETestChecksum(payload []byte) []byte {
	var checksum [8]byte
	binary.BigEndian.PutUint64(checksum[:], updateCRC64NVME(0, payload))
	return checksum[:]
}

func assertStreamingObjectNotCommitted(t *testing.T, st *store) {
	t.Helper()
	dataPath, metadataPath := st.objectPaths("test-bucket", "main.go")
	if _, err := os.Stat(dataPath); !os.IsNotExist(err) {
		t.Fatalf("object data should not be committed: %v", err)
	}
	if _, err := os.Stat(metadataPath); !os.IsNotExist(err) {
		t.Fatalf("object metadata should not be committed: %v", err)
	}
}
