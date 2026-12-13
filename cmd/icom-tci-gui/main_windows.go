//go:build windows

package main

import (
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"icom-tci-bridge/internal/bridge"
	"icom-tci-bridge/internal/config"
	"icom-tci-bridge/internal/web"
)

//go:embed app.ico
var appIconICO []byte

func main() {
	cfgFlag := flag.String("config", "", "Path to JSON configuration file")
	webFlag := flag.String("web", "127.0.0.1:0", "Web UI listen address")
	noOpen := flag.Bool("no-open", false, "Do not open desktop window automatically on startup")
	flag.Parse()

	cfgPath := *cfgFlag
	if cfgPath == "" {
		var err error
		cfgPath, err = config.DefaultConfigPath()
		if err != nil {
			showErrorBox("基阳桥接器 启动失败", fmt.Sprintf("无法解析配置文件路径:\n%v", err))
			os.Exit(1)
		}
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			cfg = config.DefaultConfig()
			if saveErr := config.Save(cfgPath, cfg); saveErr != nil {
				showErrorBox("基阳桥接器 启动失败", fmt.Sprintf("无法创建默认配置 %s:\n%v", cfgPath, saveErr))
				os.Exit(1)
			}
		} else {
			showErrorBox("基阳桥接器 配置错误", fmt.Sprintf("加载配置 %s 失败:\n%v", cfgPath, err))
			os.Exit(1)
		}
	}

	listenAddr := *webFlag
	if listenAddr == "" {
		listenAddr = "127.0.0.1:0"
	}

	mgr := bridge.NewManager(cfg, cfgPath)
	mgr.StartAll()

	webSrv := web.NewServer(listenAddr, mgr)
	if err := webSrv.Start(); err != nil {
		mgr.StopAll()
		showErrorBox("基阳桥接器 启动失败", fmt.Sprintf("本地界面端口绑定失败:\n%v", err))
		os.Exit(1)
	}

	baseURL := fmt.Sprintf("http://%s/", webSrv.Addr())
	cfgDir := config.ConfigDir(cfgPath)
	profileDir := filepath.Join(cfgDir, "WebViewProfile")

	if !*noOpen {
		go openDesktopWindow(baseURL, profileDir)
	}

	runTray(appIconICO, trayCallbacks{
		onOpenWindow: func() {
			go openDesktopWindow(baseURL, profileDir)
		},
		onOpenBrowser: func() {
			go openInBrowser(baseURL)
		},
		onOpenConfigDir: func() {
			go openFolder(cfgDir)
		},
		onEmergencyPTTOff: func() {
			mgr.ReleaseAllPTT()
		},
	})

	webSrv.Close()
	mgr.StopAll()
}
