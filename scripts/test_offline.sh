#!/bin/sh
set -eu
cd -- "$(dirname -- "$0")/.."
mkdir -p build/tmp build/go-cache
export TMPDIR="$PWD/build/tmp"
export GOCACHE="$PWD/build/go-cache" GOTOOLCHAIN=local GOPROXY=off GOWORK=off
python=${PYTHON:-python3}
(cd permanent && go test -count=1 ./... && go vet ./... && sh -n S99streetstereo && sh -n build.sh)
(cd pcm-bridge && sh build.sh && "$python" -B test_bridge.py -v)
(cd pcm-tee && "$python" -B test_pcm_tee.py)
(cd calibration && "$python" -B -m unittest discover -v)
