ARG VHSFS_REF=8284ac027ef8983f0cf1e2577ede49b4508c0f89
ARG YT_DLP_VERSION=2026.12.12

FROM debian:trixie-slim AS ytdlp-build
ARG YT_DLP_VERSION
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates python3 python3-venv \
    && rm -rf /var/lib/apt/lists/*
RUN python3 -m venv /opt/yt-dlp \
    && /opt/yt-dlp/bin/pip install --no-cache-dir "yt-dlp[default]==${YT_DLP_VERSION}"

FROM debian:trixie-slim AS vhsfs-build
ARG VHSFS_REF
RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        build-essential ca-certificates cmake git libavcodec-dev libavformat-dev libavutil-dev \
        libfuse3-dev libsquashfs-dev libswscale-dev pkg-config zlib1g-dev \
    && rm -rf /var/lib/apt/lists/*
COPY tools/vhsfs-image-dump /src/vhsfs-image-dump
RUN git init /src/vhsfs \
    && git -C /src/vhsfs remote add origin https://github.com/fangfufu/VHSFS.git \
    && git -C /src/vhsfs fetch --depth 1 origin "$VHSFS_REF" \
    && git -C /src/vhsfs checkout --detach FETCH_HEAD \
    && cmake -S /src/vhsfs-image-dump -B /build \
        -DVHSFS_SOURCE_DIR=/src/vhsfs -DCMAKE_BUILD_TYPE=Release \
    && cmake --build /build --target vhsfs-encode vhsfs-image-dump --parallel 2

FROM golang:1.26-alpine AS build

WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/vhss3 ./cmd/vhss3

FROM debian:trixie-slim
RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        ca-certificates ffmpeg libsquashfs1 nodejs python3 squashfs-tools \
    && rm -rf /var/lib/apt/lists/* \
    && mkdir -p /data \
    && chown 65532:65532 /data
COPY --from=build /out/vhss3 /usr/local/bin/vhss3
COPY --from=ytdlp-build /opt/yt-dlp /opt/yt-dlp
COPY --from=vhsfs-build /build/vhsfs-encode /usr/local/bin/vhsfs-encode
COPY --from=vhsfs-build /build/vhsfs-image-dump /usr/local/bin/vhsfs-image-dump
COPY --from=vhsfs-build /src/vhsfs/LICENSE /usr/share/licenses/vhsfs/LICENSE
COPY --from=vhsfs-build /src/vhsfs/CMakeLists.txt /src/vhsfs/README.md /usr/src/vhsfs/
COPY --from=vhsfs-build /src/vhsfs/include /usr/src/vhsfs/include
COPY --from=vhsfs-build /src/vhsfs/src /usr/src/vhsfs/src
COPY --from=vhsfs-build /src/vhsfs/tests /usr/src/vhsfs/tests
COPY --from=vhsfs-build /src/vhsfs/docs /usr/src/vhsfs/docs
VOLUME ["/data"]
EXPOSE 9000
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/vhss3"]
