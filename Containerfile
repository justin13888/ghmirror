# ghmirror container image. Build with `mise run image` (podman or docker).
#
# The build stage always runs on the build machine's architecture and
# cross-compiles, so a multi-arch build needs emulation only for the two
# `apk`/`adduser` steps of the runtime stage.
#
# The Go version must equal the one in mise.toml; `mise run chart:invariants`
# fails when they differ. Dependabot keeps the tags and digests current.
FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27.4-alpine3.24@sha256:0a5f7fe796599ff487605987432e7619ae45beeb2fba4c2ce0b907879932aebf AS build
ARG TARGETOS
ARG TARGETARCH
# The release version (vX.Y.Z). Empty for a development build, which then
# reports itself as "dev".
ARG VERSION=""
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
      -ldflags "-s -w -X github.com/justin13888/ghmirror/internal/version.Version=${VERSION}" \
      -o /out/ghmirror ./cmd/ghmirror

FROM docker.io/library/alpine:3.24.4@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf
ARG VERSION=""
LABEL org.opencontainers.image.title="ghmirror" \
      org.opencontainers.image.description="Read-only GitHub mirror with retained history, served over HTTP" \
      org.opencontainers.image.source="https://github.com/justin13888/ghmirror" \
      org.opencontainers.image.licenses="AGPL-3.0-only" \
      org.opencontainers.image.version="${VERSION}"
# git: Alpine's base `git` package carries everything ghmirror runs
# (fetch over https through git-remote-https, upload-pack, repack,
# pack-objects, bundle); `git-daemon` (http-backend) is not needed.
# /data is created owned by the service user so that a fresh named volume
# mounted there inherits the ownership.
# tini is PID 1: it reaps the git helpers a killed git leaves behind, forwards
# signals to ghmirror and exits with ghmirror's exit code.
RUN apk add --no-cache ca-certificates git tini \
 && addgroup -g 65532 -S ghmirror \
 && adduser -u 65532 -S -D -H -G ghmirror -h /data/.ghmirror/home -s /sbin/nologin ghmirror \
 && install -d -o 65532 -g 65532 -m 0750 /data
COPY --from=build /out/ghmirror /usr/local/bin/ghmirror
USER 65532:65532
WORKDIR /
VOLUME /data
EXPOSE 8080 9090
ENTRYPOINT ["/sbin/tini", "--", "/usr/local/bin/ghmirror"]
