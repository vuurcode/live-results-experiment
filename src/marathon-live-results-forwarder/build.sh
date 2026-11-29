#!/bin/sh
# Builds the forwarder into dist/ for the systems it runs on. Each program is a single file without dependencies.
set -eu
cd "$(dirname "$0")"
for target in windows/amd64 windows/arm64 linux/amd64 linux/arm64 darwin/amd64 darwin/arm64; do
	os=${target%/*}
	arch=${target#*/}
	ext=''
	if [ "$os" = windows ]; then ext=.exe; fi
	CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -ldflags='-s -w' -o "dist/marathon-live-results-forwarder-$os-$arch$ext" ./cmd/marathon-live-results-forwarder
done
