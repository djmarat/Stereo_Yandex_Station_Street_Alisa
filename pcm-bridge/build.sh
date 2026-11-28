#!/bin/sh
set -eu
cd "$(dirname "$0")"
mkdir -p build
flags='-std=c11 -O2 -Wall -Wextra -Wpedantic -Werror'
${CC:-cc} $flags pcm_bridge.c -o build/pcm-bridge-native
${CC:-cc} $flags -DBRIDGE_SYNTHETIC_TEST pcm_bridge.c -o build/pcm-bridge-test
${CC:-cc} $flags -DBRIDGE_SYNTHETIC_TEST -Dsendmsg=synthetic_sendmsg -Dpoll=synthetic_poll -c pcm_bridge.c -o build/bridge-partial.o
${CC:-cc} $flags build/bridge-partial.o test_partial.c -o build/pcm-bridge-test-partial
case ${1:-} in
    '') exit 0 ;;
    --armhf) ;;
    *) printf '%s\n' 'usage: build.sh [--armhf]' >&2; exit 64 ;;
esac
export ZIG_GLOBAL_CACHE_DIR="$PWD/build/zig-global"
export ZIG_LOCAL_CACHE_DIR="$PWD/build/zig-local"
export TMPDIR="$PWD/build"
"${ZIG:-zig}" cc -target arm-linux-gnueabihf.2.28 -mcpu=cortex_a53 \
    $flags -Wl,-s pcm_bridge.c -o build/pcm-bridge.armhf
