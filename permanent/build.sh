#!/bin/sh
set -eu
cd -- "$(dirname -- "$0")"
[ "$#" -eq 0 ] || { printf '%s\n' 'usage: build.sh (see README.md for build-time configuration)' >&2; exit 64; }
mkdir -p build
# All input must have the exact lexical shape intended for the Go linker.
field() {
    printf '%s\n' "$2" | awk -v p="$3" 'NR == 1 && $0 ~ p { ok=1 } END { exit !(NR == 1 && ok) }' || {
        printf 'Invalid or missing %s\n' "$1" >&2; exit 64;
    }
}
ip='^[0-9]+[.][0-9]+[.][0-9]+[.][0-9]+$'
mac='^([0-9a-f][0-9a-f]:){5}[0-9a-f][0-9a-f]$'
peer='^([0-9A-F][0-9A-F]:){5}[0-9A-F][0-9A-F]$'
sha='^[0-9a-f]{64}$'
field STEREO_LEFT_IP "${STEREO_LEFT_IP:-}" "$ip"
field STEREO_RIGHT_IP "${STEREO_RIGHT_IP:-}" "$ip"
field STEREO_LEFT_MAC "${STEREO_LEFT_MAC:-}" "$mac"
field STEREO_RIGHT_MAC "${STEREO_RIGHT_MAC:-}" "$mac"
field STEREO_PEER_MAC "${STEREO_PEER_MAC:-}" "$peer"
field STEREO_TEE_SHA "${STEREO_TEE_SHA:-}" "$sha"
field STEREO_BRIDGE_SHA "${STEREO_BRIDGE_SHA:-}" "$sha"
field STEREO_ROUTE_CHECK_SHA "${STEREO_ROUTE_CHECK_SHA:-}" "$sha"
ld="-s -w -buildid= -X main.sourceIP=$STEREO_LEFT_IP -X main.rightIP=$STEREO_RIGHT_IP -X main.sourceMAC=$STEREO_LEFT_MAC -X main.rightMAC=$STEREO_RIGHT_MAC -X main.peerMAC=$STEREO_PEER_MAC -X main.teeSHA=$STEREO_TEE_SHA -X main.bridgeSHA=$STEREO_BRIDGE_SHA -X main.routeCheckSHA=$STEREO_ROUTE_CHECK_SHA"
CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 GOTOOLCHAIN=local GOPROXY=off \
    go build -trimpath -buildvcs=false -ldflags="$ld" -o build/stereoctl.armhf .
