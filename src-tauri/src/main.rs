#![cfg_attr(not(debug_assertions), windows_subsystem = "windows")]

use std::io::{BufRead, BufReader, Read, Write};
use std::net::{SocketAddr, TcpStream};
use std::path::PathBuf;
use std::process::{Child, Command, Stdio};
use std::sync::Mutex;
use std::time::{Duration, Instant};

use tauri::menu::{Menu, MenuItem, PredefinedMenuItem};
use tauri::tray::{MouseButton, MouseButtonState, TrayIconBuilder, TrayIconEvent};
use tauri::{AppHandle, Manager, RunEvent, WindowEvent};

struct CoreState {
    child: Mutex<Option<Child>>,
    web_addr: Mutex<Option<String>>,
}

impl CoreState {
    fn new() -> Self {
        Self {
            child: Mutex::new(None),
            web_addr: Mutex::new(None),
        }
    }
}

#[cfg(target_os = "windows")]
const EMBEDDED_WIN_CORE: &[u8] = include_bytes!("../embedded/icom-tci-bridge-core.exe");

fn find_sidecar_path() -> Option<PathBuf> {
    let exe = std::env::current_exe().ok()?;
    let exe_dir = exe.parent()?;

    #[cfg(target_os = "macos")]
    {
        let res_bin = exe_dir.join("../Resources/icom-tci-bridge-core");
        if res_bin.is_file() {
            return Some(res_bin);
        }
        let sibling = exe_dir.join("icom-tci-bridge-core");
        if sibling.is_file() {
            return Some(sibling);
        }
    }

    #[cfg(target_os = "windows")]
    {
        let sibling = exe_dir.join("icom-tci-bridge-core.exe");
        if sibling.is_file() {
            return Some(sibling);
        }
        return extract_embedded_win_core();
    }

    #[cfg(not(any(target_os = "macos", target_os = "windows")))]
    {
        let sibling = exe_dir.join("icom-tci-bridge-core");
        if sibling.is_file() {
            return Some(sibling);
        }
    }

    None
}

#[cfg(target_os = "windows")]
fn extract_embedded_win_core() -> Option<PathBuf> {
    let base_dir = std::env::var_os("LOCALAPPDATA")
        .map(PathBuf::from)
        .map(|p| p.join("ICOM-TCI-Bridge").join("bin"))
        .unwrap_or_else(|| std::env::temp_dir().join("ICOM-TCI-Bridge"));

    let _ = std::fs::create_dir_all(&base_dir);
    let primary = base_dir.join(format!("icom-tci-bridge-core-v{}.exe", env!("CARGO_PKG_VERSION")));
    if let Ok(meta) = std::fs::metadata(&primary) {
        if meta.len() == EMBEDDED_WIN_CORE.len() as u64 {
            return Some(primary);
        }
    }
    if std::fs::write(&primary, EMBEDDED_WIN_CORE).is_ok() {
        return Some(primary);
    }

    let fallback = std::env::temp_dir().join(format!(
        "icom-tci-bridge-core-{}.exe",
        std::process::id()
    ));
    if std::fs::write(&fallback, EMBEDDED_WIN_CORE).is_ok() {
        return Some(fallback);
    }
    None
}

fn http_get_ok(addr: &str, path: &str) -> bool {
    let Ok(sock_addr) = addr.parse::<SocketAddr>() else {
        return false;
    };
    let Ok(mut stream) = TcpStream::connect_timeout(&sock_addr, Duration::from_millis(250)) else {
        return false;
    };
    let _ = stream.set_read_timeout(Some(Duration::from_millis(400)));
    let req = format!("GET {} HTTP/1.1\r\nHost: {}\r\nConnection: close\r\n\r\n", path, addr);
    if stream.write_all(req.as_bytes()).is_err() {
        return false;
    }
    let mut buf = [0u8; 64];
    match stream.read(&mut buf) {
        Ok(n) if n > 0 => {
            let head = String::from_utf8_lossy(&buf[..n]);
            head.starts_with("HTTP/1.1 200") || head.starts_with("HTTP/1.0 200")
        }
        _ => false,
    }
}

fn http_post(addr: &str, path: &str) {
    let Ok(sock_addr) = addr.parse::<SocketAddr>() else {
        return;
    };
    let Ok(mut stream) = TcpStream::connect_timeout(&sock_addr, Duration::from_millis(400)) else {
        return;
    };
    let _ = stream.set_read_timeout(Some(Duration::from_millis(400)));
    let req = format!(
        "POST {} HTTP/1.1\r\nHost: {}\r\nContent-Length: 0\r\nConnection: close\r\n\r\n",
        path, addr
    );
    let _ = stream.write_all(req.as_bytes());
    let mut discard = [0u8; 64];
    let _ = stream.read(&mut discard);
}

