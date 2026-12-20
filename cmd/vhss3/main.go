package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"vhss3/internal/vhss3"
)

func main() {
	listen := flag.String("listen", env("VHSS3_LISTEN", ":9000"), "HTTP listen address")
	dataDir := flag.String("data-dir", env("VHSS3_DATA_DIR", "/data"), "persistent metadata and temporary file directory")
	encoderPath := flag.String("vhsfs-encode", env("VHSS3_ENCODER", "/usr/local/bin/vhsfs-encode"), "path to the VHSFS encoder")
	clientSecrets := flag.String("youtube-client-secrets", env("YOUTUBE_CLIENT_SECRETS", "/run/secrets/youtube-client-secrets.json"), "Google OAuth client secrets JSON")
	oauthToken := flag.String("youtube-token", env("YOUTUBE_TOKEN", "/run/secrets/youtube-token.json"), "OAuth token JSON containing a YouTube upload refresh token")
	accessKey := flag.String("s3-access-key", env("VHSS3_ACCESS_KEY", ""), "S3 access key")
	secretKey := flag.String("s3-secret-key", env("VHSS3_SECRET_KEY", ""), "S3 secret key")
	privacy := flag.String("youtube-privacy", env("YOUTUBE_PRIVACY", "unlisted"), "YouTube privacy status (private, unlisted, public)")
	cacheDir := flag.String("video-cache-dir", env("VHSS3_VIDEO_CACHE_DIR", "/data/video-cache"), "local cache directory for retrieved video and object data")
	cacheTTLText := flag.String("video-cache-ttl", env("VHSS3_VIDEO_CACHE_TTL", "24h"), "how long retrieved videos remain cached")
	ytdlpPath := flag.String("yt-dlp", env("VHSS3_YTDLP", "/opt/yt-dlp/bin/yt-dlp"), "path to yt-dlp")
	imageDumperPath := flag.String("vhsfs-image-dump", env("VHSS3_IMAGE_DUMPER", "/usr/local/bin/vhsfs-image-dump"), "path to the VHSFS image decoder")
	unsquashfsPath := flag.String("unsquashfs", env("VHSS3_UNSQUASHFS", "/usr/bin/unsquashfs"), "path to unsquashfs")
	flag.Parse()

	if *accessKey == "" || *secretKey == "" {
		log.Fatal("VHSS3_ACCESS_KEY and VHSS3_SECRET_KEY are required")
	}
	if *privacy != "private" && *privacy != "unlisted" && *privacy != "public" {
		log.Fatal("YOUTUBE_PRIVACY must be private, unlisted, or public")
	}
	if err := os.MkdirAll(*dataDir, 0o700); err != nil {
		log.Fatalf("create data directory: %v", err)
	}

	catalog, err := vhss3.OpenCatalog(filepath.Join(*dataDir, "catalog.json"))
	if err != nil {
		log.Fatalf("open catalog: %v", err)
	}
	uploader, err := vhss3.NewYouTubeUploader(*clientSecrets, *oauthToken, *privacy, nil)
	if err != nil {
		log.Fatalf("configure YouTube uploader: %v", err)
	}
	cacheTTL, err := time.ParseDuration(*cacheTTLText)
	if err != nil || cacheTTL <= 0 {
		log.Fatal("VHSS3_VIDEO_CACHE_TTL must be a positive Go duration, such as 24h")
	}
	reader, err := vhss3.NewObjectReadCache(vhss3.ReadCacheConfig{
		Directory:  *cacheDir,
		TTL:        cacheTTL,
		Downloader: vhss3.YTDLPDownloader{Path: *ytdlpPath},
		Dumper:     vhss3.ExecVHSFSImageDumper{Path: *imageDumperPath},
		Extractor:  vhss3.ExecSquashFSExtractor{Path: *unsquashfsPath},
	})
	if err != nil {
		log.Fatalf("configure video read cache: %v", err)
	}
	if err := reader.PruneExpired(); err != nil {
		log.Fatalf("prune expired video cache entries: %v", err)
	}

	handler := vhss3.NewServer(vhss3.ServerConfig{
		Catalog:   catalog,
		Encoder:   vhss3.ExecEncoder{Path: *encoderPath},
		Uploader:  uploader,
		Reader:    reader,
		TempDir:   filepath.Join(*dataDir, "tmp"),
		AccessKey: *accessKey,
		SecretKey: *secretKey,
	})
	server := &http.Server{
		Addr:              *listen,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go reader.RunJanitor(ctx)
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			log.Printf("HTTP server shutdown: %v", err)
		}
	}()

	log.Printf("vhss3 listening on %s", *listen)
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("HTTP server: %v", err)
	}
}

func env(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
