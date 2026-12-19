package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
)

// ModelPreset describes transceiver-specific defaults and limits.
type ModelPreset struct {
	Model          string `json:"model"`
	DefaultCIVAddr byte   `json:"default_civ_addr"`
	VFOMinHz       uint64 `json:"vfo_min_hz"`
	VFOMaxHz       uint64 `json:"vfo_max_hz"`
	DataModNote    string `json:"data_mod_note"`
}

var modelPresets = map[string]ModelPreset{
	"IC-7300MK2": {
		Model:          "IC-7300MK2",
		DefaultCIVAddr: 0xB6,
		VFOMinHz:       30000,
		VFOMaxHz:       74800000,
		DataModNote:    "SET > Connectors > MOD Input > DATA MOD = LAN",
	},
	"IC-705": {
		Model:          "IC-705",
		DefaultCIVAddr: 0xA4,
		VFOMinHz:       30000,
		VFOMaxHz:       470000000,
		DataModNote:    "SET > Connectors > MOD Input > DATA MOD = WLAN",
	},
	"IC-9700": {
		Model:          "IC-9700",
		DefaultCIVAddr: 0xA2,
		VFOMinHz:       144000000,
		VFOMaxHz:       1300000000,
		DataModNote:    "SET > Connectors > MOD Input > DATA MOD = LAN",
	},
	"GENERIC": {
		Model:          "GENERIC",
		DefaultCIVAddr: 0x94,
		VFOMinHz:       30000,
		VFOMaxHz:       1300000000,
		DataModNote:    "SET > Connectors > MOD Input > DATA MOD = LAN/WLAN",
	},
}

// GetModelPreset returns the preset for a given radio model name, falling back to GENERIC.
func GetModelPreset(model string) ModelPreset {
	key := strings.ToUpper(strings.TrimSpace(model))
	if p, ok := modelPresets[key]; ok {
		return p
	}
	return modelPresets["GENERIC"]
}

// AllModelPresets returns all known model presets.
func AllModelPresets() []ModelPreset {
	return []ModelPreset{
		modelPresets["IC-7300MK2"],
		modelPresets["IC-705"],
		modelPresets["IC-9700"],
		modelPresets["GENERIC"],
	}
}

// RigConfig holds the configuration for a single ICOM-to-TCI bridge instance.
type RigConfig struct {
	ID              string  `json:"id"`
	Name            string  `json:"name"`
	Model           string  `json:"model"`
	Enabled         bool    `json:"enabled"`
	IcomHost        string  `json:"icom_host"`
	IcomPort        int     `json:"icom_port"`
	Username        string  `json:"username"`
	Password        string  `json:"password"`
	CIVAddress      string  `json:"civ_address"`
	AudioSampleRate int     `json:"audio_sample_rate"`
	TXBufferMs      int     `json:"tx_buffer_ms"`
	RXGain          float64 `json:"rx_gain"`
	TXGain          float64 `json:"tx_gain"`
	TCIListen       string  `json:"tci_listen"`
	MaxTXSeconds    int     `json:"max_tx_seconds"`
	PollIntervalMs  int     `json:"poll_interval_ms"`
}

// Config is the top-level application configuration.
type Config struct {
	WebListen string      `json:"web_listen"`
	Rigs      []RigConfig `json:"rigs"`
}

// DefaultConfig returns a ready-to-edit configuration with IC-7300MK2 and IC-705 rigs.
func DefaultConfig() Config {
	return Config{
		WebListen: "127.0.0.1:8080",
		Rigs: []RigConfig{
			{
				ID:              "ic7300mk2",
				Name:            "IC-7300MK2",
				Model:           "IC-7300MK2",
				Enabled:         false,
				IcomHost:        "192.168.1.100",
				IcomPort:        50001,
				Username:        "user",
				Password:        "password",
				CIVAddress:      "0xB6",
				AudioSampleRate: 48000,
				TXBufferMs:      100,
				RXGain:          1.0,
				TXGain:          1.0,
				TCIListen:       "127.0.0.1:40001",
				MaxTXSeconds:    180,
				PollIntervalMs:  500,
			},
			{
				ID:              "ic705",
				Name:            "IC-705",
				Model:           "IC-705",
				Enabled:         false,
				IcomHost:        "192.168.1.101",
				IcomPort:        50001,
				Username:        "user",
				Password:        "password",
				CIVAddress:      "0xA4",
				AudioSampleRate: 16000,
				TXBufferMs:      100,
				RXGain:          1.0,
				TXGain:          1.0,
				TCIListen:       "127.0.0.1:40002",
				MaxTXSeconds:    180,
				PollIntervalMs:  500,
			},
		},
	}
}

