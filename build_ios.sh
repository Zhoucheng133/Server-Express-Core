#!/bin/bash
set -euo pipefail
cd "$(dirname "$0")"
mkdir -p build/ios
stage=$(mktemp -d "$PWD/build/ios/stage.XXXXXX")
trap 'rm -rf "$stage"' EXIT
mkdir "$stage/headers"
for kind in device sim; do
  sdk=iphoneos
  flags="-arch arm64 -mios-version-min=13.0"
  if [[ "$kind" == sim ]]; then
    sdk=iphonesimulator
    flags="-arch arm64 -target arm64-apple-ios13.0-simulator"
  fi
  CGO_ENABLED=1 GOOS=ios GOARCH=arm64 \
    CC="$(xcrun --sdk "$sdk" --find clang)" \
    CGO_CFLAGS="-isysroot $(xcrun --sdk "$sdk" --show-sdk-path) $flags" \
    go build -buildmode=c-archive -o "$stage/libcore-$kind.a" .
done
cp "$stage/libcore-device.h" "$stage/headers/libcore.h"
xcodebuild -create-xcframework \
  -library "$stage/libcore-device.a" -headers "$stage/headers" \
  -library "$stage/libcore-sim.a" -headers "$stage/headers" \
  -output "$stage/core.xcframework"
if [[ -d build/ios/core.xcframework ]]; then
  mv build/ios/core.xcframework "$stage/previous.xcframework"
fi
mv "$stage/core.xcframework" build/ios/
echo "Built build/ios/core.xcframework"