fn start_core(app: &AppHandle) {
    let Some(sidecar) = find_sidecar_path() else {
        show_error_page(app, "未找到后台引擎 icom-tci-bridge-core");
        return;
    };

    let mut cmd = Command::new(&sidecar);
    let mut args: Vec<String> = Vec::new();
    if let Ok(exe) = std::env::current_exe() {
        if let Some(exe_dir) = exe.parent() {
            let portable_cfg = exe_dir.join("config.json");
            if portable_cfg.is_file() {
                args.push("-config".to_string());
                args.push(portable_cfg.to_string_lossy().into_owned());
            }
        }
    }
    args.extend([
        "-web".to_string(),
        "127.0.0.1:0".to_string(),
        "-print-addr".to_string(),
    ]);
    cmd.args(&args)
        .stdout(Stdio::piped())
        .stderr(Stdio::null());

    #[cfg(target_os = "windows")]
    {
        use std::os::windows::process::CommandExt;
        const CREATE_NO_WINDOW: u32 = 0x08000000;
        cmd.creation_flags(CREATE_NO_WINDOW);
    }

    let mut child = match cmd.spawn() {
        Ok(c) => c,
        Err(e) => {
            show_error_page(app, &format!("启动后台引擎失败: {}", e));
            return;
        }
    };

    let stdout = child.stdout.take();
    {
        let state = app.state::<CoreState>();
        if let Ok(mut guard) = state.child.lock() {
            *guard = Some(child);
        };
    }

    let handle = app.clone();
    std::thread::spawn(move || {
        let Some(out) = stdout else {
            return;
        };
        let reader = BufReader::new(out);
        let mut found_addr: Option<String> = None;
        for line in reader.lines().map_while(Result::ok) {
            let trimmed = line.trim();
            if let Some(addr) = trimmed.strip_prefix("WEB_ADDR=") {
                found_addr = Some(addr.to_string());
                break;
            }
        }

        let Some(addr) = found_addr else {
            show_error_page(&handle, "后台引擎未输出监听端口 WEB_ADDR");
            return;
        };

        {
            let state = handle.state::<CoreState>();
            if let Ok(mut guard) = state.web_addr.lock() {
                *guard = Some(addr.clone());
            };
        }

        for _ in 0..30 {
            if http_get_ok(&addr, "/api/health") {
                break;
            }
            std::thread::sleep(Duration::from_millis(100));
        }

        if let Some(win) = handle.get_webview_window("main") {
            if let Ok(url) = tauri::Url::parse(&format!("http://{}/", addr)) {
                let _ = win.navigate(url);
            }
        }
    });
}

fn stop_core(app: &AppHandle) {
    let state = app.state::<CoreState>();
    let addr_opt = state.web_addr.lock().ok().and_then(|g| g.clone());
    if let Some(addr) = addr_opt {
        http_post(&addr, "/api/ptt-off-all");
    }

    let child_opt = state.child.lock().ok().and_then(|mut g| g.take());
    let Some(mut child) = child_opt else {
        return;
    };

    #[cfg(unix)]
    {
        let pid = child.id().to_string();
        let _ = Command::new("kill").args(["-TERM", &pid]).status();
        let deadline = Instant::now() + Duration::from_millis(1500);
        while Instant::now() < deadline {
            if let Ok(Some(_)) = child.try_wait() {
                return;
            }
            std::thread::sleep(Duration::from_millis(50));
        }
    }

    let _ = child.kill();
    let _ = child.wait();
}

fn show_error_page(app: &AppHandle, msg: &str) {
    if let Some(win) = app.get_webview_window("main") {
        let escaped = msg.replace('\'', "\\'").replace('\n', " ");
        let js = format!(
            "document.body.innerHTML='<div style=\"padding:24px;text-align:center;color:#fca5a5\"><h3>启动失败</h3><p>{}</p></div>';",
            escaped
        );
        let _ = win.eval(&js);
    }
}

fn show_main_window(app: &AppHandle) {
    if let Some(win) = app.get_webview_window("main") {
        let _ = win.unminimize();
        let _ = win.show();
        let _ = win.set_focus();
    }
}

