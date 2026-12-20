# vhss3

An experimental, Dockerized S3-compatible gateway that encodes each uploaded
object with VHSFS and uploads the resulting video to YouTube.

> **Prototype limitation:** `PutObject`, `GetObject` (including byte ranges),
> `DeleteObject`, bucket creation, `HeadObject`, and `ListObjectsV2` are
> implemented. Multipart uploads are not. Reads use `yt-dlp` to fetch the
> playable YouTube rendition, then decode it locally; this is unofficial and
> may break as YouTube changes its player.

## Requirements

- Docker Engine with Docker Compose v2
- A Google Cloud project with the YouTube Data API v3 enabled
- YouTube OAuth client credentials and a refresh token authorized for both
  `https://www.googleapis.com/auth/youtube.upload` and
  `https://www.googleapis.com/auth/youtube.force-ssl`
- YouTube videos must be accessible to `yt-dlp`; uploads default to **unlisted**
  so the cache can retrieve them. Anyone with an unlisted video's URL can watch
  it, so this is not equivalent to private storage.

### YouTube OAuth credentials

Create a Google Cloud project, enable the YouTube Data API v3, configure its
OAuth consent screen, and create an OAuth client ID. Download the client
secrets JSON; the application accepts Google's `installed` or `web` client
configuration and needs its `client_id`, `client_secret`, and `token_uri`.

Authorize the YouTube account that will own the videos and obtain an OAuth
token JSON containing a **refresh token**. The authorization must include both
scopes:

- `youtube.upload` allows `PutObject` to upload videos.
- `youtube.force-ssl` allows `DeleteObject` to delete videos.

The service reads the client secrets and token files at startup, refreshes
access tokens in memory, and does not write refreshed tokens back to disk. Keep
the refresh token secure. If it is revoked or expires, obtain a replacement
token and restart the service. A token issued without `youtube.force-ssl` must
be re-authorized before `DeleteObject` will work.

The Docker build compiles `vhsfs-encode` and a small `vhsfs-image-dump` helper
from the pinned VHSFS revision in the Dockerfile. It also includes `yt-dlp`,
`unsquashfs`, the runtime libraries, and VHSFS's corresponding source/license.
To update the upstream revision, pass a commit hash as
`--build-arg VHSFS_REF=<commit>`. The encoder is invoked with
`INPUT_DIR OUTPUT_MP4 --verify`.

## Build and run

The GitHub Actions workflow runs tests and builds the image. Pushes publish
`ghcr.io/cdonges/vhss3` to GitHub Container Registry: the default branch is
tagged `latest`, branches use their branch name, and Git tags use their tag
name. Pull requests build without publishing. Make the GHCR package public in
its package settings if you want to pull it without authenticating; otherwise
run `docker login ghcr.io` first.

```sh
mkdir -p data
sudo chown 65532:65532 data
mkdir -p secrets
cp /path/to/client-secrets.json /path/to/youtube-token.json ./secrets/
```

Create a `.env` file next to `compose.yml` with your own credentials and the
absolute paths to those OAuth files:

```dotenv
VHSS3_ACCESS_KEY=replace-with-a-random-access-key
VHSS3_SECRET_KEY=replace-with-a-long-random-secret
YOUTUBE_CLIENT_SECRETS_FILE=/absolute/path/to/secrets/client-secrets.json
YOUTUBE_TOKEN_FILE=/absolute/path/to/secrets/youtube-token.json
VHSS3_VIDEO_CACHE_TTL=24h
```

Set restrictive permissions on `.env` and the OAuth files, and make sure the
container's unprivileged UID `65532` can read the OAuth files. For example, on
a Linux host, assign the files to UID `65532` and limit access to their owner.
Do not commit `.env`, OAuth files, refresh tokens, or real S3 credentials.
The S3 access and secret keys are credentials for this gateway only; they are
not AWS credentials and can be generated locally.

Start the service using the published image:

```sh
docker compose pull
docker compose up -d
docker compose logs -f
```

The sample Compose configuration binds the S3 endpoint to localhost port 9000.
The mounted `data` directory contains the persistent catalog, temporary files,
and video cache. The catalog maps bucket/key names to YouTube video IDs and
object metadata; uploaded raw bytes are not retained after encoding and upload.
Protect the endpoint and credentials, and use a TLS reverse proxy if exposing
the service beyond the local host. This is an experimental prototype, not a
hardened public storage service.

On the first `GetObject` for a video, the service downloads the complete
playable video and decodes its embedded SquashFS image. It caches both the
downloaded video and extracted object on disk; subsequent reads and ranges
are served locally. The default cache lifetime is 24 hours. Configure it with
`VHSS3_VIDEO_CACHE_TTL` (a Go duration such as `6h` or `48h`) and
`VHSS3_VIDEO_CACHE_DIR`. Expired entries are removed by a background janitor.
Allow enough disk space for both the video (which can be several times larger
than the uploaded object) and the extracted object.

## S3 operations

Use path-style requests with SigV4 credentials. For example, with AWS CLI:

```sh
aws --endpoint-url http://localhost:9000 s3 mb s3://archives
aws --endpoint-url http://localhost:9000 s3 cp ./file.bin s3://archives/file.bin
aws --endpoint-url http://localhost:9000 s3api head-object \
  --bucket archives --key file.bin
aws --endpoint-url http://localhost:9000 s3api list-objects-v2 \
  --bucket archives
```

S3 region should be `us-east-1`. The returned ETag is the MD5 of the uploaded
object. `HeadObject` also returns `x-amz-meta-youtube-video-id`. `GetObject`
downloads and decodes on a cache miss, then supports HTTP byte-range reads from
the local extracted object.

`DeleteObject` permanently deletes the mapped YouTube video before removing
its catalog entry; deleting a key that is already absent is idempotent.

Currently unsupported: multipart uploads, presigned requests, virtual-host-
style buckets, and AWS streaming/chunked payload signing. Existing videos
uploaded as private must be made unlisted (or otherwise made accessible to
`yt-dlp`) before they can be read.
