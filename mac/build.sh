#!/bin/sh
# Builds WildLink.app: the Go service and the native window, for Apple Silicon and Intel.
# Run it on a Mac from the top of the repository:
#
#   sh mac/build.sh                    the version in main.go, into ./WildLink.app
#   V=1.0.0 OUT=t/old EXTRA_LDFLAGS="-X main.updatePublicKey=..." sh mac/build.sh     a test build
set -e
V=${V:-$(grep -oE 'appVersion[[:space:]]*=[[:space:]]*"[^"]+"' main.go | cut -d'"' -f2)}
OUT=${OUT:-.}
APP="$OUT/WildLink.app/Contents"
rm -rf "$OUT/WildLink.app"
mkdir -p "$APP/MacOS" "$APP/Resources"
# the service (both Apple Silicon and Intel)
for arch in arm64 amd64; do
  GOOS=darwin GOARCH=$arch CGO_ENABLED=0 go build -trimpath \
    -ldflags "-s -w -X main.appVersion=$V $EXTRA_LDFLAGS" -o "$OUT/wildlink-$arch" .
done
lipo -create -output "$APP/Resources/wildlink" "$OUT/wildlink-arm64" "$OUT/wildlink-amd64"
# the native window
swiftc -O -target arm64-apple-macos11 -o "$OUT/WildLink-arm64" mac/main.swift
swiftc -O -target x86_64-apple-macos11 -o "$OUT/WildLink-x86_64" mac/main.swift
lipo -create -output "$APP/MacOS/WildLink" "$OUT/WildLink-arm64" "$OUT/WildLink-x86_64"
rm -f "$OUT/wildlink-arm64" "$OUT/wildlink-amd64" "$OUT/WildLink-arm64" "$OUT/WildLink-x86_64"
cp Info.plist.mac "$APP/Info.plist"
/usr/libexec/PlistBuddy -c "Set :CFBundleShortVersionString $V" -c "Set :CFBundleVersion $V" "$APP/Info.plist"
cp wildlink.icns "$APP/Resources/"
chmod 755 "$APP/MacOS/WildLink" "$APP/Resources/wildlink"
# ad-hoc signature: required for Apple Silicon to run it at all
codesign --force --deep --sign - "$OUT/WildLink.app"
codesign --verify --deep --strict "$OUT/WildLink.app"
echo "built $OUT/WildLink.app $V"
