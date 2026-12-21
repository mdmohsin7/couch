#!/bin/sh
# Install the couch CLI on your computer (macOS or Linux):
#   curl -fsSL https://raw.githubusercontent.com/mdmohsin7/couch/main/install-cli.sh | sh
set -eu
REPO="${COUCH_REPO:-mdmohsin7/couch}"
DIR="${COUCH_BIN_DIR:-$HOME/.local/bin}"
os=$(uname -s | tr A-Z a-z); arch=$(uname -m)
case "$arch" in x86_64|amd64) arch=amd64 ;; arm64|aarch64) arch=arm64 ;; *) echo "unsupported: $arch"; exit 1 ;; esac
mkdir -p "$DIR"
curl -fsSL "https://github.com/$REPO/releases/latest/download/couch-$os-$arch" -o "$DIR/couch.new"
chmod +x "$DIR/couch.new" && mv "$DIR/couch.new" "$DIR/couch"
echo "installed $DIR/couch"
case ":$PATH:" in *":$DIR:"*) ;; *) echo "add $DIR to your PATH" ;; esac
echo "next: couch connect <tv-ip>"
