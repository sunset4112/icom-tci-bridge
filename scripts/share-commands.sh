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

[2] 发给其他 Windows 用户（单文件绿色版 / 安装版）
    - 单文件绿色版：直接发 基阳桥接器-Windows-x64.exe（或 dist/Windows/基阳桥接器.exe），
      单个 exe 即可直接双击运行，无需附带其他文件。
    - 安装版：运行 基阳桥接器-Windows-x64-Setup.exe。
    - 若 SmartScreen 提示未签名，点「更多信息 → 仍要运行」。
    - 若老旧精简版 Windows 10 缺少 Edge WebView2 运行时，可在命令行安装：
      winget install Microsoft.EdgeWebView2Runtime
========================================================================
EOF
