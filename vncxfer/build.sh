#!/bin/sh
# Builds the helper/agent for macOS (universal) and Windows into ./dist.
# Usage: vncxfer/build.sh [version]
set -eu
cd "$(dirname "$0")"
v=${1:-$(git describe --always --dirty 2>/dev/null || echo dev)}
ld="-s -w -X main.version=$v"
mkdir -p dist
CGO_ENABLED=1 GOARCH=arm64 go build -trimpath -ldflags "$ld" -o dist/vncxfer-darwin-arm64 .
CGO_ENABLED=1 GOARCH=amd64 CC="clang -arch x86_64" go build -trimpath -ldflags "$ld" -o dist/vncxfer-darwin-amd64 .
lipo -create -output dist/vncxfer-darwin-universal dist/vncxfer-darwin-arm64 dist/vncxfer-darwin-amd64
rm dist/vncxfer-darwin-arm64 dist/vncxfer-darwin-amd64
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "$ld" -o dist/vncxfer-windows-amd64.exe .
w=$(shasum -a 256 dist/vncxfer-windows-amd64.exe | cut -d' ' -f1 | tr a-f A-F)
m=$(shasum -a 256 dist/vncxfer-darwin-universal | cut -d' ' -f1)
sed "s/@SHA256_WINDOWS@/$w/" install.ps1 > dist/install.ps1
sed "s/@SHA256_DARWIN@/$m/" install.sh > dist/install.sh
(cd dist && shasum -a 256 vncxfer-* > SHA256SUMS)
ls -l dist
