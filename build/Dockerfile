# The freeholdy build environment. build.sh is the only consumer: it builds this image,
# keeps one container from it, and runs every `go` command inside that container, so a
# server that runs freeholdy never needs a Go toolchain of its own.
#
# Changing this file changes the image tag build.sh derives from it (a hash of the file),
# which makes build.sh build a fresh image and recreate its container on the next run.
FROM golang:1.27.4-alpine

# git: `go mod download` fetches modules over git for some hosts (and the git service's
# tests run it). bash: the deploy/restore job scripts are bash, and their tests run them.
RUN apk add --no-cache git bash

# Module and build caches live on a named volume mounted here (build.sh), so they survive
# the container being recreated and a rebuild only compiles what changed.
ENV GOMODCACHE=/cache/mod \
    GOCACHE=/cache/build \
    CGO_ENABLED=0 \
    GOFLAGS=-trimpath

WORKDIR /src
CMD ["sleep", "infinity"]
