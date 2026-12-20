package vhss3

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const unsignedPayload = "UNSIGNED-PAYLOAD"

type sigV4Auth struct {
	accessKey string
	secretKey string
	tempDir   string
	now       func() time.Time
}

type signedRequest struct {
	accessKey   string
	scopeDate   string
	region      string
	service     string
	signedHeads []string
	signature   string
}

type authCleanupKey struct{}

func (a sigV4Auth) authenticate(w http.ResponseWriter, r *http.Request) (func(), bool) {
	parsed, err := parseAuthorization(r.Header.Get("Authorization"))
	if err != nil {
		writeS3Error(w, r, http.StatusForbidden, "AccessDenied", "request must use AWS Signature Version 4")
		return nil, false
	}
	if parsed.accessKey != a.accessKey || parsed.service != "s3" {
		writeS3Error(w, r, http.StatusForbidden, "AccessDenied", "invalid S3 credentials")
		return nil, false
	}
	if r.ContentLength > maxSinglePutSize {
		writeS3Error(w, r, http.StatusBadRequest, "EntityTooLarge", "single PUT objects are limited to 5 GB")
		return nil, false
	}

	dateValue := r.Header.Get("X-Amz-Date")
	requestTime, err := time.Parse("20060102T150405Z", dateValue)
	if err != nil || requestTime.Format("20060102") != parsed.scopeDate {
		writeS3Error(w, r, http.StatusForbidden, "RequestTimeTooSkewed", "invalid request date")
		return nil, false
	}
	now := time.Now
	if a.now != nil {
		now = a.now
	}
	if delta := now().Sub(requestTime); delta > 15*time.Minute || delta < -15*time.Minute {
		writeS3Error(w, r, http.StatusForbidden, "RequestTimeTooSkewed", "request date is outside the allowed clock skew")
		return nil, false
	}

	payloadHash := r.Header.Get("X-Amz-Content-Sha256")
	if payloadHash == "" {
		writeS3Error(w, r, http.StatusForbidden, "AccessDenied", "x-amz-content-sha256 is required")
		return nil, false
	}
	var cleanup func()
	if payloadHash != unsignedPayload {
		if strings.HasPrefix(payloadHash, "STREAMING-") {
			writeS3Error(w, r, http.StatusNotImplemented, "NotImplemented", "streaming AWS chunked payloads are not supported")
			return nil, false
		}
		actualHash, closeBody, spoolErr := spoolAndHash(r, a.tempDir)
		if spoolErr != nil {
			writeS3Error(w, r, http.StatusBadRequest, "InvalidRequest", "unable to read request body")
			return nil, false
		}
		cleanup = closeBody
		if !hmac.Equal([]byte(strings.ToLower(payloadHash)), []byte(actualHash)) {
			cleanup()
			writeS3Error(w, r, http.StatusForbidden, "SignatureDoesNotMatch", "request payload hash does not match")
			return nil, false
		}
	}

	canonical, err := canonicalRequest(r, parsed.signedHeads, payloadHash)
	if err != nil {
		if cleanup != nil {
			cleanup()
		}
		writeS3Error(w, r, http.StatusForbidden, "AccessDenied", "invalid signed headers")
		return nil, false
	}
	stringToSign := "AWS4-HMAC-SHA256\n" +
		dateValue + "\n" +
		parsed.scopeDate + "/" + parsed.region + "/" + parsed.service + "/aws4_request\n" +
		hashHex([]byte(canonical))
	signingKey := deriveSigningKey(a.secretKey, parsed.scopeDate, parsed.region, parsed.service)
	expected := hex.EncodeToString(hmacSHA256(signingKey, []byte(stringToSign)))
	if subtle.ConstantTimeCompare([]byte(strings.ToLower(parsed.signature)), []byte(expected)) != 1 {
		if cleanup != nil {
			cleanup()
		}
		writeS3Error(w, r, http.StatusForbidden, "SignatureDoesNotMatch", "request signature does not match")
		return nil, false
	}
	return cleanup, true
}

