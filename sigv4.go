package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

var (
	errAuth        = errors.New("request authentication failed")
	errInvalidAuth = errors.New("invalid authorization header or payload hash")
)

func verifyRequest(r *http.Request, cfg config) error {
	header := r.Header.Get("Authorization")
	if header == "" {
		return errInvalidAuth
	}
	algorithm, fields, ok := strings.Cut(header, " ")
	if !ok || algorithm != "AWS4-HMAC-SHA256" {
		return errInvalidAuth
	}
	params := make(map[string]string)
	for _, field := range strings.Split(fields, ",") {
		key, value, found := strings.Cut(strings.TrimSpace(field), "=")
		if !found || key == "" || value == "" {
			return errInvalidAuth
		}
		params[key] = value
	}
	credentialParts := strings.Split(params["Credential"], "/")
	if len(credentialParts) != 5 || credentialParts[0] != cfg.accessKey ||
		credentialParts[2] != cfg.region || credentialParts[3] != "s3" ||
		credentialParts[4] != "aws4_request" {
		return errAuth
	}
	amzDate := r.Header.Get("X-Amz-Date")
	requestTime, err := time.Parse("20060102T150405Z", amzDate)
	if err != nil || requestTime.UTC().Format("20060102") != credentialParts[1] ||
		time.Since(requestTime) > 15*time.Minute || time.Until(requestTime) > 15*time.Minute {
		return errAuth
	}
	signedHeaders := strings.Split(params["SignedHeaders"], ";")
	if len(signedHeaders) == 0 || !sort.StringsAreSorted(signedHeaders) {
		return errInvalidAuth
	}
	for i, name := range signedHeaders {
		if name == "" || (i > 0 && signedHeaders[i-1] == name) {
			return errInvalidAuth
		}
	}
	if !containsString(signedHeaders, "host") {
		return errInvalidAuth
	}
	payloadHash := r.Header.Get("X-Amz-Content-Sha256")
	if payloadHash == "" {
		if r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
			return errInvalidAuth
		}
		emptyHash := sha256.Sum256(nil)
		payloadHash = hex.EncodeToString(emptyHash[:])
	}
	streamingPayload := payloadHash == streamingUnsignedPayloadTrailer
	var decodedLength int64
	if streamingPayload {
		decodedLength, err = validateStreamingUnsignedRequest(r, signedHeaders)
		if err != nil {
			return err
		}
	} else if payloadHash != "UNSIGNED-PAYLOAD" {
		decoded, err := hex.DecodeString(payloadHash)
		if err != nil || len(decoded) != sha256.Size {
			return errInvalidAuth
		}
		r.Body = &hashCheckingBody{
			body: r.Body,
			hash: sha256.New(),
			want: strings.ToLower(payloadHash),
		}
	}

	canonicalQuery, err := canonicalQueryString(r.URL)
	if err != nil {
		return errInvalidAuth
	}
	scope := strings.Join(credentialParts[1:], "/")
	signingKey := deriveSigningKey(cfg.secretKey, credentialParts[1], cfg.region, "s3")
	provided, err := hex.DecodeString(params["Signature"])
	if err != nil {
		return errAuth
	}

	canonicalHosts := []string{r.Host}
	if hostname, _, err := net.SplitHostPort(r.Host); err == nil {
		canonicalHosts = append(canonicalHosts, hostname)
	}
	for _, host := range canonicalHosts {
		canonicalHeaders, err := canonicalHeadersWithHost(r, signedHeaders, host)
		if err != nil {
			return err
		}
		canonicalRequest := strings.Join([]string{
			r.Method,
			canonicalURI(r.URL),
			canonicalQuery,
			canonicalHeaders,
			strings.Join(signedHeaders, ";"),
			payloadHash,
		}, "\n")
		requestHash := sha256.Sum256([]byte(canonicalRequest))
		stringToSign := strings.Join([]string{
			"AWS4-HMAC-SHA256",
			amzDate,
			scope,
			hex.EncodeToString(requestHash[:]),
		}, "\n")
		expected := hmacSHA256(signingKey, []byte(stringToSign))
		if hmac.Equal(expected, provided) {
			if streamingPayload {
				r.Body = newAWSChunkedBody(r.Body, decodedLength)
				r.ContentLength = decodedLength
			}
			return nil
		}
	}
	return errAuth
}

