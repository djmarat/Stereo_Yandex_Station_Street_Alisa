#!/bin/sh
set -eu
cd -- "$(dirname -- "$0")"
zig=${ZIG:-zig}
out=${TEE_BUILD_DIR:-build}
export ZIG_LOCAL_CACHE_DIR="$PWD/build/zig-local"
export ZIG_GLOBAL_CACHE_DIR="$PWD/build/zig-global"
mkdir -p "$out"
armcc() {
    "$zig" cc -target arm-linux-gnueabihf.2.28 -mcpu=cortex_a53 \
        -std=c11 -O2 -Wall -Wextra -Werror "$@"
}
armcc -shared -fPIC -fvisibility=hidden -ffunction-sections -fdata-sections \
    -Wl,-z,relro,-z,now,-z,defs,--gc-sections,--as-needed,--version-script=pcm_tee.map \
    -Wl,-soname,libbt_pcm_tee.so pcm_tee.c -pthread -ldl -o "$out/libbt_pcm_tee.armhf.so"
armcc -UNDEBUG -shared -fPIC -Wl,--version-script=fixture.map,-soname,libfixture.armhf.so \
    fake.c -o "$out/libfixture.armhf.so"
armcc -UNDEBUG probe.c "$out/libfixture.armhf.so" -pthread -Wl,-rpath,'$ORIGIN' -ldl -o "$out/probe.armhf"
armcc -UNDEBUG late_probe.c -ldl -o "$out/late-probe.armhf"
armcc -DPCM_TEE_TEST -shared -fPIC -fvisibility=hidden \
    -Wl,-z,relro,-z,now,-z,defs,--version-script=pcm_tee.map \
    pcm_tee.c -pthread -ldl -o "$out/libtee-fixture.armhf.so"
