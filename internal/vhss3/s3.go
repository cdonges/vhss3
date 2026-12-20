package vhss3

import (
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const maxSinglePutSize = int64(5_000_000_000)

type Encoder interface {
	Encode(context.Context, string, string) error
}

type Uploader interface {
	Upload(context.Context, string, string, string) (string, error)
	Delete(context.Context, string) error
}

type ExecEncoder struct {
	Path string
}

func (e ExecEncoder) Encode(ctx context.Context, inputDir, outputPath string) error {
	cmd := exec.CommandContext(ctx, e.Path, inputDir, outputPath, "--verify")
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("vhsfs-encode failed: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

type ServerConfig struct {
	Catalog   *Catalog
	Encoder   Encoder
	Uploader  Uploader
	Reader    ObjectReader
	TempDir   string
	AccessKey string
	SecretKey string
}

type Server struct {
	catalog  *Catalog
	encoder  Encoder
	uploader Uploader
	reader   ObjectReader
	tempDir  string
	auth     sigV4Auth
	now      func() time.Time
}

func NewServer(config ServerConfig) *Server {
	return &Server{
		catalog:  config.Catalog,
		encoder:  config.Encoder,
		uploader: config.Uploader,
		reader:   config.Reader,
		tempDir:  config.TempDir,
		auth: sigV4Auth{
			accessKey: config.AccessKey,
			secretKey: config.SecretKey,
			tempDir:   config.TempDir,
		},
		now: time.Now,
	}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if s.catalog == nil || s.encoder == nil || s.uploader == nil || s.reader == nil || s.auth.accessKey == "" || s.auth.secretKey == "" {
		writeS3Error(w, r, http.StatusServiceUnavailable, "ServiceUnavailable", "server is not configured")
		return
	}
	cleanup, ok := s.auth.authenticate(w, r)
	if !ok {
		return
	}
	if cleanup != nil {
		defer cleanup()
		r = r.WithContext(context.WithValue(r.Context(), authCleanupKey{}, cleanup))
	}

	path := strings.TrimPrefix(r.URL.Path, "/")
	if path == "" {
		s.serveBuckets(w, r)
		return
	}
	bucket, key, hasKey := strings.Cut(path, "/")
	if bucket == "" {
		writeS3Error(w, r, http.StatusBadRequest, "InvalidURI", "bucket name is required")
		return
	}
	if !hasKey || key == "" {
		s.serveBucket(w, r, bucket)
		return
	}
	s.serveObject(w, r, bucket, key)
}

func (s *Server) serveBuckets(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, r, "GET")
		return
	}
	type bucketEntry struct {
		Name         string `xml:"Name"`
		CreationDate string `xml:"CreationDate"`
	}
	type owner struct {
		ID          string `xml:"ID"`
		DisplayName string `xml:"DisplayName"`
	}
	response := struct {
		XMLName xml.Name      `xml:"ListAllMyBucketsResult"`
		Xmlns   string        `xml:"xmlns,attr"`
		Owner   owner         `xml:"Owner"`
		Buckets []bucketEntry `xml:"Buckets>Bucket"`
	}{
		Xmlns: "http://s3.amazonaws.com/doc/2006-03-01/",
		Owner: owner{ID: "vhss3", DisplayName: "vhss3"},
	}
	for _, bucket := range s.catalog.Buckets() {
		response.Buckets = append(response.Buckets, bucketEntry{Name: bucket.Name, CreationDate: bucket.CreatedAt.UTC().Format(time.RFC3339)})
	}
	writeXML(w, http.StatusOK, response)
}

func (s *Server) serveBucket(w http.ResponseWriter, r *http.Request, bucket string) {
	if r.Method == http.MethodPut {
		if err := s.catalog.CreateBucket(bucket); err != nil {
			writeS3Error(w, r, http.StatusInternalServerError, "InternalError", "could not persist bucket")
			return
		}
		w.Header().Set("Location", "/"+bucket)
		w.WriteHeader(http.StatusOK)
		return
	}
	if !s.catalog.HasBucket(bucket) {
		writeS3Error(w, r, http.StatusNotFound, "NoSuchBucket", "the specified bucket does not exist")
		return
	}
	if r.Method == http.MethodHead {
		w.Header().Set("x-amz-bucket-region", "us-east-1")
		w.WriteHeader(http.StatusOK)
		return
	}
	if r.Method != http.MethodGet {
		methodNotAllowed(w, r, "GET, HEAD, PUT")
		return
	}
	if r.URL.Query().Get("list-type") != "2" {
		writeS3Error(w, r, http.StatusNotImplemented, "NotImplemented", "only ListObjectsV2 is supported")
		return
	}
	objects, _ := s.catalog.List(bucket)
	s.listObjectsV2(w, r, bucket, objects)
}

func (s *Server) listObjectsV2(w http.ResponseWriter, r *http.Request, bucket string, objects []Object) {
	query := r.URL.Query()
	prefix := query.Get("prefix")
	delimiter := query.Get("delimiter")
	startAfter := query.Get("start-after")
	if token := query.Get("continuation-token"); token != "" {
		decoded, err := base64.RawURLEncoding.DecodeString(token)
		if err != nil {
			writeS3Error(w, r, http.StatusBadRequest, "InvalidToken", "continuation token is invalid")
			return
		}
		startAfter = string(decoded)
	}
	maxKeys, err := parseIntQuery(query.Get("max-keys"), 1000)
	if err != nil || maxKeys < 0 || maxKeys > 1000 {
		writeS3Error(w, r, http.StatusBadRequest, "InvalidArgument", "max-keys must be between 0 and 1000")
		return
	}
	type listEntry struct {
		marker       string
		object       *Object
		commonPrefix string
	}
	entries := make([]listEntry, 0, len(objects))
	commonPrefixes := make(map[string]struct{})
	for _, object := range objects {
		if !strings.HasPrefix(object.Key, prefix) || object.Key <= startAfter {
			continue
		}
		if delimiter != "" {
			remainder := strings.TrimPrefix(object.Key, prefix)
			if separator := strings.Index(remainder, delimiter); separator >= 0 {
				commonPrefix := prefix + remainder[:separator+len(delimiter)]
				if commonPrefix > startAfter {
					if _, seen := commonPrefixes[commonPrefix]; !seen {
						entries = append(entries, listEntry{marker: commonPrefix, commonPrefix: commonPrefix})
						commonPrefixes[commonPrefix] = struct{}{}
					}
				}
				continue
			}
		}
		item := object
		entries = append(entries, listEntry{marker: object.Key, object: &item})
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].marker < entries[j].marker
	})
	truncated := maxKeys > 0 && len(entries) > maxKeys
	if truncated {
		entries = entries[:maxKeys]
	}
	type item struct {
		Key          string `xml:"Key"`
		LastModified string `xml:"LastModified"`
		ETag         string `xml:"ETag"`
		Size         int64  `xml:"Size"`
		StorageClass string `xml:"StorageClass"`
	}
	response := struct {
		XMLName               xml.Name `xml:"ListBucketResult"`
		Xmlns                 string   `xml:"xmlns,attr"`
		Name                  string   `xml:"Name"`
		Prefix                string   `xml:"Prefix"`
		KeyCount              int      `xml:"KeyCount"`
		MaxKeys               int      `xml:"MaxKeys"`
		IsTruncated           bool     `xml:"IsTruncated"`
		ContinuationToken     string   `xml:"ContinuationToken,omitempty"`
		NextContinuationToken string   `xml:"NextContinuationToken,omitempty"`
		Contents              []item   `xml:"Contents"`
		CommonPrefixes        []struct {
			Prefix string `xml:"Prefix"`
		} `xml:"CommonPrefixes"`
	}{
		Xmlns:             "http://s3.amazonaws.com/doc/2006-03-01/",
		Name:              bucket,
		Prefix:            prefix,
		KeyCount:          len(entries),
		MaxKeys:           maxKeys,
		IsTruncated:       truncated,
		ContinuationToken: query.Get("continuation-token"),
	}
	for _, entry := range entries {
		if entry.object == nil {
			response.CommonPrefixes = append(response.CommonPrefixes, struct {
				Prefix string `xml:"Prefix"`
			}{Prefix: entry.commonPrefix})
			continue
		}
		object := entry.object
		response.Contents = append(response.Contents, item{
			Key:          object.Key,
			LastModified: object.LastModified.UTC().Format(time.RFC3339),
			ETag:         `"` + object.ETag + `"`,
			Size:         object.Size,
			StorageClass: "STANDARD",
		})
	}
	if truncated && len(entries) > 0 {
		response.NextContinuationToken = base64.RawURLEncoding.EncodeToString([]byte(entries[len(entries)-1].marker))
	}
	writeXML(w, http.StatusOK, response)
}

