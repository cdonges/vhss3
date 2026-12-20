package vhss3

import (
	"context"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type copyEncoder struct{}

func (copyEncoder) Encode(_ context.Context, inputDir, outputPath string) error {
	input, err := os.Open(filepath.Join(inputDir, "object"))
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := os.Create(outputPath)
	if err != nil {
		return err
	}
	defer output.Close()
	_, err = io.Copy(output, input)
	return err
}

type fakeUploader struct {
	deletedIDs []string
	deleteErr  error
}

type fakeObjectReader struct {
	path       string
	evictedIDs []string
}

func (r *fakeObjectReader) OpenObject(context.Context, string) (ReadSeekCloser, error) {
	return os.Open(r.path)
}

func (r *fakeObjectReader) Evict(videoID string) error {
	r.evictedIDs = append(r.evictedIDs, videoID)
	return nil
}
func (*fakeUploader) Upload(context.Context, string, string, string) (string, error) {
	return "youtube-video-id", nil
}

func (u *fakeUploader) Delete(_ context.Context, videoID string) error {
	u.deletedIDs = append(u.deletedIDs, videoID)
	return u.deleteErr
}

func TestS3PutHeadListAndExplicitReadFailure(t *testing.T) {
	catalog, err := OpenCatalog(filepath.Join(t.TempDir(), "catalog.json"))
	if err != nil {
		t.Fatal(err)
	}
	objectPath := filepath.Join(t.TempDir(), "cached-object")
	if err := os.WriteFile(objectPath, []byte("hello archive"), 0o600); err != nil {
		t.Fatal(err)
	}
	uploader := &fakeUploader{}
	reader := &fakeObjectReader{path: objectPath}
	server := NewServer(ServerConfig{
		Catalog:   catalog,
		Encoder:   copyEncoder{},
		Uploader:  uploader,
		Reader:    reader,
		TempDir:   t.TempDir(),
		AccessKey: "test-access",
		SecretKey: "test-secret",
	})

	createBucket := signedTestRequest(t, http.MethodPut, "http://example.test/archive", "")
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, createBucket)
	if recorder.Code != http.StatusOK {
		t.Fatalf("create bucket status = %d, want %d: %s", recorder.Code, http.StatusOK, recorder.Body.String())
	}

	body := "hello archive"
	put := signedTestRequest(t, http.MethodPut, "http://example.test/archive/nested/object.bin", body)
	recorder = httptest.NewRecorder()
	server.ServeHTTP(recorder, put)
	if recorder.Code != http.StatusOK {
		t.Fatalf("put status = %d, want %d: %s", recorder.Code, http.StatusOK, recorder.Body.String())
	}

	head := signedTestRequest(t, http.MethodHead, "http://example.test/archive/nested/object.bin", "")
	recorder = httptest.NewRecorder()
	server.ServeHTTP(recorder, head)
	if recorder.Code != http.StatusOK {
		t.Fatalf("head status = %d, want %d", recorder.Code, http.StatusOK)
	}
	if got := recorder.Header().Get("x-amz-meta-youtube-video-id"); got != "youtube-video-id" {
		t.Fatalf("video ID header = %q", got)
	}
	if got := recorder.Header().Get("Content-Length"); got != "13" {
		t.Fatalf("content length = %q, want 13", got)
	}

	list := signedTestRequest(t, http.MethodGet, "http://example.test/archive?list-type=2&prefix=nested%2F", "")
	recorder = httptest.NewRecorder()
	server.ServeHTTP(recorder, list)
	if recorder.Code != http.StatusOK {
		t.Fatalf("list status = %d, want %d: %s", recorder.Code, http.StatusOK, recorder.Body.String())
	}
	var result struct {
		Contents []struct {
			Key  string `xml:"Key"`
			Size int64  `xml:"Size"`
		} `xml:"Contents"`
	}
	if err := xml.Unmarshal(recorder.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Contents) != 1 || result.Contents[0].Key != "nested/object.bin" || result.Contents[0].Size != int64(len(body)) {
		t.Fatalf("unexpected object listing: %+v", result.Contents)
	}

	if err := catalog.Put(Object{Bucket: "archive", Key: "top.txt", Size: 1, ETag: "00", VideoID: "another-video"}); err != nil {
		t.Fatal(err)
	}
	delimited := signedTestRequest(t, http.MethodGet, "http://example.test/archive?list-type=2&delimiter=%2F&max-keys=1", "")
	recorder = httptest.NewRecorder()
	server.ServeHTTP(recorder, delimited)
	var delimitedResult struct {
		IsTruncated           bool   `xml:"IsTruncated"`
		NextContinuationToken string `xml:"NextContinuationToken"`
		CommonPrefixes        []struct {
			Prefix string `xml:"Prefix"`
		} `xml:"CommonPrefixes"`
		Contents []struct {
			Key string `xml:"Key"`
		} `xml:"Contents"`
	}
	if err := xml.Unmarshal(recorder.Body.Bytes(), &delimitedResult); err != nil {
		t.Fatal(err)
	}
	if recorder.Code != http.StatusOK || !delimitedResult.IsTruncated || len(delimitedResult.CommonPrefixes) != 1 ||
		delimitedResult.CommonPrefixes[0].Prefix != "nested/" || delimitedResult.NextContinuationToken == "" {
		t.Fatalf("unexpected delimited listing: status=%d result=%+v", recorder.Code, delimitedResult)
	}
	next := signedTestRequest(t, http.MethodGet, "http://example.test/archive?list-type=2&delimiter=%2F&continuation-token="+delimitedResult.NextContinuationToken, "")
	recorder = httptest.NewRecorder()
	server.ServeHTTP(recorder, next)
	if err := xml.Unmarshal(recorder.Body.Bytes(), &delimitedResult); err != nil {
		t.Fatal(err)
	}
	if recorder.Code != http.StatusOK || delimitedResult.IsTruncated || len(delimitedResult.Contents) != 1 || delimitedResult.Contents[0].Key != "top.txt" {
		t.Fatalf("unexpected second listing page: status=%d result=%+v", recorder.Code, delimitedResult)
	}

	get := signedTestRequest(t, http.MethodGet, "http://example.test/archive/nested/object.bin", "")
	recorder = httptest.NewRecorder()
	server.ServeHTTP(recorder, get)
	if recorder.Code != http.StatusOK || recorder.Body.String() != body {
		t.Fatalf("GET status/body = %d %q, want 200 %q", recorder.Code, recorder.Body.String(), body)
	}
	if recorder.Header().Get("ETag") == "" {
		t.Fatal("GET response is missing ETag")
	}

	rangeGet := signedTestRequest(t, http.MethodGet, "http://example.test/archive/nested/object.bin", "")
	rangeGet.Header.Set("Range", "bytes=0-4")
	recorder = httptest.NewRecorder()
	server.ServeHTTP(recorder, rangeGet)
	if recorder.Code != http.StatusPartialContent || recorder.Body.String() != "hello" ||
		recorder.Header().Get("Content-Range") != "bytes 0-4/13" {
		t.Fatalf("range GET status/body/content-range = %d %q %q", recorder.Code, recorder.Body.String(), recorder.Header().Get("Content-Range"))
	}

	missingGet := signedTestRequest(t, http.MethodGet, "http://example.test/archive/missing.bin", "")
	recorder = httptest.NewRecorder()
	server.ServeHTTP(recorder, missingGet)
	if recorder.Code != http.StatusNotFound || !strings.Contains(recorder.Body.String(), "NoSuchKey") {
		t.Fatalf("missing GET status/body = %d %q", recorder.Code, recorder.Body.String())
	}

	reopened, err := OpenCatalog(catalog.path)
	if err != nil {
		t.Fatal(err)
	}
	object, ok := reopened.Get("archive", "nested/object.bin")
	if !ok || object.VideoID != "youtube-video-id" {
		t.Fatalf("persisted object = %+v, found %t", object, ok)
	}

	deleteRequest := signedTestRequest(t, http.MethodDelete, "http://example.test/archive/nested/object.bin", "")
	recorder = httptest.NewRecorder()
	server.ServeHTTP(recorder, deleteRequest)
	if recorder.Code != http.StatusNoContent || len(uploader.deletedIDs) != 1 ||
		uploader.deletedIDs[0] != "youtube-video-id" || len(reader.evictedIDs) != 1 ||
		reader.evictedIDs[0] != "youtube-video-id" {
		t.Fatalf("delete status/body/upstream IDs/cache IDs = %d %q %v %v", recorder.Code, recorder.Body.String(), uploader.deletedIDs, reader.evictedIDs)
	}
	if _, exists := catalog.Get("archive", "nested/object.bin"); exists {
		t.Fatal("object remains in catalog after DeleteObject")
	}

	deleteRequest = signedTestRequest(t, http.MethodDelete, "http://example.test/archive/nested/object.bin", "")
	recorder = httptest.NewRecorder()
	server.ServeHTTP(recorder, deleteRequest)
	if recorder.Code != http.StatusNoContent || len(uploader.deletedIDs) != 1 {
		t.Fatalf("idempotent delete status/call count = %d %d", recorder.Code, len(uploader.deletedIDs))
	}

	if err := catalog.Put(Object{Bucket: "archive", Key: "preserve.bin", Size: 1, ETag: "00", VideoID: "existing-video"}); err != nil {
		t.Fatal(err)
	}
	uploader.deleteErr = errors.New("permission denied")
	deleteRequest = signedTestRequest(t, http.MethodDelete, "http://example.test/archive/preserve.bin", "")
	recorder = httptest.NewRecorder()
	server.ServeHTTP(recorder, deleteRequest)
	if recorder.Code != http.StatusBadGateway {
		t.Fatalf("failed upstream deletion status = %d, want %d", recorder.Code, http.StatusBadGateway)
	}
	if _, exists := catalog.Get("archive", "preserve.bin"); !exists {
		t.Fatal("object was removed from catalog after upstream deletion failed")
	}
}
