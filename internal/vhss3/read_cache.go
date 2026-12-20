package vhss3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type ReadSeekCloser interface {
	io.Reader
	io.Seeker
	io.Closer
}

type ObjectReader interface {
	OpenObject(context.Context, string) (ReadSeekCloser, error)
	Evict(string) error
}

type VideoDownloader interface {
	Download(context.Context, string, string) (string, error)
}

type VHSFSImageDumper interface {
	Dump(context.Context, string, string) error
}

type SquashFSExtractor interface {
	Extract(context.Context, string, string) error
}

type ReadCacheConfig struct {
	Directory  string
	TTL        time.Duration
	Downloader VideoDownloader
	Dumper     VHSFSImageDumper
	Extractor  SquashFSExtractor
}

type ObjectReadCache struct {
	directory  string
	ttl        time.Duration
	downloader VideoDownloader
	dumper     VHSFSImageDumper
	extractor  SquashFSExtractor
	now        func() time.Time
	locks      keyedLocks
}

func NewObjectReadCache(config ReadCacheConfig) (*ObjectReadCache, error) {
	if config.Directory == "" {
		return nil, errors.New("read cache directory is required")
	}
	if config.TTL <= 0 {
		return nil, errors.New("read cache TTL must be positive")
	}
	if config.Downloader == nil || config.Dumper == nil || config.Extractor == nil {
		return nil, errors.New("read cache downloader, VHSFS image dumper, and SquashFS extractor are required")
	}
	return &ObjectReadCache{
		directory:  config.Directory,
		ttl:        config.TTL,
		downloader: config.Downloader,
		dumper:     config.Dumper,
		extractor:  config.Extractor,
		now:        time.Now,
		locks:      keyedLocks{entries: make(map[string]*keyedLock)},
	}, nil
}

func (c *ObjectReadCache) OpenObject(ctx context.Context, videoID string) (ReadSeekCloser, error) {
	if !validYouTubeID(videoID) {
		return nil, errors.New("invalid YouTube video ID")
	}
	unlock := c.locks.lock(videoID)
	defer unlock()

	if err := os.MkdirAll(c.directory, 0o700); err != nil {
		return nil, fmt.Errorf("create video cache directory: %w", err)
	}
	entryDir := filepath.Join(c.directory, videoID)
	objectPath := filepath.Join(entryDir, "root", "object")
	valid, err := c.entryValid(entryDir, objectPath)
	if err != nil {
		return nil, err
	}
	if valid {
		return os.Open(objectPath)
	}
	if err := os.RemoveAll(entryDir); err != nil {
		return nil, fmt.Errorf("remove invalid video cache entry: %w", err)
	}

	workingDir, err := os.MkdirTemp(c.directory, ".download-"+videoID+"-")
	if err != nil {
		return nil, fmt.Errorf("create video cache workspace: %w", err)
	}
	defer func() {
		if err := os.RemoveAll(workingDir); err != nil {
			log.Printf("remove video cache workspace: %v", err)
		}
	}()

	downloadDir := filepath.Join(workingDir, "download")
	if err := os.Mkdir(downloadDir, 0o700); err != nil {
		return nil, fmt.Errorf("create video download directory: %w", err)
	}
	videoPath, err := c.downloader.Download(ctx, videoID, downloadDir)
	if err != nil {
		return nil, fmt.Errorf("download YouTube video %s: %w", videoID, err)
	}
	if err := ensureRegularFileWithin(downloadDir, videoPath); err != nil {
		return nil, fmt.Errorf("validate downloaded YouTube video: %w", err)
	}

	imagePath := filepath.Join(workingDir, "image.sqfs")
	if err := c.dumper.Dump(ctx, videoPath, imagePath); err != nil {
		return nil, fmt.Errorf("decode VHSFS video %s: %w", videoID, err)
	}
	rootDir := filepath.Join(workingDir, "root")
	if err := os.Mkdir(rootDir, 0o700); err != nil {
		return nil, fmt.Errorf("create extracted object directory: %w", err)
	}
	if err := c.extractor.Extract(ctx, imagePath, rootDir); err != nil {
		return nil, fmt.Errorf("extract SquashFS image from video %s: %w", videoID, err)
	}
	if err := ensureRegularFileWithin(rootDir, filepath.Join(rootDir, "object")); err != nil {
		return nil, fmt.Errorf("validate extracted object: %w", err)
	}
	if err := os.Remove(imagePath); err != nil {
		return nil, fmt.Errorf("remove temporary SquashFS image: %w", err)
	}
	if err := writeCacheMarker(filepath.Join(workingDir, ".cached-at"), c.now()); err != nil {
		return nil, fmt.Errorf("write video cache marker: %w", err)
	}
	if err := os.Rename(workingDir, entryDir); err != nil {
		return nil, fmt.Errorf("publish video cache entry: %w", err)
	}
	return os.Open(objectPath)
}

func (c *ObjectReadCache) Evict(videoID string) error {
	if !validYouTubeID(videoID) {
		return errors.New("invalid YouTube video ID")
	}
	unlock := c.locks.lock(videoID)
	defer unlock()
	if err := os.RemoveAll(filepath.Join(c.directory, videoID)); err != nil {
		return fmt.Errorf("remove cached YouTube video %s: %w", videoID, err)
	}
	return nil
}

