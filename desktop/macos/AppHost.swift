import Cocoa
import WebKit

@main
@MainActor
final class AppDelegate: NSObject, NSApplicationDelegate, NSWindowDelegate, WKUIDelegate {
    private var window: NSWindow!
    private var webView: WKWebView!
    private var statusItem: NSStatusItem?
    private var coreProcess: Process?
    private var stdoutPipe: Pipe?
    private var webBaseURL: URL?
    private var isQuitting = false
    private var stdoutBuffer = Data()

    static func main() {
        let app = NSApplication.shared
        let delegate = AppDelegate()
        app.delegate = delegate
        app.setActivationPolicy(.regular)
        app.run()
    }

    func applicationDidFinishLaunching(_ notification: Notification) {
        NSApp.appearance = NSAppearance(named: .darkAqua)
        if let resDir = Bundle.main.resourcePath {
            let icnsPath = (resDir as NSString).appendingPathComponent("AppIcon.icns")
            if let icon = NSImage(contentsOfFile: icnsPath) {
                NSApp.applicationIconImage = icon
            }
        }
        setupMainMenu()
        setupWindow()
        setupStatusItem()
        startCoreBackend()
    }

    func applicationShouldHandleReopen(_ sender: NSApplication, hasVisibleWindows flag: Bool) -> Bool {
        showMainWindow()
        return true
    }

    func applicationWillTerminate(_ notification: Notification) {
        stopCoreBackend()
    }

    func windowShouldClose(_ sender: NSWindow) -> Bool {
        if isQuitting {
            return true
        }
        // Hide to menu bar so TCI remains active for WSJT-X
        sender.orderOut(nil)
        return false
    }

    private func setupWindow() {
        let rect = NSRect(x: 0, y: 0, width: 1180, height: 780)
        window = NSWindow(
            contentRect: rect,
            styleMask: [.titled, .closable, .miniaturizable, .resizable],
            backing: .buffered,
            defer: false
        )
        window.title = "基阳桥接器"
        window.minSize = NSSize(width: 920, height: 640)
        window.backgroundColor = NSColor(calibratedRed: 0.043, green: 0.059, blue: 0.086, alpha: 1.0)
        window.center()
        window.delegate = self

        let config = WKWebViewConfiguration()
        config.preferences.setValue(true, forKey: "developerExtrasEnabled")
        webView = WKWebView(frame: rect, configuration: config)
        webView.uiDelegate = self
        webView.setValue(false, forKey: "drawsBackground")

        let loadingHTML = """
        <!DOCTYPE html><html><body style="margin:0;background:#0b0f16;color:#e6edf5;
        font-family:-apple-system,sans-serif;display:flex;align-items:center;justify-content:center;height:100vh;">
        <div style="text-align:center">
          <div style="font-size:18px;font-weight:600;margin-bottom:8px;">正在启动 基阳桥接器...</div>
          <div style="font-size:12px;color:#8b9bb0;">Initializing IC-7300MK2 / IC-705 Engine</div>
        </div></body></html>
        """
        webView.loadHTMLString(loadingHTML, baseURL: nil)

        window.contentView = webView
        window.makeKeyAndOrderFront(nil)
        NSApp.activate(ignoringOtherApps: true)
    }

