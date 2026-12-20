package vhss3

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type testVideoDownloader struct {
	mu    sync.Mutex
	calls int
}

func (d *testVideoDownloader) Download(_ context.Context, videoID, outputDir string) (string, error) {
	d.mu.Lock()
	d.calls++
	d.mu.Unlock()
	path := filepath.Join(outputDir, videoID+".mp4")
	return path, os.WriteFile(path, []byte("video bytes"), 0o600)
}

type testImageDumper struct{}

func (testImageDumper) Dump(_ context.Context, videoPath, outputPath string) error {
	video, err := os.ReadFile(videoPath)
	if err != nil {
		return err
	}
	return os.WriteFile(outputPath, video, 0o600)
}

type testSquashFSExtractor struct{}

func (testSquashFSExtractor) Extract(_ context.Context, imagePath, outputDir string) error {
	image, err := os.ReadFile(imagePath)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(outputDir, "object"), append([]byte("object:"), image...), 0o600)
}

func TestObjectReadCacheDownloadsOnceAndExpires(t *testing.T) {
	downloader := &testVideoDownloader{}
	now := time.Now().UTC()
	cache, err := NewObjectReadCache(ReadCacheConfig{
		Directory:  t.TempDir(),
		TTL:        time.Hour,
		Downloader: downloader,
		Dumper:     testImageDumper{},
		Extractor:  testSquashFSExtractor{},
	})
	if err != nil {
		t.Fatal(err)
	}
	cache.now = func() time.Time { return now }

	readObject := func() string {
		t.Helper()
		file, err := cache.OpenObject(context.Background(), "abcdefghijk")
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		data, err := io.ReadAll(file)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}

	if got := readObject(); got != "object:video bytes" {
		t.Fatalf("first read = %q", got)
	}
	if got := readObject(); got != "object:video bytes" {
		t.Fatalf("cached read = %q", got)
	}
	if downloader.calls != 1 {
		t.Fatalf("downloads before expiry = %d, want 1", downloader.calls)
	}
	if _, err := os.Stat(filepath.Join(cache.directory, "abcdefghijk", "download", "abcdefghijk.mp4")); err != nil {
		t.Fatalf("cached video is missing: %v", err)
	}

	now = now.Add(2 * time.Hour)
	if got := readObject(); got != "object:video bytes" {
		t.Fatalf("read after expiry = %q", got)
	}
	if downloader.calls != 2 {
		t.Fatalf("downloads after expiry = %d, want 2", downloader.calls)
	}
	if err := cache.Evict("abcdefghijk"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(cache.directory, "abcdefghijk")); !os.IsNotExist(err) {
		t.Fatalf("cache entry still exists after eviction: %v", err)
	}
}

func TestObjectReadCacheCoalescesConcurrentMisses(t *testing.T) {
	downloader := &testVideoDownloader{}
	cache, err := NewObjectReadCache(ReadCacheConfig{
		Directory:  t.TempDir(),
		TTL:        time.Hour,
		Downloader: downloader,
		Dumper:     testImageDumper{},
		Extractor:  testSquashFSExtractor{},
	})
	if err != nil {
		t.Fatal(err)
	}

	const readers = 8
	var wait sync.WaitGroup
	errs := make(chan error, readers)
	for range readers {
		wait.Add(1)
		go func() {
			defer wait.Done()
			file, err := cache.OpenObject(context.Background(), "abcdefghijk")
			if err == nil {
				_, err = io.ReadAll(file)
				closeErr := file.Close()
				if err == nil {
					err = closeErr
				}
			}
			errs <- err
		}()
	}
	wait.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if downloader.calls != 1 {
		t.Fatalf("concurrent cache misses triggered %d downloads, want 1", downloader.calls)
	}
}
