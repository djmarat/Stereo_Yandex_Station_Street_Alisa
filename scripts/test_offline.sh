#!/bin/sh
set -eu
cd -- "$(dirname -- "$0")/.."
mkdir -p build/tmp build/go-cache
export TMPDIR="$PWD/build/tmp"
export GOCACHE="$PWD/build/go-cache" GOTOOLCHAIN=local GOPROXY=off GOWORK=off
python=${PYTHON:-python3}
(cd permanent && go test -count=1 ./... && go vet ./... && sh -n S99streetstereo && sh -n build.sh)
(cd bt-ready && go test -count=1 ./... && go vet ./... && sh -n S99streetbtready && sh -n build_armhf.sh)
(cd bt-mic && command -v dbus-daemon >/dev/null && go test -count=1 ./... && go vet ./... && sh -n S99streetbtmic && sh -n build_armhf.sh)
"${CC:-cc}" -std=c11 -O2 -Wall -Wextra -Werror -UNDEBUG bt-mic/evdev/mic-control-test.c -o build/mic-control-test
build/mic-control-test
printf '%s\n' 'PASS evdev policy'
(cd pcm-bridge && sh build.sh && "$python" -B test_bridge.py -v)
(cd pcm-tee && "$python" -B test_pcm_tee.py)
(cd calibration && "$python" -B -m unittest discover -v)