// ParseCIVAddress parses a hex CI-V address (e.g. "0xB6", "B6", "B6h") or "auto".
// Returns the resolved byte address (falling back to the model default) and whether auto-detect is enabled.
func ParseCIVAddress(s string, model string) (byte, bool) {
	preset := GetModelPreset(model)
	trimmed := strings.TrimSpace(strings.ToLower(s))
	if trimmed == "" || trimmed == "auto" {
		return preset.DefaultCIVAddr, true
	}
	trimmed = strings.TrimPrefix(trimmed, "0x")
	trimmed = strings.TrimSuffix(trimmed, "h")
	val, err := strconv.ParseUint(trimmed, 16, 8)
	if err != nil || val == 0 {
		return preset.DefaultCIVAddr, false
	}
	return byte(val), false
}

// ApplyDefaults fills missing optional fields on a RigConfig with sensible defaults.
func (r *RigConfig) ApplyDefaults() {
	if strings.TrimSpace(r.Model) == "" {
		r.Model = "GENERIC"
	} else {
		r.Model = strings.ToUpper(strings.TrimSpace(r.Model))
	}
	if strings.TrimSpace(r.Name) == "" {
		r.Name = r.Model
	}
	if strings.TrimSpace(r.ID) == "" {
		r.ID = strings.ToLower(strings.ReplaceAll(r.Name, " ", "-"))
	}
	if r.IcomPort <= 0 {
		r.IcomPort = 50001
	}
	if strings.TrimSpace(r.CIVAddress) == "" {
		preset := GetModelPreset(r.Model)
		r.CIVAddress = fmt.Sprintf("0x%02X", preset.DefaultCIVAddr)
	}
	if r.AudioSampleRate <= 0 {
		r.AudioSampleRate = 48000
	}
	if r.TXBufferMs <= 0 {
		r.TXBufferMs = 100
	}
	if r.RXGain <= 0 {
		r.RXGain = 1.0
	}
	if r.TXGain <= 0 {
		r.TXGain = 1.0
	}
	if r.MaxTXSeconds <= 0 {
		r.MaxTXSeconds = 180
	}
	if r.PollIntervalMs <= 0 {
		r.PollIntervalMs = 500
	}
}

// Validate checks a RigConfig for invalid values.
func (r *RigConfig) Validate() error {
	if strings.TrimSpace(r.ID) == "" {
		return errors.New("rig id cannot be empty")
	}
	if strings.ContainsRune(r.ID, '/') {
		return fmt.Errorf("rig id %q cannot contain '/'", r.ID)
	}
	if strings.TrimSpace(r.TCIListen) == "" {
		return fmt.Errorf("rig %s: tci_listen cannot be empty", r.ID)
	}
	if _, _, err := net.SplitHostPort(r.TCIListen); err != nil {
		return fmt.Errorf("rig %s: invalid tci_listen %q: %w", r.ID, r.TCIListen, err)
	}
	if r.Enabled && strings.TrimSpace(r.IcomHost) == "" {
		return fmt.Errorf("rig %s: icom_host cannot be empty when enabled", r.ID)
	}
	if r.IcomPort <= 0 || r.IcomPort > 65535 {
		return fmt.Errorf("rig %s: invalid icom_port %d", r.ID, r.IcomPort)
	}
	switch r.AudioSampleRate {
	case 8000, 12000, 16000, 24000, 48000:
	default:
		return fmt.Errorf("rig %s: unsupported audio_sample_rate %d (allowed: 8000, 12000, 16000, 24000, 48000)", r.ID, r.AudioSampleRate)
	}
	trimmedCIV := strings.TrimSpace(strings.ToLower(r.CIVAddress))
	if trimmedCIV != "" && trimmedCIV != "auto" {
		cleaned := strings.TrimSuffix(strings.TrimPrefix(trimmedCIV, "0x"), "h")
		if v, err := strconv.ParseUint(cleaned, 16, 8); err != nil || v == 0 {
			return fmt.Errorf("rig %s: invalid civ_address %q", r.ID, r.CIVAddress)
		}
	}
	return nil
}

// Validate checks the entire Config for duplicates and invalid entries.
func (c *Config) Validate() error {
	if strings.TrimSpace(c.WebListen) == "" {
		c.WebListen = "127.0.0.1:8080"
	}
	if _, _, err := net.SplitHostPort(c.WebListen); err != nil {
		return fmt.Errorf("invalid web_listen %q: %w", c.WebListen, err)
	}
	seenID := make(map[string]bool)
	seenTCI := make(map[string]bool)
	for i := range c.Rigs {
		c.Rigs[i].ApplyDefaults()
		if err := c.Rigs[i].Validate(); err != nil {
			return err
		}
		if seenID[c.Rigs[i].ID] {
			return fmt.Errorf("duplicate rig id %q", c.Rigs[i].ID)
		}
		seenID[c.Rigs[i].ID] = true
		if seenTCI[c.Rigs[i].TCIListen] {
			return fmt.Errorf("duplicate tci_listen %q", c.Rigs[i].TCIListen)
		}
		seenTCI[c.Rigs[i].TCIListen] = true
	}
	return nil
}

// Load reads and validates a Config JSON file.
func Load(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return Config{}, err
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Save writes a Config to disk formatted as indented JSON.
func Save(path string, cfg Config) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return os.WriteFile(path, data, 0644)
}
