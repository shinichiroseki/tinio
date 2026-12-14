package main

import (
	"embed"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

//go:embed web/*
var webAssets embed.FS

var webFileServer = http.FileServer(http.FS(webAssets))

type config struct {
	accessKey string
	secretKey string
	region    string
}

func main() {
	cfg := config{
		accessKey: os.Getenv("S3_ACCESS_KEY"),
		secretKey: os.Getenv("S3_SECRET_KEY"),
		region:    os.Getenv("S3_REGION"),
	}
	if cfg.accessKey == "" || cfg.secretKey == "" {
		log.Fatal("S3_ACCESS_KEY and S3_SECRET_KEY must both be set")
	}
	if cfg.region == "" {
		cfg.region = "us-east-1"
	}

	store, err := newStore(valueOr(os.Getenv("S3_DATA_DIR"), "/data"))
	if err != nil {
		log.Fatalf("initialize storage: %v", err)
	}

	handler := &s3Handler{store: store, auth: cfg}
	server := &http.Server{
		Addr:              valueOr(os.Getenv("S3_ADDR"), ":9000"),
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	log.Printf("S3-compatible server listening on %s", server.Addr)
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("serve: %v", err)
	}
}

func valueOr(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

type s3Handler struct {
	store *store
	auth  config
}

func (h *s3Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/ui" {
		http.Redirect(w, r, "/ui/", http.StatusPermanentRedirect)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/ui/") {
		h.serveWebUI(w, r)
		return
	}
	if h.handleCORSPreflight(w, r) {
		return
	}
	if err := verifyRequest(r, h.auth); err != nil {
		writeS3Error(w, err)
		return
	}

	if r.URL.Path == "/" {
		if r.Method != http.MethodGet {
			writeS3Error(w, errMethodNotAllowed)
			return
		}
		h.listBuckets(w)
		return
	}

	path := strings.TrimPrefix(r.URL.Path, "/")
	bucket, key, hasKey := strings.Cut(path, "/")
	if !validBucketName(bucket) {
		writeS3Error(w, errNoSuchBucket)
		return
	}
	if err := h.applyCORSHeaders(w, r, bucket); err != nil {
		log.Printf("read bucket CORS configuration: %v", err)
		writeS3Error(w, errInternal)
		return
	}
	if hasKey && (r.URL.Query().Has("cors") || r.URL.Query().Has("versioning") || r.URL.Query().Has("versions")) {
		writeS3Error(w, errInvalidArgument)
		return
	}
	if !hasKey || key == "" {
		h.handleBucket(w, r, bucket)
		return
	}
	if len(key) > 1024 || strings.ContainsRune(key, '\x00') {
		writeS3Error(w, errInvalidArgument)
		return
	}
	h.handleObject(w, r, bucket, key)
}

func (h *s3Handler) serveWebUI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Security-Policy", "default-src 'self'; connect-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	uiPath := strings.TrimPrefix(r.URL.Path, "/ui")
	if uiPath == "/" {
		uiPath = "/web/"
	} else {
		uiPath = "/web" + uiPath
	}
	request := r.Clone(r.Context())
	request.URL.Path = uiPath
	request.URL.RawPath = ""
	webFileServer.ServeHTTP(w, request)
}

func (h *s3Handler) listBuckets(w http.ResponseWriter) {
	buckets, err := h.store.listBuckets()
	if err != nil {
		writeS3Error(w, errInternal)
		return
	}
	writeXML(w, http.StatusOK, listAllMyBucketsResult{Buckets: buckets})
}