fn reload_main_window(app: &AppHandle) {
    let state = app.state::<CoreState>();
    let addr_opt = state.web_addr.lock().ok().and_then(|g| g.clone());
    if let (Some(win), Some(addr)) = (app.get_webview_window("main"), addr_opt) {
        if let Ok(url) = tauri::Url::parse(&format!("http://{}/", addr)) {
            let _ = win.navigate(url);
        }
    }
}

fn open_config_dir() {
    if let Ok(exe) = std::env::current_exe() {
        if let Some(dir) = exe.parent() {
            if dir.join("config.json").is_file() {
                open_folder_path(dir);
                return;
            }
        }
    }

    #[cfg(target_os = "macos")]
    {
        if let Ok(home) = std::env::var("HOME") {
            let dir = PathBuf::from(home).join("Library/Application Support/ICOM-TCI-Bridge");
            let _ = std::fs::create_dir_all(&dir);
            open_folder_path(&dir);
        }
    }

    #[cfg(target_os = "windows")]
    {
        if let Ok(appdata) = std::env::var("APPDATA") {
            let dir = PathBuf::from(appdata).join("ICOM-TCI-Bridge");
            let _ = std::fs::create_dir_all(&dir);
            open_folder_path(&dir);
        }
    }
}

fn open_folder_path(dir: &std::path::Path) {
    #[cfg(target_os = "macos")]
    {
        let _ = Command::new("open").arg(dir).spawn();
    }
    #[cfg(target_os = "windows")]
    {
        let _ = Command::new("explorer").arg(dir).spawn();
    }
    #[cfg(not(any(target_os = "macos", target_os = "windows")))]
    {
        let _ = Command::new("xdg-open").arg(dir).spawn();
    }
}

fn setup_tray(app: &AppHandle) -> tauri::Result<()> {
    let show_item = MenuItem::with_id(app, "show", "显示主窗口", true, None::<&str>)?;
    let ptt_item = MenuItem::with_id(app, "ptt_off", "紧急释放全部 PTT", true, None::<&str>)?;
    let sep1 = PredefinedMenuItem::separator(app)?;
    let cfg_item = MenuItem::with_id(app, "open_cfg", "打开配置目录", true, None::<&str>)?;
    let reload_item = MenuItem::with_id(app, "reload", "重新加载界面", true, None::<&str>)?;
    let sep2 = PredefinedMenuItem::separator(app)?;
    let quit_item = MenuItem::with_id(app, "quit", "退出 基阳桥接器", true, None::<&str>)?;

    let menu = Menu::with_items(
        app,
        &[
            &show_item,
            &ptt_item,
            &sep1,
            &cfg_item,
            &reload_item,
            &sep2,
            &quit_item,
        ],
    )?;

    let mut builder = TrayIconBuilder::new()
        .menu(&menu)
        .tooltip("基阳桥接器 (IC-7300MK2 / IC-705 / IC-9700)")
        .show_menu_on_left_click(false)
        .on_menu_event(|app, event| match event.id.as_ref() {
            "show" => show_main_window(app),
            "ptt_off" => {
                let state = app.state::<CoreState>();
                let addr_opt = state.web_addr.lock().ok().and_then(|g| g.clone());
                if let Some(addr) = addr_opt {
                    http_post(&addr, "/api/ptt-off-all");
                }
            }
            "open_cfg" => open_config_dir(),
            "reload" => reload_main_window(app),
            "quit" => {
                stop_core(app);
                app.exit(0);
            }
            _ => {}
        })
        .on_tray_icon_event(|tray, event| {
            if let TrayIconEvent::Click {
                button: MouseButton::Left,
                button_state: MouseButtonState::Up,
                ..
            } = event
            {
                show_main_window(tray.app_handle());
            }
        });

    if let Some(icon) = app.default_window_icon() {
        builder = builder.icon(icon.clone());
    }

    builder.build(app)?;
    Ok(())
}

fn main() {
    let app = tauri::Builder::default()
        .manage(CoreState::new())
        .setup(|app| {
            let handle = app.handle().clone();
            setup_tray(&handle)?;
            start_core(&handle);
            Ok(())
        })
        .on_window_event(|window, event| {
            if let WindowEvent::CloseRequested { api, .. } = event {
                api.prevent_close();
                let _ = window.hide();
            }
        })
        .build(tauri::generate_context!())
        .expect("failed to build 基阳桥接器 Tauri application");

    app.run(|app_handle, event| match event {
        #[cfg(target_os = "macos")]
        RunEvent::Reopen { .. } => {
            show_main_window(app_handle);
        }
        RunEvent::Exit => {
            stop_core(app_handle);
        }
        _ => {}
    });
}
