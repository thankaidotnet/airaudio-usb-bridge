#!/bin/sh
set -eu
cd "$(dirname "$0")"
mkdir -p out
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -buildvcs=false -o out/pcm-bridge-arm64 .
