#!/bin/sh
# Builds dist/: one .vvpp package per system (a zip with the program and its manifest), plus the bare programs.
set -eu
cd "$(dirname "$0")"
version=$(sed -n 's/.*version *= "\(.*\)".*/\1/p' client.go | head -1)
grep -q "\"version\": \"$version\"" engine_manifest.json || { echo "engine_manifest.json has another version" >&2; exit 1; }
rm -rf dist && mkdir dist
while read -r target os arch; do
  exe=aniwaffle-engine
  [ "$os" = windows ] && exe=$exe.exe
  dir=dist/$target && mkdir "$dir"
  CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -ldflags="-s -w" -o "$dir/$exe" .
  cp engine_manifest.json LICENSE licenses/GO_LICENSE "$dir/"
  python3 -m zipfile -c "dist/aniwaffle-engine-$version-$target.vvpp" "$dir"/*
done <<'END'
windows-x64 windows amd64
mac-arm64 darwin arm64
mac-x64 darwin amd64
linux-x64 linux amd64
linux-arm64 linux arm64
END