func (h *s3Handler) handleBucket(w http.ResponseWriter, r *http.Request, bucket string) {
	if r.URL.Query().Has("cors") {
		if r.URL.Query().Get("cors") != "" {
			writeS3Error(w, errInvalidArgument)
			return
		}
		h.handleBucketCORS(w, r, bucket)
		return
	}
	if r.URL.Query().Has("versioning") {
		if r.URL.Query().Get("versioning") != "" {
			writeS3Error(w, errInvalidArgument)
			return
		}
		h.handleBucketVersioning(w, r, bucket)
		return
	}
	if r.URL.Query().Has("versions") {
		if r.URL.Query().Get("versions") != "" {
			writeS3Error(w, errInvalidArgument)
			return
		}
		h.listObjectVersions(w, r, bucket)
		return
	}
	switch r.Method {
	case http.MethodPut:
		if r.ContentLength != 0 {
			writeS3Error(w, errNotImplemented)
			return
		}
		if err := h.store.createBucket(bucket); err != nil {
			if errors.Is(err, errBucketExists) {
				writeS3Error(w, errBucketAlreadyOwned)
			} else {
				writeS3Error(w, errInternal)
			}
			return
		}
		w.Header().Set("Location", "/"+bucket)
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		if r.URL.Query().Get("list-type") != "" && r.URL.Query().Get("list-type") != "2" {
			writeS3Error(w, errNotImplemented)
			return
		}
		h.listObjects(w, r, bucket)
	case http.MethodHead:
		if h.store.bucketExists(bucket) {
			w.WriteHeader(http.StatusOK)
		} else {
			writeS3Error(w, errNoSuchBucket)
		}
	case http.MethodDelete:
		if err := h.store.deleteBucket(bucket); err != nil {
			if errors.Is(err, errNoSuchBucket) {
				writeS3Error(w, errNoSuchBucket)
			} else if errors.Is(err, errBucketNotEmpty) {
				writeS3Error(w, errBucketNotEmpty)
			} else {
				writeS3Error(w, errInternal)
			}
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		writeS3Error(w, errMethodNotAllowed)
	}
}

func (h *s3Handler) handleBucketCORS(w http.ResponseWriter, r *http.Request, bucket string) {
	switch r.Method {
	case http.MethodPut:
		if !h.store.bucketExists(bucket) {
			writeS3Error(w, errNoSuchBucket)
			return
		}
		config, err := readCORSConfiguration(r.Body)
		if err != nil {
			if errors.Is(err, errPayloadHash) {
				writeS3Error(w, errBadDigest)
			} else if errors.Is(err, errInvalidCORSConfiguration) {
				writeS3Error(w, errInvalidCORSConfiguration)
			} else {
				log.Printf("read CORS configuration: %v", err)
				writeS3Error(w, errInternal)
			}
			return
		}
		if err := h.store.putBucketCORS(bucket, config); err != nil {
			if errors.Is(err, errNoSuchBucket) {
				writeS3Error(w, errNoSuchBucket)
			} else {
				log.Printf("save CORS configuration: %v", err)
				writeS3Error(w, errInternal)
			}
			return
		}
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		config, err := h.store.getBucketCORS(bucket)
		if err != nil {
			if errors.Is(err, errNoSuchBucket) || errors.Is(err, errNoSuchCORSConfiguration) {
				writeS3Error(w, err)
			} else {
				log.Printf("read CORS configuration: %v", err)
				writeS3Error(w, errInternal)
			}
			return
		}
		writeXML(w, http.StatusOK, config)
	case http.MethodDelete:
		if err := h.store.deleteBucketCORS(bucket); err != nil {
			if errors.Is(err, errNoSuchBucket) {
				writeS3Error(w, errNoSuchBucket)
			} else {
				log.Printf("delete CORS configuration: %v", err)
				writeS3Error(w, errInternal)
			}
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		writeS3Error(w, errMethodNotAllowed)
	}
}

func (h *s3Handler) listObjects(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.bucketExists(bucket) {
		writeS3Error(w, errNoSuchBucket)
		return
	}
	query := r.URL.Query()
	maxKeys := 1000
	if raw := query.Get("max-keys"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 || parsed > 1000 {
			writeS3Error(w, errInvalidArgument)
			return
		}
		maxKeys = parsed
	}
	startAfter := query.Get("start-after")
	if startAfter == "" {
		startAfter = query.Get("marker")
	}
	continuationToken := query.Get("continuation-token")
	if continuationToken != "" {
		decoded, err := decodeContinuationToken(continuationToken)
		if err != nil {
			writeS3Error(w, errInvalidArgument)
			return
		}
		startAfter = decoded
	}
	result, err := h.store.listObjects(bucket, objectListOptions{
		prefix:            query.Get("prefix"),
		delimiter:         query.Get("delimiter"),
		startAfter:        startAfter,
		maxKeys:           maxKeys,
		continuationToken: continuationToken,
	})
	if err != nil {
		writeS3Error(w, errInternal)
		return
	}
	result.Name = bucket
	result.Prefix = query.Get("prefix")
	result.Delimiter = query.Get("delimiter")
	result.MaxKeys = maxKeys
	result.StartAfter = query.Get("start-after")
	writeXML(w, http.StatusOK, result)
}

func (h *s3Handler) handleObject(w http.ResponseWriter, r *http.Request, bucket, key string) {
	if !h.store.bucketExists(bucket) {
		writeS3Error(w, errNoSuchBucket)
		return
	}
	switch r.Method {
	case http.MethodPut:
		if r.URL.Query().Has("versionId") {
			writeS3Error(w, errInvalidArgument)
			return
		}
		contentType := r.Header.Get("Content-Type")
		if contentType == "" {
			contentType = "application/octet-stream"
		}
		info, err := h.store.putObject(bucket, key, contentType, r.Body)
		if err != nil {
			if errors.Is(err, errPayloadHash) || errors.Is(err, errBadDigest) {
				writeS3Error(w, errBadDigest)
			} else if errors.Is(err, errInvalidAuth) {
				writeS3Error(w, errInvalidAuth)
			} else {
				log.Printf("put object: %v", err)
				writeS3Error(w, errInternal)
			}
			return
		}
		w.Header().Set("ETag", `"`+info.ETag+`"`)
		setVersionHeaders(w, info)
		w.WriteHeader(http.StatusOK)
	case http.MethodGet, http.MethodHead:
		versionID, err := requestedVersionID(r)
		if err != nil {
			writeS3Error(w, err)
			return
		}
		info, body, err := h.store.getObjectVersion(bucket, key, versionID)
		if err != nil {
			setVersionHeaders(w, info)
			if errors.Is(err, errDeleteMarkerVersion) {
				w.Header().Set("Allow", "DELETE")
			}
			if errors.Is(err, errNoSuchKey) || errors.Is(err, errNoSuchVersion) ||
				errors.Is(err, errDeleteMarkerVersion) || errors.Is(err, errInvalidArgument) {
				writeS3Error(w, err)
			} else {
				log.Printf("read object: %v", err)
				writeS3Error(w, errInternal)
			}
			return
		}
		defer body.Close()
		w.Header().Set("ETag", `"`+info.ETag+`"`)
		w.Header().Set("Last-Modified", info.Modified.UTC().Format(http.TimeFormat))
		w.Header().Set("Content-Length", fmt.Sprint(info.Size))
		if info.ContentType != "" {
			w.Header().Set("Content-Type", info.ContentType)
		}
		setVersionHeaders(w, info)
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusOK)
		if _, err := copyResponse(w, body); err != nil {
			log.Printf("write object response: %v", err)
		}
	case http.MethodDelete:
		versionID, err := requestedVersionID(r)
		if err != nil {
			writeS3Error(w, err)
			return
		}
		result, err := h.store.deleteObject(bucket, key, versionID)
		if err != nil {
			log.Printf("delete object: %v", err)
			writeS3Error(w, errInternal)
			return
		}
		if result.VersionID != "" {
			w.Header().Set("x-amz-version-id", result.VersionID)
		}
		if result.DeleteMarker {
			w.Header().Set("x-amz-delete-marker", "true")
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		writeS3Error(w, errMethodNotAllowed)
	}
}

func copyResponse(w http.ResponseWriter, body io.Reader) (int64, error) {
	return io.Copy(w, body)
}
