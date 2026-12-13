#!/usr/bin/env bash
set -euo pipefail

cat <<'EOF'
========================================================================
  基阳桥接器 — 发给其他用户的使用与首次打开解锁命令
========================================================================

[1] 发给其他 macOS 用户（文件：dist/基阳桥接器-macOS.dmg）
    安装步骤：打开 DMG 后，把「基阳桥接器.app」拖入「Applications」文件夹。
    因为未经过 Apple 公证，首次打开若提示“无法验证开发者/已损坏”，
    请让对方打开「终端 (Terminal)」执行以下一条命令即可正常启动：

      xattr -cr /Applications/基阳桥接器.app && open /Applications/基阳桥接器.app

    （如果双击 DMG 本身也被下载隔离属性拦截，可先执行：）
      xattr -cr ~/Downloads/基阳桥接器-macOS.dmg && open ~/Downloads/基阳桥接器-macOS.dmg

[2] 发给其他 Windows 用户（文件：dist/基阳桥接器-Windows-x64-Setup.exe 或 dist/基阳桥接器-Windows-x64.zip）
    - 安装版：直接运行 基阳桥接器-Windows-x64-Setup.exe（若 SmartScreen 提示，点「更多信息 → 仍要运行」）。
    - 绿色免安装版：解压 基阳桥接器-Windows-x64.zip 到同一文件夹后运行 基阳桥接器.exe（需保留同目录下的 icom-tci-bridge-core.exe）。
    - 若老旧精简版 Windows 10 缺少 Edge WebView2 运行时，可在命令行安装：
      winget install Microsoft.EdgeWebView2Runtime
========================================================================
EOF