func (s *Server) serveObject(w http.ResponseWriter, r *http.Request, bucket, key string) {
	switch r.Method {
	case http.MethodPut:
		s.putObject(w, r, bucket, key)
	case http.MethodHead:
		object, ok := s.catalog.Get(bucket, key)
		if !ok {
			if !s.catalog.HasBucket(bucket) {
				writeS3Error(w, r, http.StatusNotFound, "NoSuchBucket", "the specified bucket does not exist")
			} else {
				writeS3Error(w, r, http.StatusNotFound, "NoSuchKey", "the specified key does not exist")
			}
			return
		}
		w.Header().Set("Content-Length", strconv.FormatInt(object.Size, 10))
		w.Header().Set("ETag", `"`+object.ETag+`"`)
		w.Header().Set("Last-Modified", object.LastModified.UTC().Format(http.TimeFormat))
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("x-amz-meta-youtube-video-id", object.VideoID)
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		s.getObject(w, r, bucket, key)
	case http.MethodDelete:
		s.deleteObject(w, r, bucket, key)
	default:
		methodNotAllowed(w, r, "PUT, HEAD, GET, DELETE")
	}
}

func (s *Server) getObject(w http.ResponseWriter, r *http.Request, bucket, key string) {
	if !s.catalog.HasBucket(bucket) {
		writeS3Error(w, r, http.StatusNotFound, "NoSuchBucket", "the specified bucket does not exist")
		return
	}
	object, exists := s.catalog.Get(bucket, key)
	if !exists {
		writeS3Error(w, r, http.StatusNotFound, "NoSuchKey", "the specified key does not exist")
		return
	}
	file, err := s.reader.OpenObject(r.Context(), object.VideoID)
	if err != nil {
		log.Printf("read object %q in bucket %q from YouTube video %q: %v", key, bucket, object.VideoID, err)
		writeS3Error(w, r, http.StatusBadGateway, "ServiceUnavailable", "could not retrieve object from YouTube")
		return
	}
	defer func() {
		if err := file.Close(); err != nil {
			log.Printf("close cached object %q in bucket %q: %v", key, bucket, err)
		}
	}()
	size, err := file.Seek(0, io.SeekEnd)
	if err != nil {
		log.Printf("seek cached object %q in bucket %q: %v", key, bucket, err)
		writeS3Error(w, r, http.StatusBadGateway, "ServiceUnavailable", "could not seek cached object")
		return
	}
	if size != object.Size {
		log.Printf("cached object %q in bucket %q has size %d, catalog says %d", key, bucket, size, object.Size)
		writeS3Error(w, r, http.StatusBadGateway, "ServiceUnavailable", "cached object size does not match catalog")
		return
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		log.Printf("rewind cached object %q in bucket %q: %v", key, bucket, err)
		writeS3Error(w, r, http.StatusBadGateway, "ServiceUnavailable", "could not seek cached object")
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("ETag", `"`+object.ETag+`"`)
	w.Header().Set("x-amz-meta-youtube-video-id", object.VideoID)
	http.ServeContent(w, r, key, object.LastModified, file)
}

func (s *Server) deleteObject(w http.ResponseWriter, r *http.Request, bucket, key string) {
	if !s.catalog.HasBucket(bucket) {
		writeS3Error(w, r, http.StatusNotFound, "NoSuchBucket", "the specified bucket does not exist")
		return
	}
	object, exists := s.catalog.Get(bucket, key)
	if !exists {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err := s.uploader.Delete(r.Context(), object.VideoID); err != nil {
		log.Printf("delete object %q in bucket %q from YouTube: %v", key, bucket, err)
		writeS3Error(w, r, http.StatusBadGateway, "ServiceUnavailable", "YouTube video deletion failed")
		return
	}
	_, err := s.catalog.Delete(bucket, key, object.VideoID)
	if err != nil {
		log.Printf("remove object %q in bucket %q from catalog after deleting YouTube video %q: %v", key, bucket, object.VideoID, err)
		writeS3Error(w, r, http.StatusInternalServerError, "InternalError", "YouTube video was deleted but catalog persistence failed")
		return
	}
	if err := s.reader.Evict(object.VideoID); err != nil {
		log.Printf("evict deleted YouTube video %q from read cache: %v", object.VideoID, err)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) putObject(w http.ResponseWriter, r *http.Request, bucket, key string) {
	if r.Header.Get("x-amz-copy-source") != "" {
		writeS3Error(w, r, http.StatusNotImplemented, "NotImplemented", "CopyObject is not supported")
		return
	}
	if !s.catalog.HasBucket(bucket) {
		writeS3Error(w, r, http.StatusNotFound, "NoSuchBucket", "create the bucket before uploading objects")
		return
	}
	if strings.Contains(key, "\x00") || key == "" {
		writeS3Error(w, r, http.StatusBadRequest, "InvalidObjectName", "object key is invalid")
		return
	}
	if r.ContentLength > maxSinglePutSize {
		writeS3Error(w, r, http.StatusBadRequest, "EntityTooLarge", "single PUT objects are limited to 5 GB")
		return
	}
	if err := os.MkdirAll(s.tempDir, 0o700); err != nil {
		writeS3Error(w, r, http.StatusInternalServerError, "InternalError", "could not create upload workspace")
		return
	}
	workspace, err := os.MkdirTemp(s.tempDir, "upload-*")
	if err != nil {
		writeS3Error(w, r, http.StatusInternalServerError, "InternalError", "could not create upload workspace")
		return
	}
	defer func() {
		if err := os.RemoveAll(workspace); err != nil {
			log.Printf("remove upload workspace: %v", err)
		}
	}()

	inputDir := filepath.Join(workspace, "input")
	if err := os.Mkdir(inputDir, 0o700); err != nil {
		log.Printf("create upload input directory: %v", err)
		writeS3Error(w, r, http.StatusInternalServerError, "InternalError", "could not create encoder input")
		return
	}
	inputPath := filepath.Join(inputDir, "object")
	input, err := os.OpenFile(inputPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		log.Printf("create object input: %v", err)
		writeS3Error(w, r, http.StatusInternalServerError, "InternalError", "could not create object input")
		return
	}
	md5Hash := md5.New()
	size, copyErr := io.Copy(io.MultiWriter(input, md5Hash), io.LimitReader(r.Body, maxSinglePutSize+1))
	closeErr := input.Close()
	releaseAuthenticatedBody(r)
	if copyErr != nil || closeErr != nil {
		log.Printf("write object input (copy error: %v, close error: %v)", copyErr, closeErr)
		writeS3Error(w, r, http.StatusBadRequest, "InvalidRequest", "could not read complete object body")
		return
	}
	if size > maxSinglePutSize {
		writeS3Error(w, r, http.StatusBadRequest, "EntityTooLarge", "single PUT objects are limited to 5 GB")
		return
	}
	if r.ContentLength >= 0 && r.ContentLength != size {
		writeS3Error(w, r, http.StatusBadRequest, "IncompleteBody", "received body length differs from Content-Length")
		return
	}
	videoPath := filepath.Join(workspace, "object.mp4")
	if err := s.encoder.Encode(r.Context(), inputDir, videoPath); err != nil {
		log.Printf("encode object %q in bucket %q: %v", key, bucket, err)
		writeS3Error(w, r, http.StatusInternalServerError, "InternalError", "VHSFS encoding failed")
		return
	}
	title := youtubeTitle(bucket, key)
	description := fmt.Sprintf("vhss3 object archive for s3://%s/%s", bucket, key)
	videoID, err := s.uploader.Upload(r.Context(), videoPath, title, description)
	if err != nil {
		log.Printf("upload object %q in bucket %q to YouTube: %v", key, bucket, err)
		writeS3Error(w, r, http.StatusBadGateway, "ServiceUnavailable", "YouTube upload failed")
		return
	}
	object := Object{
		Bucket:       bucket,
		Key:          key,
		Size:         size,
		ETag:         hex.EncodeToString(md5Hash.Sum(nil)),
		VideoID:      videoID,
		LastModified: s.now().UTC(),
	}
	if err := s.catalog.Put(object); err != nil {
		log.Printf("persist object %q in bucket %q after YouTube upload %q: %v", key, bucket, videoID, err)
		writeS3Error(w, r, http.StatusInternalServerError, "InternalError", "YouTube upload succeeded but catalog persistence failed")
		return
	}
	w.Header().Set("ETag", `"`+object.ETag+`"`)
	w.Header().Set("x-amz-meta-youtube-video-id", videoID)
	w.WriteHeader(http.StatusOK)
}

func youtubeTitle(bucket, key string) string {
	title := "vhss3: " + bucket + "/" + key
	runes := []rune(title)
	if len(runes) > 100 {
		return string(runes[:100])
	}
	return title
}

func methodNotAllowed(w http.ResponseWriter, r *http.Request, allow string) {
	w.Header().Set("Allow", allow)
	writeS3Error(w, r, http.StatusMethodNotAllowed, "MethodNotAllowed", "the requested method is not supported for this resource")
}

func writeXML(w http.ResponseWriter, status int, value any) {
	raw, err := xml.Marshal(value)
	if err != nil {
		http.Error(w, "XML encoding failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = w.Write(append([]byte(xml.Header), raw...))
}

func writeS3Error(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	response := struct {
		XMLName   xml.Name `xml:"Error"`
		Code      string   `xml:"Code"`
		Message   string   `xml:"Message"`
		Resource  string   `xml:"Resource"`
		RequestID string   `xml:"RequestId"`
	}{
		Code:      code,
		Message:   message,
		Resource:  r.URL.Path,
		RequestID: "vhss3",
	}
	if r.Method == http.MethodHead {
		w.WriteHeader(status)
		return
	}
	writeXML(w, status, response)
}

func parseIntQuery(value string, fallback int) (int, error) {
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		return 0, err
	}
	return parsed, nil
}
