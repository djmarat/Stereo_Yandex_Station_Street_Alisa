#!/bin/sh
set -eu
cd -- "$(dirname -- "$0")/.."
mkdir -p build/tmp
export ZIG_GLOBAL_CACHE_DIR="$PWD/build/zig-global"
export ZIG_LOCAL_CACHE_DIR="$PWD/build/zig-local"
export TMPDIR="$PWD/build/tmp"
zig=${ZIG:-zig}
armcc() {
    "$zig" cc -target arm-linux-gnueabihf.2.28 -mcpu=cortex_a53 \
        -std=c11 -O2 -Wall -Wextra -Werror "$@"
}
armcc run-client.c -o build/run-client.armhf
armcc check-alsa-silent.c -ldl -o build/check-alsa-silent.armhf
