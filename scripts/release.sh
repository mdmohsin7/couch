#!/bin/sh
# Build every release artifact into dist/.
set -eu
cd "$(dirname "$0")/.."
rm -rf dist && mkdir dist
export CGO_ENABLED=0
GOOS=linux GOARCH=arm GOARM=7 go build -trimpath -ldflags="-s -w" -o dist/couchd-linux-arm ./cmd/couchd
for t in darwin/arm64 darwin/amd64 linux/amd64 linux/arm64 windows/amd64; do
  os=${t%/*}; arch=${t#*/}; ext=; [ "$os" = windows ] && ext=.exe
  GOOS=$os GOARCH=$arch go build -trimpath -ldflags="-s -w" -o "dist/couch-$os-$arch$ext" ./cmd/couch
done
python3 scripts/mkipk.py tvapp dist/org.local.couch.ipk >/dev/null
cp install.sh install-cli.sh dist/
(cd dist && shasum -a 256 * > SHA256SUMS)
ls -la dist
