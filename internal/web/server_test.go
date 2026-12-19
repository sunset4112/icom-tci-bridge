package web

import (
	"bytes"
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"

	"icom-tci-bridge/internal/bridge"
	"icom-tci-bridge/internal/config"
)

func TestWebAPIEndpoints(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	cfg := config.DefaultConfig()
	cfg.WebListen = "127.0.0.1:0"
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}

	mgr := bridge.NewManager(cfg, cfgPath)
	mgr.StartAll()
	defer mgr.StopAll()

	srv := NewServer("127.0.0.1:0", mgr)
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer srv.Close()

	base := "http://" + srv.Addr()

	// /api/health
	res, err := http.Get(base + "/api/health")
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("health failed: err=%v res=%v", err, res)
	}
	_ = res.Body.Close()

	// /api/app
	res, err = http.Get(base + "/api/app")
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("app failed: err=%v", err)
	}
	var appInfo map[string]any
	_ = json.NewDecoder(res.Body).Decode(&appInfo)
	_ = res.Body.Close()
	if appInfo["config_path"] != cfgPath {
		t.Fatalf("unexpected config_path: %v", appInfo["config_path"])
	}

	// /api/status
	res, err = http.Get(base + "/api/status")
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("status failed: err=%v", err)
	}
	var st struct {
		Rigs []bridge.RigStatus `json:"rigs"`
	}
	_ = json.NewDecoder(res.Body).Decode(&st)
	_ = res.Body.Close()
	if len(st.Rigs) != 2 {
		t.Fatalf("expected 2 rigs, got %d", len(st.Rigs))
	}

	// /api/rigs/ic7300mk2/gains
	body := bytes.NewBufferString(`{"rx_gain":1.5,"tx_gain":0.8}`)
	res, err = http.Post(base+"/api/rigs/ic7300mk2/gains", "application/json", body)
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("gains failed: err=%v res=%v", err, res)
	}
	_ = res.Body.Close()

	updated, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if updated.Rigs[0].RXGain != 1.5 || updated.Rigs[0].TXGain != 0.8 {
		t.Fatalf("gains not persisted: %+v", updated.Rigs[0])
	}

	// /api/ptt-off-all
	res, err = http.Post(base+"/api/ptt-off-all", "application/json", nil)
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("ptt-off-all failed: err=%v res=%v", err, res)
	}
	_ = res.Body.Close()

	// /api/rigs/ic7300mk2/reconnect (disabled by default -> 400)
	res, err = http.Post(base+"/api/rigs/ic7300mk2/reconnect", "application/json", nil)
	if err != nil || res.StatusCode != 400 {
		t.Fatalf("expected 400 for disabled rig reconnect, got err=%v res=%v", err, res)
	}
	_ = res.Body.Close()

	// /api/rigs/nonexistent/reconnect (missing rig -> 400)
	res, err = http.Post(base+"/api/rigs/nonexistent/reconnect", "application/json", nil)
	if err != nil || res.StatusCode != 400 {
		t.Fatalf("expected 400 for missing rig reconnect, got err=%v res=%v", err, res)
	}
	_ = res.Body.Close()

	// Add a new enabled rig via POST /api/rigs, test reconnect (200), then DELETE /api/rigs/test-rig
	addBody := bytes.NewBufferString(`{
		"id": "test-rig",
		"name": "Test Rig",
		"model": "IC-705",
		"enabled": true,
		"icom_host": "127.0.0.1",
		"icom_port": 59999,
		"civ_address": "0xA4",
		"audio_sample_rate": 16000,
		"tci_listen": "127.0.0.1:0"
	}`)
	res, err = http.Post(base+"/api/rigs", "application/json", addBody)
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("add rig failed: err=%v res=%v", err, res)
	}
	_ = res.Body.Close()

	// /api/rigs/test-rig/reconnect (enabled rig -> 200)
	res, err = http.Post(base+"/api/rigs/test-rig/reconnect", "application/json", nil)
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("expected 200 for enabled rig reconnect, got err=%v res=%v", err, res)
	}
	_ = res.Body.Close()

	afterAdd, err := config.Load(cfgPath)
	if err != nil || len(afterAdd.Rigs) != 3 {
		t.Fatalf("expected 3 rigs after add, got %d (err=%v)", len(afterAdd.Rigs), err)
	}

	delReq, _ := http.NewRequest(http.MethodDelete, base+"/api/rigs/test-rig", nil)
	res, err = http.DefaultClient.Do(delReq)
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("delete rig failed: err=%v res=%v", err, res)
	}
	_ = res.Body.Close()

	afterDel, err := config.Load(cfgPath)
	if err != nil || len(afterDel.Rigs) != 2 {
		t.Fatalf("expected 2 rigs after delete, got %d (err=%v)", len(afterDel.Rigs), err)
	}

	// /api/clipboard method & payload validation (without mutating host clipboard)
	res, err = http.Get(base + "/api/clipboard")
	if err != nil || res.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 for GET /api/clipboard, got err=%v res=%v", err, res)
	}
	_ = res.Body.Close()

	res, err = http.Post(base+"/api/clipboard", "application/json", bytes.NewBufferString(`{invalid`))
	if err != nil || res.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid JSON /api/clipboard, got err=%v res=%v", err, res)
	}
	_ = res.Body.Close()

	u16 := encodeUTF16LEWithBOM("基阳A")
	if len(u16) != 2+3*2 || u16[0] != 0xFF || u16[1] != 0xFE {
		t.Fatalf("unexpected UTF-16LE BOM encoding: %x", u16)
	}
}
