#!/bin/sh
# Builds the getrandom shim for 32-bit ARM musl (Alpine on webOS TVs). Needs zig.
set -e
cd "$(dirname "$0")"
zig cc -target arm-linux-musleabihf -mcpu=generic+v7a -shared -fPIC -O2 -s -o ../cmd/couchd/compat-getrandom.so getrandom.c
