package main

import (
	"encoding/xml"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

const (
	s3XMLNamespace   = "http://s3.amazonaws.com/doc/2006-03-01/"
	maxCORSConfigLen = 64 << 10
	maxCORSRules     = 100
)

var errInvalidCORSConfiguration = errors.New("invalid CORS configuration")

type corsConfiguration struct {
	XMLName xml.Name   `xml:"CORSConfiguration"`
	Rules   []corsRule `xml:"CORSRule"`
}

type corsRule struct {
	ID             string   `xml:"ID,omitempty"`
	AllowedOrigins []string `xml:"AllowedOrigin"`
	AllowedMethods []string `xml:"AllowedMethod"`
	AllowedHeaders []string `xml:"AllowedHeader,omitempty"`
	ExposeHeaders  []string `xml:"ExposeHeader,omitempty"`
	MaxAgeSeconds  int      `xml:"MaxAgeSeconds,omitempty"`
}

func readCORSConfiguration(body io.Reader) (corsConfiguration, error) {
	raw, err := io.ReadAll(io.LimitReader(body, maxCORSConfigLen+1))
	if err != nil {
		return corsConfiguration{}, err
	}
	if len(raw) > maxCORSConfigLen {
		return corsConfiguration{}, errInvalidCORSConfiguration
	}
	var config corsConfiguration
	if err := xml.Unmarshal(raw, &config); err != nil {
		return corsConfiguration{}, errInvalidCORSConfiguration
	}
	if config.XMLName.Local != "CORSConfiguration" ||
		(config.XMLName.Space != "" && config.XMLName.Space != s3XMLNamespace) ||
		validateCORSConfiguration(config) != nil {
		return corsConfiguration{}, errInvalidCORSConfiguration
	}
	return config, nil
}

func validateCORSConfiguration(config corsConfiguration) error {
	if len(config.Rules) == 0 || len(config.Rules) > maxCORSRules {
		return errInvalidCORSConfiguration
	}
	for _, rule := range config.Rules {
		if len(rule.ID) > 255 || hasControlCharacter(rule.ID) || len(rule.AllowedOrigins) == 0 ||
			len(rule.AllowedMethods) == 0 || rule.MaxAgeSeconds < 0 {
			return errInvalidCORSConfiguration
		}
		for _, origin := range rule.AllowedOrigins {
			if !validAllowedOrigin(origin) {
				return errInvalidCORSConfiguration
			}
		}
		for _, method := range rule.AllowedMethods {
			switch method {
			case http.MethodGet, http.MethodPut, http.MethodPost, http.MethodDelete, http.MethodHead:
			default:
				return errInvalidCORSConfiguration
			}
		}
		for _, header := range rule.AllowedHeaders {
			if header == "" || len(header) > 255 || hasControlCharacter(header) {
				return errInvalidCORSConfiguration
			}
			if header != "*" && !validHeaderName(header) {
				parts := strings.Split(header, "*")
				for _, part := range parts {
					if part != "" && !validHeaderName(part) {
						return errInvalidCORSConfiguration
					}
				}
			}
		}
		for _, header := range rule.ExposeHeaders {
			if len(header) > 255 || hasControlCharacter(header) || !validHeaderName(header) {
				return errInvalidCORSConfiguration
			}
		}
	}
	return nil
}

func validAllowedOrigin(origin string) bool {
	if origin == "" || len(origin) > 255 || strings.TrimSpace(origin) != origin || hasControlCharacter(origin) {
		return false
	}
	if origin == "*" || origin == "null" {
		return true
	}
	candidate := strings.ReplaceAll(origin, "*", "wildcard")
	parsed, err := url.Parse(candidate)
	if err != nil || parsed.Scheme == "" || parsed.Hostname() == "" || parsed.User != nil ||
		parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return false
	}
	if strings.Contains(origin, "*") {
		schemeEnd := strings.Index(origin, "://")
		if schemeEnd < 0 {
			return false
		}
		authorityStart := schemeEnd + len("://")
		authorityEnd := strings.IndexAny(origin[authorityStart:], "/?#")
		if authorityEnd < 0 {
			authorityEnd = len(origin)
		} else {
			authorityEnd += authorityStart
		}
		for i, char := range origin {
			if char == '*' && (i < authorityStart || i >= authorityEnd) {
				return false
			}
		}
	}
	return true
}

func hasControlCharacter(value string) bool {
	for _, char := range value {
		if char < 0x20 || char == 0x7f {
			return true
		}
	}
	return false
}

