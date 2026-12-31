# check=error=true
FROM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS builder
# GOTOOLCHAIN=auto: a Renovate dep bump requiring a newer Go downloads that toolchain
# instead of failing the build; still reproducible because go.mod pins the
# toolchain version. `local` would hard-fail such a build.
ENV GOTOOLCHAIN=auto

WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download
COPY *.go ./
COPY internal/ internal/
# The release pipeline passes the channel tag; a local build reports dev.
ARG BUILD_VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 \
    go build -trimpath -ldflags="-s -w -X main.version=${BUILD_VERSION}" -o /plex-language-sync .
COPY LICENSE NOTICE ./
COPY scripts/collect-licenses.sh scripts/
RUN --mount=type=cache,target=/go/pkg/mod \
    sh scripts/collect-licenses.sh --name plex-language-sync .
# A named volume and a tmpfs take the mode of the folder they cover, so it is open to
# whatever user the container runs as. The store's own folder in it is closed.
# The commands reach the app through a socket in /run/plex-language-sync, closed to
# everybody but the user of the image. Another user mounts a tmpfs there.
RUN mkdir -p /out/data /out/run/plex-language-sync

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

COPY --chmod=755 --from=builder /plex-language-sync /plex-language-sync
COPY --from=builder /out/usr/share/licenses /usr/share/licenses
COPY --chmod=1777 --from=builder /out/data /data
COPY --chmod=0700 --chown=65532:65532 --from=builder /out/run/plex-language-sync /run/plex-language-sync
USER nonroot:nonroot
HEALTHCHECK --interval=30s --timeout=5s --retries=3 --start-period=15s \
    CMD ["/plex-language-sync", "health"]
ENTRYPOINT ["/plex-language-sync"]
