package main

import (
	"encoding/xml"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var bucketNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

func validBucketName(name string) bool {
	if !bucketNamePattern.MatchString(name) || name == "" {
		return false
	}
	if name[0] == '.' || name[len(name)-1] == '.' ||
		containsIPLikeName(name) {
		return false
	}
	for i := 1; i < len(name); i++ {
		if (name[i] == '.' && name[i-1] == '.') ||
			(name[i] == '.' && name[i-1] == '-') ||
			(name[i] == '-' && name[i-1] == '.') {
			return false
		}
	}
	return true
}

func containsIPLikeName(name string) bool {
	parts := strings.Split(name, ".")
	if len(parts) != 4 {
		return false
	}
	for _, part := range parts {
		if part == "" {
			return false
		}
		for _, c := range part {
			if c < '0' || c > '9' {
				return false
			}
		}
		value, err := strconv.Atoi(part)
		if err != nil || value > 255 {
			return false
		}
	}
	return true
}

type s3Error struct {
	Code    string `xml:"Code"`
	Message string `xml:"Message"`
}

var (
	errMethodNotAllowed        = errors.New("method not allowed")
	errNotImplemented          = errors.New("operation not implemented")
	errInvalidArgument         = errors.New("invalid argument")
	errBadDigest               = errors.New("payload digest mismatch")
	errInternal                = errors.New("internal server error")
	errBucketAlreadyOwned      = errors.New("bucket already exists")
	errNoSuchCORSConfiguration = errors.New("bucket has no CORS configuration")
	errCORSForbidden           = errors.New("CORS request is not allowed")
)

func writeS3Error(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	code, message := "InternalError", "We encountered an internal error. Please try again."
	switch {
	case errors.Is(err, errAuth):
		status, code, message = http.StatusForbidden, "SignatureDoesNotMatch", "The request signature we calculated does not match the signature you provided."
	case errors.Is(err, errInvalidAuth):
		status, code, message = http.StatusBadRequest, "InvalidRequest", err.Error()
	case errors.Is(err, errNoSuchBucket):
		status, code, message = http.StatusNotFound, "NoSuchBucket", "The specified bucket does not exist."
	case errors.Is(err, errNoSuchKey):
		status, code, message = http.StatusNotFound, "NoSuchKey", "The specified key does not exist."
	case errors.Is(err, errNoSuchVersion):
		status, code, message = http.StatusNotFound, "NoSuchVersion", "The specified version does not exist."
	case errors.Is(err, errDeleteMarkerVersion):
		status, code, message = http.StatusMethodNotAllowed, "MethodNotAllowed", "The specified method is not allowed against this resource."
	case errors.Is(err, errMalformedXML):
		status, code, message = http.StatusBadRequest, "MalformedXML", "The XML you provided was not well-formed or did not validate against our published schema."
	case errors.Is(err, errNoSuchCORSConfiguration):
		status, code, message = http.StatusNotFound, "NoSuchCORSConfiguration", "The CORS configuration does not exist."
	case errors.Is(err, errCORSForbidden):
		status, code, message = http.StatusForbidden, "CORSForbidden", "This CORS request is not allowed."
	case errors.Is(err, errInvalidCORSConfiguration):
		status, code, message = http.StatusBadRequest, "InvalidRequest", "The CORS configuration is invalid."
	case errors.Is(err, errBucketNotEmpty):
		status, code, message = http.StatusConflict, "BucketNotEmpty", "The bucket you tried to delete is not empty."
	case errors.Is(err, errBucketAlreadyOwned):
		status, code, message = http.StatusConflict, "BucketAlreadyOwnedByYou", "Your previous request to create the named bucket succeeded and you already own it."
	case errors.Is(err, errInvalidArgument):
		status, code, message = http.StatusBadRequest, "InvalidArgument", "Invalid argument."
	case errors.Is(err, errBadDigest):
		status, code, message = http.StatusBadRequest, "BadDigest", "The request payload does not match the provided content hash."
	case errors.Is(err, errNotImplemented):
		status, code, message = http.StatusNotImplemented, "NotImplemented", "This operation is not implemented."
	case errors.Is(err, errMethodNotAllowed):
		status, code, message = http.StatusMethodNotAllowed, "MethodNotAllowed", "The specified method is not allowed."
	}
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_ = xml.NewEncoder(w).Encode(s3Error{Code: code, Message: message})
}

func writeXML(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_ = xml.NewEncoder(w).Encode(value)
}

type bucketEntry struct {
	Name         string    `xml:"Name"`
	CreationDate time.Time `xml:"CreationDate"`
}

type listAllMyBucketsResult struct {
	XMLName xml.Name      `xml:"ListAllMyBucketsResult"`
	Buckets []bucketEntry `xml:"Buckets>Bucket"`
}

type listBucketResult struct {
	XMLName               xml.Name       `xml:"ListBucketResult"`
	Name                  string         `xml:"Name"`
	Prefix                string         `xml:"Prefix"`
	Delimiter             string         `xml:"Delimiter,omitempty"`
	MaxKeys               int            `xml:"MaxKeys"`
	KeyCount              int            `xml:"KeyCount"`
	IsTruncated           bool           `xml:"IsTruncated"`
	StartAfter            string         `xml:"StartAfter,omitempty"`
	ContinuationToken     string         `xml:"ContinuationToken,omitempty"`
	NextContinuationToken string         `xml:"NextContinuationToken,omitempty"`
	NextMarker            string         `xml:"NextMarker,omitempty"`
	Contents              []objectEntry  `xml:"Contents"`
	CommonPrefixes        []commonPrefix `xml:"CommonPrefixes,omitempty"`
}

type objectEntry struct {
	Key          string    `xml:"Key"`
	LastModified time.Time `xml:"LastModified"`
	ETag         string    `xml:"ETag"`
	Size         int64     `xml:"Size"`
	StorageClass string    `xml:"StorageClass"`
}

type commonPrefix struct {
	Prefix string `xml:"Prefix"`
}