func parseAuthorization(value string) (signedRequest, error) {
	const prefix = "AWS4-HMAC-SHA256 "
	if !strings.HasPrefix(value, prefix) {
		return signedRequest{}, errors.New("unsupported authorization scheme")
	}
	fields := make(map[string]string)
	for _, field := range strings.Split(strings.TrimPrefix(value, prefix), ",") {
		key, value, ok := strings.Cut(strings.TrimSpace(field), "=")
		if !ok {
			return signedRequest{}, errors.New("malformed authorization field")
		}
		fields[key] = value
	}
	credentialParts := strings.Split(fields["Credential"], "/")
	if len(credentialParts) != 5 || credentialParts[4] != "aws4_request" || fields["Signature"] == "" {
		return signedRequest{}, errors.New("malformed credential scope")
	}
	if _, err := time.Parse("20060102", credentialParts[1]); err != nil {
		return signedRequest{}, errors.New("invalid credential date")
	}
	if credentialParts[3] != "s3" {
		return signedRequest{}, errors.New("credential is not scoped to S3")
	}
	headers := strings.Split(fields["SignedHeaders"], ";")
	if len(headers) == 0 || headers[0] == "" || !sort.StringsAreSorted(headers) {
		return signedRequest{}, errors.New("invalid signed headers")
	}
	for _, required := range []string{"host", "x-amz-content-sha256", "x-amz-date"} {
		index := sort.SearchStrings(headers, required)
		if index == len(headers) || headers[index] != required {
			return signedRequest{}, fmt.Errorf("required header %q is not signed", required)
		}
	}
	if credentialParts[0] == "" || credentialParts[2] == "" {
		return signedRequest{}, errors.New("credential scope is incomplete")
	}
	return signedRequest{
		accessKey:   credentialParts[0],
		scopeDate:   credentialParts[1],
		region:      credentialParts[2],
		service:     credentialParts[3],
		signedHeads: headers,
		signature:   fields["Signature"],
	}, nil
}

func canonicalRequest(r *http.Request, signedHeaders []string, payloadHash string) (string, error) {
	headers := make([]string, 0, len(signedHeaders))
	for _, name := range signedHeaders {
		value := ""
		if name == "host" {
			value = r.Host
			if value == "" {
				value = r.URL.Host
			}
		} else if name == "content-length" {
			if r.ContentLength < 0 {
				return "", fmt.Errorf("cannot canonicalize unknown content length")
			}
			value = strconv.FormatInt(r.ContentLength, 10)
		} else {
			values := r.Header.Values(http.CanonicalHeaderKey(name))
			if len(values) == 0 {
				return "", fmt.Errorf("missing signed header %q", name)
			}
			value = strings.Join(values, ",")
		}
		headers = append(headers, name+":"+strings.Join(strings.Fields(value), " "))
	}
	canonicalURI := r.URL.EscapedPath()
	if canonicalURI == "" {
		canonicalURI = "/"
	}
	return strings.Join([]string{
		r.Method,
		canonicalURI,
		canonicalQuery(r.URL),
		strings.Join(headers, "\n") + "\n",
		strings.Join(signedHeaders, ";"),
		payloadHash,
	}, "\n"), nil
}

func canonicalQuery(u *url.URL) string {
	query := u.Query()
	keys := make([]string, 0, len(query))
	for key := range query {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	pairs := make([]string, 0)
	for _, key := range keys {
		values := query[key]
		sort.Strings(values)
		for _, value := range values {
			pairs = append(pairs, awsEncode(key)+"="+awsEncode(value))
		}
	}
	return strings.Join(pairs, "&")
}

func awsEncode(value string) string {
	encoded := url.QueryEscape(value)
	encoded = strings.ReplaceAll(encoded, "+", "%20")
	encoded = strings.ReplaceAll(encoded, "%7E", "~")
	return encoded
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

func hashHex(value []byte) string {
	hash := sha256.Sum256(value)
	return hex.EncodeToString(hash[:])
}

func spoolAndHash(r *http.Request, directory string) (string, func(), error) {
	if r.Body == nil {
		return hashHex(nil), func() {}, nil
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return "", nil, err
	}
	file, err := os.CreateTemp(directory, ".sigv4-body-*")
	if err != nil {
		return "", nil, err
	}
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(file, hash), io.LimitReader(r.Body, maxSinglePutSize+1))
	_ = r.Body.Close()
	if err != nil {
		_ = file.Close()
		_ = os.Remove(file.Name())
		return "", nil, err
	}
	if n > maxSinglePutSize {
		_ = file.Close()
		_ = os.Remove(file.Name())
		return "", nil, errors.New("request body exceeds the single PUT size limit")
	}
	if r.ContentLength >= 0 && n != r.ContentLength {
		_ = file.Close()
		_ = os.Remove(file.Name())
		return "", nil, errors.New("body length does not match content-length")
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		_ = file.Close()
		_ = os.Remove(file.Name())
		return "", nil, err
	}
	r.Body = file
	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			_ = file.Close()
			_ = os.Remove(file.Name())
		})
	}
	return hex.EncodeToString(hash.Sum(nil)), cleanup, nil
}

func releaseAuthenticatedBody(r *http.Request) {
	if cleanup, ok := r.Context().Value(authCleanupKey{}).(func()); ok {
		cleanup()
	}
}
