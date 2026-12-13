#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT_DIR"

echo "==> [Windows] Generating icons (icon.ico & src-tauri/icons)..."
go run ./cmd/genicon

WIN_DIR="$ROOT_DIR/dist/Windows"
EMBED_DIR="$ROOT_DIR/src-tauri/embedded"
rm -rf "$WIN_DIR"
mkdir -p "$WIN_DIR" "$EMBED_DIR"

echo "==> [Windows] Building embedded Go core sidecar (windows/amd64)..."
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 \
  go build -ldflags="-H=windowsgui -s -w" -o "$EMBED_DIR/icom-tci-bridge-core.exe" ./cmd/icom-tci-bridge

echo "==> [Windows] Cross-compiling standalone single-file Tauri v2 GUI binary (x86_64-pc-windows-msvc)..."
export PATH="/opt/homebrew/opt/llvm/bin:/opt/homebrew/bin:$PATH"
if ! cargo xwin build --release --offline --target x86_64-pc-windows-msvc --manifest-path src-tauri/Cargo.toml; then
  cargo xwin build --release --target x86_64-pc-windows-msvc --manifest-path src-tauri/Cargo.toml
fi

TAURI_WIN_BIN="$ROOT_DIR/src-tauri/target/x86_64-pc-windows-msvc/release/jiyang-bridge.exe"
if [[ ! -f "$TAURI_WIN_BIN" ]]; then
  echo "ERROR: missing Windows Tauri binary at $TAURI_WIN_BIN" >&2
  exit 1
fi
cp "$TAURI_WIN_BIN" "$WIN_DIR/基阳桥接器.exe"
cp "$TAURI_WIN_BIN" "$ROOT_DIR/dist/基阳桥接器-Windows-x64.exe"
rm -f "$ROOT_DIR/dist/基阳桥接器-Windows-x64.zip" "$ROOT_DIR/dist/ICOM-TCI-Bridge-Windows-x64.zip"

cp config.example.json "$WIN_DIR/config.example.json"
cat > "$WIN_DIR/使用说明.txt" <<'EOF'
基阳桥接器 (Windows x64 单文件绿色版)
======================================

1. 单文件直接运行（无需任何附属文件）：
   - 双击 基阳桥接器.exe 即可直接启动，无需附带其他 DLL 或后台文件。
   - 若 Windows SmartScreen 提示未签名，点击「更多信息 → 仍要运行」。
   - 若极少数精简版 Windows 10 提示缺少 WebView2，可运行：
     winget install Microsoft.EdgeWebView2Runtime

2. 配置文件位置：
   - 默认：%AppData%\ICOM-TCI-Bridge\config.json
   - 便携模式：将 config.json 放在 基阳桥接器.exe 同目录下即可优先读取。

3. 系统托盘：
   - 关闭主窗口会最小化到右下角系统托盘，保持 TCI 服务继续运行。
   - 右键托盘图标支持：显示主窗口、紧急释放全部 PTT、打开配置目录、重新加载界面、退出。

4. 电台与 WSJT-X 设置：
   - IC-7300MK2：CI-V 默认 0xB6，DATA MOD = LAN，TCI 127.0.0.1:40001
   - IC-705：CI-V 默认 0xA4，DATA MOD = WLAN，TCI 127.0.0.1:40002
   - WSJT-X Improved / JTDX：Rig 选 TCI Client，Audio 选 TCI Audio
EOF

echo "==> [Windows] Building NSIS Setup installer..."
rm -f "$ROOT_DIR/dist/基阳桥接器-Windows-x64-Setup.exe"
makensis -V2 "$ROOT_DIR/scripts/installer.nsi"

echo "==> [Windows] Done: $WIN_DIR/基阳桥接器.exe, dist/基阳桥接器-Windows-x64.exe, and dist/基阳桥接器-Windows-x64-Setup.exe"