func canonicalHeaders(r *http.Request, names []string) (string, error) {
	return canonicalHeadersWithHost(r, names, r.Host)
}

func canonicalHeadersWithHost(r *http.Request, names []string, host string) (string, error) {
	var out strings.Builder
	for _, name := range names {
		value := ""
		if name == "host" {
			value = host
		} else if name == "content-length" && r.ContentLength >= 0 {
			value = strconv.FormatInt(r.ContentLength, 10)
		} else {
			values := r.Header.Values(http.CanonicalHeaderKey(name))
			if len(values) == 0 {
				return "", errAuth
			}
			value = strings.Join(values, ",")
		}
		out.WriteString(name)
		out.WriteByte(':')
		out.WriteString(strings.Join(strings.Fields(value), " "))
		out.WriteByte('\n')
	}
	return out.String(), nil
}

func canonicalURI(u *url.URL) string {
	path := u.RawPath
	if path == "" {
		path = u.EscapedPath()
	}
	if path == "" {
		return "/"
	}
	var out strings.Builder
	for i := 0; i < len(path); i++ {
		if path[i] == '/' {
			out.WriteByte('/')
			continue
		}
		if path[i] == '%' && i+2 < len(path) {
			if decoded, err := strconv.ParseUint(path[i+1:i+3], 16, 8); err == nil {
				b := byte(decoded)
				if isUnreserved(b) {
					out.WriteByte(b)
				} else {
					fmt.Fprintf(&out, "%%%02X", b)
				}
				i += 2
				continue
			}
		}
		appendEncodedByte(&out, path[i])
	}
	return out.String()
}

func canonicalQueryString(u *url.URL) (string, error) {
	values, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return "", err
	}
	type pair struct{ key, value string }
	pairs := make([]pair, 0)
	for key, entries := range values {
		if len(entries) == 0 {
			entries = []string{""}
		}
		for _, value := range entries {
			pairs = append(pairs, pair{awsEncode(key), awsEncode(value)})
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].key == pairs[j].key {
			return pairs[i].value < pairs[j].value
		}
		return pairs[i].key < pairs[j].key
	})
	encoded := make([]string, len(pairs))
	for i, p := range pairs {
		encoded[i] = p.key + "=" + p.value
	}
	return strings.Join(encoded, "&"), nil
}

func awsEncode(value string) string {
	var out strings.Builder
	for i := 0; i < len(value); i++ {
		appendEncodedByte(&out, value[i])
	}
	return out.String()
}

func appendEncodedByte(out *strings.Builder, value byte) {
	if isUnreserved(value) {
		out.WriteByte(value)
	} else {
		fmt.Fprintf(out, "%%%02X", value)
	}
}

func isUnreserved(value byte) bool {
	return value >= 'a' && value <= 'z' || value >= 'A' && value <= 'Z' ||
		value >= '0' && value <= '9' || value == '-' || value == '_' ||
		value == '.' || value == '~'
}

func deriveSigningKey(secret, date, region, service string) []byte {
	dateKey := hmacSHA256([]byte("AWS4"+secret), []byte(date))
	regionKey := hmacSHA256(dateKey, []byte(region))
	serviceKey := hmacSHA256(regionKey, []byte(service))
	return hmacSHA256(serviceKey, []byte("aws4_request"))
}

func hmacSHA256(key, value []byte) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(value)
	return mac.Sum(nil)
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

type hashCheckingBody struct {
	body io.ReadCloser
	hash hash.Hash
	want string
	done bool
}

func (b *hashCheckingBody) Read(p []byte) (int, error) {
	n, err := b.body.Read(p)
	if n > 0 {
		_, _ = b.hash.Write(p[:n])
	}
	if err == io.EOF && !b.done {
		b.done = true
		actual := hex.EncodeToString(b.hash.Sum(nil))
		if actual != b.want {
			return n, errPayloadHash
		}
	}
	return n, err
}

func (b *hashCheckingBody) Close() error {
	return b.body.Close()
}
