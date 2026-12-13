#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT_DIR"

chmod +x scripts/*.sh
bash scripts/build-macos.sh
bash scripts/build-windows.sh

echo ""
echo "=== Build Summary ==="
ls -lh dist/基阳桥接器-macOS.dmg dist/基阳桥接器-Windows-x64-Setup.exe dist/基阳桥接器-Windows-x64.zip dist/Windows/基阳桥接器.exe
du -sh dist/macOS/基阳桥接器.app
echo ""
bash scripts/share-commands.sh
