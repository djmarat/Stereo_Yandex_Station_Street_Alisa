#!/bin/sh
set -eu
umask 077
cd -- "$(dirname -- "$0")"
mkdir -p build
stage=$(mktemp -d build/package.XXXXXXXX)
trap 'rm -rf -- "$stage"' EXIT
export ZIG_LOCAL_CACHE_DIR="$PWD/build/zig-local" ZIG_GLOBAL_CACHE_DIR="$PWD/build/zig-global"
"${ZIG:-zig}" cc -target arm-linux-musleabihf -mcpu=cortex_a53 \
    -std=gnu11 -O2 -Wall -Wextra -Werror -static -s evdev/mic-control.c -o "$stage/mic-control"
size=$(wc -c < "$stage/mic-control" | tr -d '[:space:]')
(cd "$stage" && shasum -a 256 mic-control > helper.sha)
read -r digest _ < "$stage/helper.sha"
CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 go build -trimpath -buildvcs=false \
    -ldflags="-s -w -buildid= -X main.helperSHA256=$digest -X main.helperSize=$size" -o "$stage/bt-mic" .
(cd "$stage" && shasum -a 256 bt-mic mic-control > MANIFEST && shasum -a 256 -c MANIFEST)
rm -- "$stage/helper.sha"
: > "$stage/DISABLED"
trap - EXIT
printf '%s\n' "$stage"
