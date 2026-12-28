#!/bin/sh
# Builds the release files into out/. Publishing them is a separate step (the owner's).
set -eu
cd "$(dirname "$0")"
rm -rf out && mkdir out
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w -buildid=" -o out/pays-once-linux-amd64 .
(cd out && sha256sum pays-once-linux-amd64 > SHA256SUMS && cat SHA256SUMS)
