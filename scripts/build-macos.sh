#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT_DIR"

echo "==> [macOS] Generating icons (AppIcon.icns & src-tauri/icons)..."
go run ./cmd/genicon

echo "==> [macOS] Building universal Go core sidecar (arm64 + amd64)..."
BUILD_TMP="$(mktemp -d)"
trap 'rm -rf "$BUILD_TMP"' EXIT

CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -ldflags="-s -w" -o "$BUILD_TMP/core-arm64" ./cmd/icom-tci-bridge
CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build -ldflags="-s -w" -o "$BUILD_TMP/core-amd64" ./cmd/icom-tci-bridge
lipo -create -output "$BUILD_TMP/icom-tci-bridge-core" "$BUILD_TMP/core-arm64" "$BUILD_TMP/core-amd64"

echo "==> [macOS] Building Tauri v2 release binary..."
if ! cargo build --release --offline --manifest-path src-tauri/Cargo.toml; then
  cargo build --release --manifest-path src-tauri/Cargo.toml
fi

TAURI_BIN="$ROOT_DIR/src-tauri/target/release/jiyang-bridge"
if [[ ! -f "$TAURI_BIN" ]]; then
  echo "ERROR: missing Tauri binary at $TAURI_BIN" >&2
  exit 1
fi

rm -rf "$ROOT_DIR/dist/macOS"
APP_DIR="$ROOT_DIR/dist/macOS/基阳桥接器.app"
mkdir -p "$APP_DIR/Contents/MacOS" "$APP_DIR/Contents/Resources"

cp "$TAURI_BIN" "$APP_DIR/Contents/MacOS/jiyang-bridge"
cp "$BUILD_TMP/icom-tci-bridge-core" "$APP_DIR/Contents/Resources/icom-tci-bridge-core"
cp desktop/macos/Info.plist "$APP_DIR/Contents/Info.plist"
cp assets/AppIcon.icns "$APP_DIR/Contents/Resources/AppIcon.icns"
chmod +x "$APP_DIR/Contents/MacOS/jiyang-bridge" "$APP_DIR/Contents/Resources/icom-tci-bridge-core"

echo "==> [macOS] Signing app bundle (ad-hoc)..."
codesign --force --deep --sign - "$APP_DIR"
codesign --verify --deep --strict "$APP_DIR"

echo "==> [macOS] Creating drag-to-install DMG..."
DMG_STAGE="$BUILD_TMP/dmg_stage"
mkdir -p "$DMG_STAGE"
cp -R "$APP_DIR" "$DMG_STAGE/"
ln -s /Applications "$DMG_STAGE/Applications"
cat > "$DMG_STAGE/首次打开说明.txt" <<'EOF'
基阳桥接器 (macOS Tauri 桌面版)
================================

1. 请将「基阳桥接器.app」拖入「Applications (应用程序)」文件夹。
2. 由于本软件采用本地自签名，发给其他 Mac 使用时，首次打开若提示
   “无法打开，因为无法验证开发者 / 已损坏”，请打开「终端 (Terminal)」执行：

   xattr -cr /Applications/基阳桥接器.app && open /Applications/基阳桥接器.app

3. 配置与 WSJT-X 说明：
   - IC-7300MK2：CI-V 默认 0xB6，DATA MOD 设为 LAN，TCI 127.0.0.1:40001
   - IC-705：CI-V 默认 0xA4，DATA MOD 设为 WLAN，TCI 127.0.0.1:40002
   - WSJT-X Improved / JTDX：Rig 选 TCI Client，Audio 选 TCI Audio
EOF

DMG_OUT="$ROOT_DIR/dist/基阳桥接器-macOS.dmg"
rm -f "$DMG_OUT" "$ROOT_DIR/dist/ICOM-TCI-Bridge-macOS.zip"
hdiutil create -volname "基阳桥接器" -srcfolder "$DMG_STAGE" -ov -format UDZO "$DMG_OUT"
hdiutil verify "$DMG_OUT"

echo "==> [macOS] Done: $APP_DIR and $DMG_OUT"