func validHeaderName(value string) bool {
	if value == "" {
		return false
	}
	for _, char := range value {
		if (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') ||
			(char >= '0' && char <= '9') || strings.ContainsRune("!#$%&'+-.^_`|~", char) {
			continue
		}
		return false
	}
	return true
}

func corsRuleMatches(rule corsRule, origin, method string) bool {
	originMatches := false
	for _, allowed := range rule.AllowedOrigins {
		if wildcardMatch(allowed, origin) {
			originMatches = true
			break
		}
	}
	if !originMatches {
		return false
	}
	for _, allowed := range rule.AllowedMethods {
		if allowed == method {
			return true
		}
	}
	return false
}

func wildcardMatch(pattern, value string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == value
	}
	if !strings.HasPrefix(value, parts[0]) {
		return false
	}
	value = strings.TrimPrefix(value, parts[0])
	for i, part := range parts[1:] {
		if part == "" {
			continue
		}
		if i == len(parts)-2 {
			return strings.HasSuffix(value, part)
		}
		index := strings.Index(value, part)
		if index < 0 {
			return false
		}
		value = value[index+len(part):]
	}
	return parts[len(parts)-1] == "" || strings.HasSuffix(value, parts[len(parts)-1])
}

func corsOrigin(rule corsRule, origin string) string {
	for _, allowed := range rule.AllowedOrigins {
		if wildcardMatch(allowed, origin) {
			if allowed == "*" {
				return "*"
			}
			return origin
		}
	}
	return ""
}

func corsHeadersMatch(rule corsRule, requested []string) bool {
	for _, header := range requested {
		matched := false
		for _, allowed := range rule.AllowedHeaders {
			if wildcardMatch(strings.ToLower(allowed), strings.ToLower(header)) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func parseRequestedHeaders(value string) ([]string, bool) {
	if strings.TrimSpace(value) == "" {
		return nil, true
	}
	headers := strings.Split(value, ",")
	for i, header := range headers {
		headers[i] = strings.TrimSpace(header)
		if !validHeaderName(headers[i]) {
			return nil, false
		}
	}
	return headers, true
}

func setCORSResponseHeaders(header http.Header, rule corsRule, origin string) {
	addVary(header, "Origin")
	if allowedOrigin := corsOrigin(rule, origin); allowedOrigin != "" {
		header.Set("Access-Control-Allow-Origin", allowedOrigin)
	}
	if len(rule.ExposeHeaders) > 0 {
		header.Set("Access-Control-Expose-Headers", strings.Join(rule.ExposeHeaders, ", "))
	}
}

func addVary(header http.Header, value string) {
	for _, existing := range header.Values("Vary") {
		for _, token := range strings.Split(existing, ",") {
			if strings.EqualFold(strings.TrimSpace(token), value) {
				return
			}
		}
	}
	header.Add("Vary", value)
}

func (h *s3Handler) applyCORSHeaders(w http.ResponseWriter, r *http.Request, bucket string) error {
	origin := r.Header.Get("Origin")
	if origin == "" || r.Method == http.MethodOptions {
		return nil
	}
	config, err := h.store.getBucketCORS(bucket)
	if errors.Is(err, errNoSuchCORSConfiguration) || errors.Is(err, errNoSuchBucket) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, rule := range config.Rules {
		if corsRuleMatches(rule, origin, r.Method) {
			setCORSResponseHeaders(w.Header(), rule, origin)
			return nil
		}
	}
	return nil
}

func (h *s3Handler) handleCORSPreflight(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodOptions || r.Header.Get("Origin") == "" ||
		r.Header.Get("Access-Control-Request-Method") == "" {
		return false
	}
	addVary(w.Header(), "Origin")
	addVary(w.Header(), "Access-Control-Request-Method")
	addVary(w.Header(), "Access-Control-Request-Headers")

	path := strings.TrimPrefix(r.URL.Path, "/")
	bucket, _, _ := strings.Cut(path, "/")
	if !validBucketName(bucket) {
		writeS3Error(w, errCORSForbidden)
		return true
	}
	config, err := h.store.getBucketCORS(bucket)
	if errors.Is(err, errNoSuchBucket) {
		writeS3Error(w, errNoSuchBucket)
		return true
	}
	if err != nil {
		if !errors.Is(err, errNoSuchCORSConfiguration) {
			log.Printf("read bucket CORS configuration for preflight: %v", err)
			writeS3Error(w, errInternal)
			return true
		}
		writeS3Error(w, errCORSForbidden)
		return true
	}

	origin := r.Header.Get("Origin")
	method := r.Header.Get("Access-Control-Request-Method")
	requestedHeaders, valid := parseRequestedHeaders(r.Header.Get("Access-Control-Request-Headers"))
	if !valid {
		writeS3Error(w, errCORSForbidden)
		return true
	}
	for _, rule := range config.Rules {
		if !corsRuleMatches(rule, origin, method) || !corsHeadersMatch(rule, requestedHeaders) {
			continue
		}
		setCORSResponseHeaders(w.Header(), rule, origin)
		w.Header().Set("Access-Control-Allow-Methods", strings.Join(rule.AllowedMethods, ", "))
		if len(requestedHeaders) > 0 {
			w.Header().Set("Access-Control-Allow-Headers", strings.Join(requestedHeaders, ", "))
		}
		if rule.MaxAgeSeconds > 0 {
			w.Header().Set("Access-Control-Max-Age", strconv.Itoa(rule.MaxAgeSeconds))
		}
		w.WriteHeader(http.StatusOK)
		return true
	}
	writeS3Error(w, errCORSForbidden)
	return true
}
