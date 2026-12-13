package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"icom-tci-bridge/internal/bridge"
	"icom-tci-bridge/internal/config"
	"icom-tci-bridge/internal/web"
)

func main() {
	cfgFlag := flag.String("config", "", "Path to JSON configuration file (defaults to user app config dir)")
	webAddr := flag.String("web", "", "Override Web UI listen address (e.g. 127.0.0.1:8080 or 127.0.0.1:0)")
	printAddr := flag.Bool("print-addr", false, "Print bound WEB_ADDR=<host:port> line on startup for desktop host integration")
	flag.Parse()

	cfgPath := *cfgFlag
	if cfgPath == "" {
		var err error
		cfgPath, err = config.DefaultConfigPath()
		if err != nil {
			log.Fatalf("Failed to resolve default config path: %v", err)
		}
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			cfg = config.DefaultConfig()
			if saveErr := config.Save(cfgPath, cfg); saveErr != nil {
				log.Fatalf("Failed to create default config %s: %v", cfgPath, saveErr)
			}
			log.Printf("Created default configuration at %s", cfgPath)
		} else {
			log.Fatalf("Failed to load config %s: %v", cfgPath, err)
		}
	}

	if *webAddr != "" {
		cfg.WebListen = *webAddr
	}

	mgr := bridge.NewManager(cfg, cfgPath)
	mgr.StartAll()

	webSrv := web.NewServer(cfg.WebListen, mgr)
	if err := webSrv.Start(); err != nil {
		mgr.StopAll()
		log.Fatalf("Failed to start Web UI on %s: %v", cfg.WebListen, err)
	}

	boundAddr := webSrv.Addr()
	if *printAddr {
		fmt.Printf("WEB_ADDR=%s\n", boundAddr)
		_ = os.Stdout.Sync()
	}

	fmt.Printf("ICOM-to-TCI Bridge running.\n")
	fmt.Printf("Web Console: http://%s\n", boundAddr)
	fmt.Printf("Config File: %s\n", cfgPath)
	for _, r := range cfg.Rigs {
		state := "disabled"
		if r.Enabled {
			state = fmt.Sprintf("TCI ws://%s -> %s:%d (CI-V %s)", r.TCIListen, r.IcomHost, r.IcomPort, r.CIVAddress)
		}
		fmt.Printf("  - [%s] %s: %s\n", r.ID, r.Name, state)
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh

	fmt.Println("\nShutting down cleanly (releasing PTT & closing radio sessions)...")
	webSrv.Close()
	mgr.StopAll()
}
