# Agent instructions

## Project structure

- `cmd/vhss3` contains the service entry point and configuration.
- `internal/vhss3` contains the S3-compatible API, YouTube integration,
  catalog, and read cache.
- `tools/vhsfs-image-dump` contains the C++ helper built with the pinned VHSFS
  source in the Dockerfile.

## Development

- Keep changes focused and follow existing Go and C++ style.
- Run `gofmt` on changed Go files and `go test ./...` for Go changes.
- For Dockerfile, helper, or runtime dependency changes, verify with
  `docker build -t vhss3 .`.
- Keep upstream VHSFS and yt-dlp versions pinned; update their pins
  intentionally.
- Do not commit credentials, OAuth tokens, or local runtime data.

See `README.md` for architecture, configuration, S3 support, and operational
limitations.
