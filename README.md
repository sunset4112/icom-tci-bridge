# 基阳桥接器 — ICOM → TCI 桌面网关 (IC-7300MK2 / IC-705)

基于 **Tauri v2**（Rust 原生桌面壳 + macOS WKWebView / Windows WebView2）与 **Go** 核心引擎（零第三方 Go 模块依赖）构建的 ICOM 原生 LAN/WLAN 网络协议转 **TCI 1.9** 桌面网关。  
可将 **ICOM IC-7300MK2**（有线 LAN）与 **ICOM IC-705**（Wi-Fi WLAN）通过网络直接桥接为完整的 TCI 服务（CAT 控制 + 双向网络音频流），直接对接 **WSJT-X Improved** 或 **JTDX**，**无需任何虚拟声卡或物理音频线**，并支持**双机同时在线工作**。

---

## 安装包（位于 `dist/`）

- **macOS 磁盘映像（`.dmg`）**：`dist/基阳桥接器-macOS.dmg`（内含 `基阳桥接器.app`、`/Applications` 快捷拖放链接与首次打开说明）
  - 基于 Tauri v2 + macOS 原生 `WKWebView` 与顶部菜单栏托盘图标；关闭窗口后台驻留，退出时自动释放 PTT 并注销电台会话。
  - 默认配置路径：`~/Library/Application Support/ICOM-TCI-Bridge/config.json`。
- **Windows 安装版与绿色版**：
  - 安装版：`dist/基阳桥接器-Windows-x64-Setup.exe`（NSIS 安装程序，含桌面与开始菜单快捷方式及卸载程序）
  - 绿色免安装版：`dist/基阳桥接器-Windows-x64.zip`（解压后确保 `基阳桥接器.exe` 与 `icom-tci-bridge-core.exe` 在同一目录即可运行）
  - 基于 Tauri v2 + Windows 原生 WebView2 与系统托盘图标；默认配置路径：`%AppData%\ICOM-TCI-Bridge\config.json`（同目录放 `config.json` 可启用便携模式）。

---

## 发给其他用户的使用与解锁命令

你可以直接运行 `./scripts/share-commands.sh` 打印并复制以下说明发给其他同事/友台：

### 1. 发给其他 macOS 用户（`基阳桥接器-macOS.dmg`）
打开 DMG 将 **「基阳桥接器.app」** 拖入 **「Applications」** 后，由于本地构建未经过 Apple 公证，首次打开若系统拦截提示“无法验证开发者/已损坏”，请让对方在「终端」执行：

```bash
xattr -cr /Applications/基阳桥接器.app && open /Applications/基阳桥接器.app
```

如果双击 `.dmg` 文件本身就被下载隔离拦截，可先执行：

```bash
xattr -cr ~/Downloads/基阳桥接器-macOS.dmg && open ~/Downloads/基阳桥接器-macOS.dmg
```

### 2. 发给其他 Windows 用户
- 安装版运行 `基阳桥接器-Windows-x64-Setup.exe`，如遇 SmartScreen 提示点击「更多信息 → 仍要运行」。
- 绿色版解压 `基阳桥接器-Windows-x64.zip` 后保持 `基阳桥接器.exe` 与 `icom-tci-bridge-core.exe` 同目录运行。
- 若老版本 Windows 10 缺少 Edge WebView2 运行时，可在终端运行：
  ```powershell
  winget install Microsoft.EdgeWebView2Runtime
  ```

---

## 电台与 WSJT-X 设置要点

1. **IC-7300MK2 (LAN 网口)**：开启网络远程控制（端口 `50001`，账号密码），CI-V 默认 `0xB6`，**必设** `MENU > SET > Connectors > MOD Input > DATA MOD = LAN`。
2. **IC-705 (Wi-Fi WLAN)**：连入同一局域网并开启远程控制（端口 `50001`，账号密码），CI-V 默认 `0xA4`，**必设** `MENU > SET > Connectors > MOD Input > DATA MOD = WLAN`。
3. **WSJT-X Improved / JTDX**：
   - `Settings > Radio`：Rig 选 **`TCI Client`**，Server 填 `127.0.0.1:40001`（7300MK2）或 `127.0.0.1:40002`（705），Mode 选 **`Data/Pkt`**，PTT Method 选 **`CAT`**。
   - `Settings > Audio`：Input 和 Output 均选 **`TCI Audio`**。
   - 同时运行两套 WSJT-X：
     ```bash
     wsjtx --rig-name=IC7300MK2
     wsjtx --rig-name=IC705
     ```

---

## 从源码构建与测试

```bash
cd /Users/wyb/.gemini/antigravity/scratch/icom-tci-bridge

# 运行全部 Go 测试与竞态检测
go test -v -race ./...

# 构建 Tauri macOS (.app + .dmg) 与 Windows (Setup.exe + .zip)
bash scripts/build-all.sh

# 查看发给其他用户的命令提示
bash scripts/share-commands.sh
```
