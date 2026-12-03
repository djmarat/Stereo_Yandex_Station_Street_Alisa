#!/bin/sh
set -eu
umask 077
cd -- "$(dirname -- "$0")"
mkdir -p build
stage=$(mktemp -d build/package.XXXXXXXX)
trap 'rm -rf -- "$stage"' EXIT
CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 go build -trimpath -buildvcs=false \
    -ldflags='-s -w -buildid=' -o "$stage/bt-ready" .
(cd "$stage" && shasum -a 256 bt-ready > MANIFEST && shasum -a 256 -c MANIFEST)
: > "$stage/DISABLED"
trap - EXIT
printf '%s\n' "$stage"
