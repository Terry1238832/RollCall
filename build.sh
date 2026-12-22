#!/bin/sh
# Builds RollCall.exe on any system with Go. The .syso file holds the icon and
# version; it only needs rebuilding (with mingw's windres) when assets change.
set -e
cd "$(dirname "$0")"
if command -v x86_64-w64-mingw32-windres >/dev/null; then
  (cd assets && x86_64-w64-mingw32-windres --preprocessor=gcc --preprocessor-arg=-E --preprocessor-arg=-xc --preprocessor-arg=-DRC_INVOKED -i rollcall.rc -O coff -o ../rsrc_windows_amd64.syso)
fi
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "-H windowsgui -s -w -X main.version=0.1.0" -o dist/RollCall.exe .
