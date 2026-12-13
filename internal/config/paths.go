package config

import (
	"os"
	"path/filepath"
)

const AppDirName = "ICOM-TCI-Bridge"

// DefaultConfigPath resolves the configuration file path for desktop and CLI runs:
// 1. Portable mode: if "config.json" exists next to the executable, use it.
// 2. Otherwise use os.UserConfigDir()/ICOM-TCI-Bridge/config.json, creating the folder if needed.
func DefaultConfigPath() (string, error) {
	if exe, err := os.Executable(); err == nil {
		portable := filepath.Join(filepath.Dir(exe), "config.json")
		if info, statErr := os.Stat(portable); statErr == nil && !info.IsDir() {
			return portable, nil
		}
	}

	userDir, err := os.UserConfigDir()
	if err != nil {
		return "config.json", nil
	}
	appDir := filepath.Join(userDir, AppDirName)
	if mkErr := os.MkdirAll(appDir, 0755); mkErr != nil {
		return "", mkErr
	}
	return filepath.Join(appDir, "config.json"), nil
}

// ConfigDir returns the directory containing cfgPath.
func ConfigDir(cfgPath string) string {
	if cfgPath == "" {
		if p, err := DefaultConfigPath(); err == nil {
			return filepath.Dir(p)
		}
		return "."
	}
	abs, err := filepath.Abs(cfgPath)
	if err == nil {
		return filepath.Dir(abs)
	}
	return filepath.Dir(cfgPath)
}