func (c *ObjectReadCache) entryValid(entryDir, objectPath string) (bool, error) {
	marker := filepath.Join(entryDir, ".cached-at")
	entryInfo, err := os.Lstat(entryDir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("stat video cache entry: %w", err)
	}
	if !entryInfo.IsDir() {
		return false, nil
	}
	info, err := os.Lstat(marker)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("stat video cache marker: %w", err)
	}
	if !info.Mode().IsRegular() || c.now().Sub(info.ModTime()) >= c.ttl {
		return false, nil
	}
	objectInfo, err := os.Lstat(objectPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("stat cached object: %w", err)
	}
	return objectInfo.Mode().IsRegular(), nil
}

func (c *ObjectReadCache) PruneExpired() error {
	if err := os.MkdirAll(c.directory, 0o700); err != nil {
		return fmt.Errorf("create video cache directory: %w", err)
	}
	entries, err := os.ReadDir(c.directory)
	if err != nil {
		return fmt.Errorf("read video cache directory: %w", err)
	}
	var failures []error
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".download-") || !validYouTubeID(entry.Name()) {
			continue
		}
		unlock := c.locks.lock(entry.Name())
		entryPath := filepath.Join(c.directory, entry.Name())
		valid, entryErr := c.entryValid(entryPath, filepath.Join(entryPath, "root", "object"))
		if entryErr == nil && !valid {
			entryErr = os.RemoveAll(entryPath)
		}
		unlock()
		if entryErr != nil {
			failures = append(failures, fmt.Errorf("prune cache entry %q: %w", entry.Name(), entryErr))
		}
	}
	return errors.Join(failures...)
}

func (c *ObjectReadCache) RunJanitor(ctx context.Context) {
	interval := c.ttl / 2
	if interval < time.Minute {
		interval = time.Minute
	}
	if interval > time.Hour {
		interval = time.Hour
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := c.PruneExpired(); err != nil {
				log.Printf("prune video cache: %v", err)
			}
		}
	}
}

type YTDLPDownloader struct {
	Path string
}

func (d YTDLPDownloader) Download(ctx context.Context, videoID, outputDir string) (string, error) {
	if !validYouTubeID(videoID) {
		return "", errors.New("invalid YouTube video ID")
	}
	outputTemplate := filepath.Join(outputDir, "%(id)s.%(ext)s")
	videoURL := "https://www.youtube.com/watch?v=" + videoID
	cmd := exec.CommandContext(ctx, d.Path,
		"--no-playlist",
		"--no-progress",
		"--no-warnings",
		"--no-cache-dir",
		"--js-runtimes", "node",
		"--format", "bestvideo/best",
		"--output", outputTemplate,
		videoURL,
	)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("yt-dlp failed: %w: %s", err, strings.TrimSpace(string(output)))
	}
	entries, err := os.ReadDir(outputDir)
	if err != nil {
		return "", fmt.Errorf("list downloaded video files: %w", err)
	}
	var videoPath string
	for _, entry := range entries {
		if entry.IsDir() || strings.HasSuffix(entry.Name(), ".part") {
			continue
		}
		if videoPath != "" {
			return "", errors.New("yt-dlp produced more than one media file")
		}
		videoPath = filepath.Join(outputDir, entry.Name())
	}
	if videoPath == "" {
		return "", errors.New("yt-dlp completed without producing a media file")
	}
	return videoPath, nil
}

type ExecVHSFSImageDumper struct {
	Path string
}

func (d ExecVHSFSImageDumper) Dump(ctx context.Context, videoPath, outputPath string) error {
	cmd := exec.CommandContext(ctx, d.Path, videoPath, outputPath)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("vhsfs-image-dump failed: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

type ExecSquashFSExtractor struct {
	Path string
}

func (e ExecSquashFSExtractor) Extract(ctx context.Context, imagePath, outputDir string) error {
	cmd := exec.CommandContext(ctx, e.Path, "-no-progress", "-d", outputDir, imagePath)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("unsquashfs failed: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

func ensureRegularFileWithin(directory, path string) error {
	relative, err := filepath.Rel(directory, path)
	if err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return errors.New("file path is outside the expected directory")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("path is not a regular file")
	}
	return nil
}

func writeCacheMarker(path string, value time.Time) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Chtimes(path, value, value)
}

func validYouTubeID(videoID string) bool {
	if len(videoID) != 11 {
		return false
	}
	for _, char := range videoID {
		if !(char >= 'a' && char <= 'z') &&
			!(char >= 'A' && char <= 'Z') &&
			!(char >= '0' && char <= '9') &&
			char != '_' && char != '-' {
			return false
		}
	}
	return true
}

type keyedLock struct {
	mutex sync.Mutex
	refs  int
}

type keyedLocks struct {
	mutex   sync.Mutex
	entries map[string]*keyedLock
}

func (l *keyedLocks) lock(key string) func() {
	l.mutex.Lock()
	entry := l.entries[key]
	if entry == nil {
		entry = &keyedLock{}
		l.entries[key] = entry
	}
	entry.refs++
	l.mutex.Unlock()

	entry.mutex.Lock()
	return func() {
		entry.mutex.Unlock()
		l.mutex.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(l.entries, key)
		}
		l.mutex.Unlock()
	}
}