    private func setupMainMenu() {
        let mainMenu = NSMenu()

        // App Menu
        let appItem = NSMenuItem()
        mainMenu.addItem(appItem)
        let appMenu = NSMenu()
        appMenu.addItem(withTitle: "关于 基阳桥接器", action: #selector(NSApplication.orderFrontStandardAboutPanel(_:)), keyEquivalent: "")
        appMenu.addItem(NSMenuItem.separator())
        appMenu.addItem(withTitle: "重新加载界面", action: #selector(reloadPage), keyEquivalent: "r")
        appMenu.addItem(withTitle: "打开配置文件夹", action: #selector(openConfigFolder), keyEquivalent: ",")
        appMenu.addItem(NSMenuItem.separator())
        appMenu.addItem(withTitle: "隐藏窗口", action: #selector(NSApplication.hide(_:)), keyEquivalent: "h")
        appMenu.addItem(withTitle: "退出 基阳桥接器", action: #selector(quitApp), keyEquivalent: "q")
        appItem.submenu = appMenu

        // Edit Menu (enables Cmd+C/V/X/A inside WKWebView)
        let editItem = NSMenuItem()
        mainMenu.addItem(editItem)
        let editMenu = NSMenu(title: "编辑")
        editMenu.addItem(withTitle: "撤销", action: Selector(("undo:")), keyEquivalent: "z")
        editMenu.addItem(withTitle: "重做", action: Selector(("redo:")), keyEquivalent: "Z")
        editMenu.addItem(NSMenuItem.separator())
        editMenu.addItem(withTitle: "剪切", action: #selector(NSText.cut(_:)), keyEquivalent: "x")
        editMenu.addItem(withTitle: "拷贝", action: #selector(NSText.copy(_:)), keyEquivalent: "c")
        editMenu.addItem(withTitle: "粘贴", action: #selector(NSText.paste(_:)), keyEquivalent: "v")
        editMenu.addItem(withTitle: "全选", action: #selector(NSText.selectAll(_:)), keyEquivalent: "a")
        editItem.submenu = editMenu

        // Window Menu
        let winItem = NSMenuItem()
        mainMenu.addItem(winItem)
        let winMenu = NSMenu(title: "窗口")
        winMenu.addItem(withTitle: "最小化", action: #selector(NSWindow.performMiniaturize(_:)), keyEquivalent: "m")
        winMenu.addItem(withTitle: "显示主窗口", action: #selector(showMainWindow), keyEquivalent: "")
        winItem.submenu = winMenu

        NSApp.mainMenu = mainMenu
    }

    private func setupStatusItem() {
        let item = NSStatusBar.system.statusItem(withLength: NSStatusItem.variableLength)
        if let btn = item.button {
            if let img = NSImage(systemSymbolName: "antenna.radiowaves.left.and.right", accessibilityDescription: "ICOM TCI") {
                img.isTemplate = true
                btn.image = img
            } else {
                btn.title = "TCI"
            }
            btn.toolTip = "基阳桥接器 (IC-7300MK2 / IC-705)"
        }

        let menu = NSMenu()
        menu.addItem(withTitle: "显示主窗口", action: #selector(showMainWindow), keyEquivalent: "")
        menu.addItem(withTitle: "紧急释放全部 PTT", action: #selector(emergencyPTTOff), keyEquivalent: "")
        menu.addItem(NSMenuItem.separator())
        menu.addItem(withTitle: "打开配置文件夹", action: #selector(openConfigFolder), keyEquivalent: "")
        menu.addItem(withTitle: "重新加载界面", action: #selector(reloadPage), keyEquivalent: "")
        menu.addItem(NSMenuItem.separator())
        menu.addItem(withTitle: "退出 基阳桥接器", action: #selector(quitApp), keyEquivalent: "")
        item.menu = menu
        statusItem = item
    }

    private func startCoreBackend() {
        guard let resDir = Bundle.main.resourcePath else {
            showStartupError("无法定位应用资源目录")
            return
        }
        let corePath = (resDir as NSString).appendingPathComponent("icom-tci-bridge-core")
        guard FileManager.default.isExecutableFile(atPath: corePath) else {
            showStartupError("未找到核心引擎: \(corePath)")
            return
        }

        let proc = Process()
        proc.executableURL = URL(fileURLWithPath: corePath)
        proc.arguments = ["-web", "127.0.0.1:0", "-print-addr"]

        let pipe = Pipe()
        proc.standardOutput = pipe
        proc.standardError = pipe
        stdoutPipe = pipe

        pipe.fileHandleForReading.readabilityHandler = { [weak self] handle in
            let data = handle.availableData
            if data.isEmpty { return }
            DispatchQueue.main.async {
                self?.handleCoreOutput(data)
            }
        }

        proc.terminationHandler = { [weak self] p in
            DispatchQueue.main.async {
                guard let self else { return }
                if !self.isQuitting && self.webBaseURL == nil {
                    self.showStartupError("后台服务意外退出 (code=\(p.terminationStatus))")
                }
            }
        }

        do {
            try proc.run()
            coreProcess = proc
        } catch {
            showStartupError("启动后台服务失败: \(error.localizedDescription)")
        }
    }

    private func handleCoreOutput(_ data: Data) {
        stdoutBuffer.append(data)
        guard webBaseURL == nil, let text = String(data: stdoutBuffer, encoding: .utf8) else {
            return
        }
        for line in text.split(separator: "\n") {
            let trimmed = line.trimmingCharacters(in: .whitespacesAndNewlines)
            if trimmed.hasPrefix("WEB_ADDR=") {
                let addr = String(trimmed.dropFirst("WEB_ADDR=".count))
                if let url = URL(string: "http://\(addr)/") {
                    webBaseURL = url
                    waitForHealthAndLoad(baseURL: url, attempts: 30)
                }
                break
            }
        }
    }

    private func waitForHealthAndLoad(baseURL: URL, attempts: Int) {
        let healthURL = baseURL.appendingPathComponent("api/health")
        URLSession.shared.dataTask(with: healthURL) { [weak self] _, response, _ in
            DispatchQueue.main.async {
                guard let self else { return }
                if let http = response as? HTTPURLResponse, http.statusCode == 200 {
                    self.webView.load(URLRequest(url: baseURL))
                } else if attempts > 0 {
                    DispatchQueue.main.asyncAfter(deadline: .now() + 0.15) {
                        self.waitForHealthAndLoad(baseURL: baseURL, attempts: attempts - 1)
                    }
                } else {
                    self.webView.load(URLRequest(url: baseURL))
                }
            }
        }.resume()
    }

    private func stopCoreBackend() {
        stdoutPipe?.fileHandleForReading.readabilityHandler = nil
        guard let proc = coreProcess, proc.isRunning else { return }
        proc.terminate()
        let deadline = Date().addingTimeInterval(2.0)
        while proc.isRunning && Date() < deadline {
            Thread.sleep(forTimeInterval: 0.05)
        }
        if proc.isRunning {
            kill(proc.processIdentifier, SIGKILL)
        }
    }

    private func showStartupError(_ msg: String) {
        let html = """
        <!DOCTYPE html><html><body style="margin:0;background:#0b0f16;color:#fca5a5;
        font-family:-apple-system,sans-serif;display:flex;align-items:center;justify-content:center;height:100vh;">
        <div style="text-align:center;max-width:520px;padding:20px;">
          <h3>启动失败</h3><p style="font-size:13px;">\(msg)</p>
        </div></body></html>
        """
        webView.loadHTMLString(html, baseURL: nil)
    }

    @objc private func showMainWindow() {
        window.makeKeyAndOrderFront(nil)
        NSApp.activate(ignoringOtherApps: true)
    }

    @objc private func reloadPage() {
        if let url = webBaseURL {
            webView.load(URLRequest(url: url))
        }
    }

    @objc private func emergencyPTTOff() {
        guard let url = webBaseURL?.appendingPathComponent("api/ptt-off-all") else { return }
        var req = URLRequest(url: url)
        req.httpMethod = "POST"
        URLSession.shared.dataTask(with: req).resume()
    }

    @objc private func openConfigFolder() {
        if let appSupport = FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask).first {
            let dir = appSupport.appendingPathComponent("ICOM-TCI-Bridge")
            try? FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
            NSWorkspace.shared.open(dir)
        }
    }

    @objc private func quitApp() {
        isQuitting = true
        NSApp.terminate(nil)
    }

    // MARK: - WKUIDelegate (alert / confirm / prompt)

    func webView(_ webView: WKWebView, runJavaScriptAlertPanelWithMessage message: String, initiatedByFrame frame: WKFrameInfo, completionHandler: @escaping @MainActor @Sendable () -> Void) {
        let alert = NSAlert()
        alert.messageText = "提示"
        alert.informativeText = message
        alert.addButton(withTitle: "确定")
        alert.runModal()
        completionHandler()
    }

    func webView(_ webView: WKWebView, runJavaScriptConfirmPanelWithMessage message: String, initiatedByFrame frame: WKFrameInfo, completionHandler: @escaping @MainActor @Sendable (Bool) -> Void) {
        let alert = NSAlert()
        alert.messageText = "确认"
        alert.informativeText = message
        alert.addButton(withTitle: "确定")
        alert.addButton(withTitle: "取消")
        completionHandler(alert.runModal() == .alertFirstButtonReturn)
    }

    func webView(_ webView: WKWebView, runJavaScriptTextInputPanelWithPrompt prompt: String, defaultText: String?, initiatedByFrame frame: WKFrameInfo, completionHandler: @escaping @MainActor @Sendable (String?) -> Void) {
        let alert = NSAlert()
        alert.messageText = prompt
        let input = NSTextField(frame: NSRect(x: 0, y: 0, width: 280, height: 24))
        input.stringValue = defaultText ?? ""
        alert.accessoryView = input
        alert.addButton(withTitle: "确定")
        alert.addButton(withTitle: "取消")
        alert.window.initialFirstResponder = input
        if alert.runModal() == .alertFirstButtonReturn {
            completionHandler(input.stringValue)
        } else {
            completionHandler(nil)
        }
    }
}
