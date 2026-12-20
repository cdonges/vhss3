package vhss3

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func signedTestRequest(t *testing.T, method, target, body string) *http.Request {
	t.Helper()
	request := httptest.NewRequest(method, target, strings.NewReader(body))
	now := time.Now().UTC()
	date := now.Format("20060102T150405Z")
	request.Header.Set("X-Amz-Date", date)
	request.Header.Set("X-Amz-Content-Sha256", hashHex([]byte(body)))
	signedHeaders := []string{"content-length", "host", "x-amz-content-sha256", "x-amz-date"}
	canonical, err := canonicalRequest(request, signedHeaders, request.Header.Get("X-Amz-Content-Sha256"))
	if err != nil {
		t.Fatal(err)
	}
	scopeDate := now.Format("20060102")
	stringToSign := "AWS4-HMAC-SHA256\n" + date + "\n" +
		scopeDate + "/us-east-1/s3/aws4_request\n" + hashHex([]byte(canonical))
	signature := hexString(hmacSHA256(deriveSigningKey("test-secret", scopeDate, "us-east-1", "s3"), []byte(stringToSign)))
	request.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=test-access/"+scopeDate+"/us-east-1/s3/aws4_request, SignedHeaders=content-length;host;x-amz-content-sha256;x-amz-date, Signature="+signature)
	return request
}

func hexString(value []byte) string {
	const digits = "0123456789abcdef"
	result := make([]byte, len(value)*2)
	for i, b := range value {
		result[2*i] = digits[b>>4]
		result[2*i+1] = digits[b&0xf]
	}
	return string(result)
}

func TestSigV4RejectsTamperedBody(t *testing.T) {
	request := signedTestRequest(t, http.MethodPut, "http://example.test/bucket/object", "original")
	request.Body = http.NoBody
	request.ContentLength = 0
	recorder := httptest.NewRecorder()
	auth := sigV4Auth{accessKey: "test-access", secretKey: "test-secret", tempDir: t.TempDir()}
	if _, ok := auth.authenticate(recorder, request); ok {
		t.Fatal("expected changed request body to fail authentication")
	}
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusForbidden)
	}
}

func TestSigV4RejectsInvalidSignature(t *testing.T) {
	request := signedTestRequest(t, http.MethodGet, "http://example.test/bucket?list-type=2", "")
	request.Header.Set("Authorization", strings.Replace(request.Header.Get("Authorization"), "Signature=", "Signature=00", 1))
	recorder := httptest.NewRecorder()
	auth := sigV4Auth{accessKey: "test-access", secretKey: "test-secret", tempDir: t.TempDir()}
	if _, ok := auth.authenticate(recorder, request); ok {
		t.Fatal("expected invalid signature to fail authentication")
	}
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusForbidden)
	}
}
