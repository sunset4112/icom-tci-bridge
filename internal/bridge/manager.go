package bridge

import (
	"fmt"
	"sync"

	"icom-tci-bridge/internal/config"
)

// Manager orchestrates multiple RigBridge instances (e.g., IC-7300MK2 and IC-705 simultaneously).
type Manager struct {
	mu      sync.RWMutex
	cfgPath string
	cfg     config.Config
	bridges map[string]*RigBridge
}

// NewManager creates a Manager for the given config and optional config file path for persistence.
func NewManager(cfg config.Config, cfgPath string) *Manager {
	_ = cfg.Validate()
	return &Manager{
		cfgPath: cfgPath,
		cfg:     cfg,
		bridges: make(map[string]*RigBridge),
	}
}

// StartAll initializes and starts all configured rigs.
func (m *Manager) StartAll() {
	m.mu.Lock()
	rigs := make([]config.RigConfig, len(m.cfg.Rigs))
	copy(rigs, m.cfg.Rigs)
	m.mu.Unlock()

	for _, rc := range rigs {
		b := NewRigBridge(rc)
		_ = b.Start()
		m.mu.Lock()
		m.bridges[rc.ID] = b
		m.mu.Unlock()
	}
}

// StopAll cleanly shuts down every active RigBridge.
func (m *Manager) StopAll() {
	m.mu.Lock()
	list := make([]*RigBridge, 0, len(m.bridges))
	for _, b := range m.bridges {
		list = append(list, b)
	}
	m.bridges = make(map[string]*RigBridge)
	m.mu.Unlock()

	for _, b := range list {
		b.Stop()
	}
}

// Config returns a copy of the current configuration.
func (m *Manager) Config() config.Config {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := m.cfg
	out.Rigs = append([]config.RigConfig(nil), m.cfg.Rigs...)
	return out
}

// Statuses returns live telemetry snapshots ordered by configuration order.
func (m *Manager) Statuses() []RigStatus {
	m.mu.RLock()
	order := make([]string, len(m.cfg.Rigs))
	for i, r := range m.cfg.Rigs {
		order[i] = r.ID
	}
	bridges := make(map[string]*RigBridge, len(m.bridges))
	for k, v := range m.bridges {
		bridges[k] = v
	}
	m.mu.RUnlock()

	out := make([]RigStatus, 0, len(order))
	for _, id := range order {
		if b, ok := bridges[id]; ok {
			out = append(out, b.Status())
		}
	}
	return out
}

// UpsertRig adds or updates a rig configuration, restarts that rig's bridge, and persists config.json.
func (m *Manager) UpsertRig(rc config.RigConfig) error {
	rc.ApplyDefaults()
	m.mu.Lock()
	nextCfg := m.cfg
	nextCfg.Rigs = append([]config.RigConfig(nil), m.cfg.Rigs...)

	found := false
	for i := range nextCfg.Rigs {
		if nextCfg.Rigs[i].ID == rc.ID {
			nextCfg.Rigs[i] = rc
			found = true
			break
		}
	}
	if !found {
		nextCfg.Rigs = append(nextCfg.Rigs, rc)
	}
	if err := nextCfg.Validate(); err != nil {
		m.mu.Unlock()
		return err
	}

	oldBridge := m.bridges[rc.ID]
	m.cfg = nextCfg
	m.mu.Unlock()

	if oldBridge != nil {
		oldBridge.Stop()
	}

	newBridge := NewRigBridge(rc)
	if err := newBridge.Start(); err != nil {
		// Keep bridge registered so Web UI shows LastError
	}

	m.mu.Lock()
	m.bridges[rc.ID] = newBridge
	if m.cfgPath != "" {
		if err := config.Save(m.cfgPath, m.cfg); err != nil {
			m.mu.Unlock()
			return err
		}
	}
	m.mu.Unlock()
	return nil
}

// DeleteRig stops and removes a rig by ID, persisting the updated config.
func (m *Manager) DeleteRig(id string) error {
	m.mu.Lock()
	idx := -1
	for i := range m.cfg.Rigs {
		if m.cfg.Rigs[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		m.mu.Unlock()
		return fmt.Errorf("rig %q not found", id)
	}
	m.cfg.Rigs = append(m.cfg.Rigs[:idx], m.cfg.Rigs[idx+1:]...)
	old := m.bridges[id]
	delete(m.bridges, id)
	if m.cfgPath != "" {
		if err := config.Save(m.cfgPath, m.cfg); err != nil {
			m.mu.Unlock()
			return err
		}
	}
	m.mu.Unlock()

	if old != nil {
		old.Stop()
	}
	return nil
}

// ReconnectRig triggers an immediate disconnect/reconnect cycle for the given rig.
func (m *Manager) ReconnectRig(id string) error {
	m.mu.RLock()
	b := m.bridges[id]
	m.mu.RUnlock()
	if b == nil {
		return fmt.Errorf("rig %q not found", id)
	}
	return b.Reconnect()
}

// ToggleRig flips Enabled for a rig and restarts its bridge.
func (m *Manager) ToggleRig(id string) error {
	m.mu.RLock()
	var target *config.RigConfig
	for _, r := range m.cfg.Rigs {
		if r.ID == id {
			cp := r
			cp.Enabled = !cp.Enabled
			target = &cp
			break
		}
	}
	m.mu.RUnlock()
	if target == nil {
		return fmt.Errorf("rig %q not found", id)
	}
	return m.UpsertRig(*target)
}

// ReleasePTT triggers emergency PTT OFF on a specific rig.
func (m *Manager) ReleasePTT(id string) error {
	m.mu.RLock()
	b := m.bridges[id]
	m.mu.RUnlock()
	if b == nil {
		return fmt.Errorf("rig %q not found", id)
	}
	return b.ReleasePTT()
}

// ConfigPath returns the configuration file path used by this Manager.
func (m *Manager) ConfigPath() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cfgPath
}

// ReleaseAllPTT triggers emergency PTT OFF on all configured rigs.
func (m *Manager) ReleaseAllPTT() {
	m.mu.RLock()
	list := make([]*RigBridge, 0, len(m.bridges))
	for _, b := range m.bridges {
		list = append(list, b)
	}
	m.mu.RUnlock()

	for _, b := range list {
		_ = b.ReleasePTT()
	}
}

// SetRigCAT applies CAT changes (VFO A/B, mode, split, RF drive) to a running rig bridge.
func (m *Manager) SetRigCAT(id string, vfoA, vfoB *uint64, mode *string, split *bool, drive *int) error {
	m.mu.RLock()
	b := m.bridges[id]
	m.mu.RUnlock()
	if b == nil {
		return fmt.Errorf("rig %q not found", id)
	}
	if vfoA != nil {
		if err := b.SetVFO(0, *vfoA); err != nil {
			return err
		}
	}
	if vfoB != nil {
		if err := b.SetVFO(1, *vfoB); err != nil {
			return err
		}
	}
	if mode != nil {
		if err := b.SetMode(*mode); err != nil {
			return err
		}
	}
	if split != nil {
		if err := b.SetSplit(*split); err != nil {
			return err
		}
	}
	if drive != nil {
		if err := b.SetDrive(*drive); err != nil {
			return err
		}
	}
	return nil
}

// SetRigGains updates live RX/TX audio gains for a rig and persists them to config.json.
func (m *Manager) SetRigGains(id string, rxGain, txGain float64) error {
	if rxGain < 0.05 {
		rxGain = 0.05
	} else if rxGain > 5.0 {
		rxGain = 5.0
	}
	if txGain < 0.05 {
		txGain = 0.05
	} else if txGain > 5.0 {
		txGain = 5.0
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	b := m.bridges[id]
	if b == nil {
		return fmt.Errorf("rig %q not found", id)
	}
	b.SetGains(rxGain, txGain)

	for i := range m.cfg.Rigs {
		if m.cfg.Rigs[i].ID == id {
			m.cfg.Rigs[i].RXGain = rxGain
			m.cfg.Rigs[i].TXGain = txGain
			break
		}
	}
	if m.cfgPath != "" {
		return config.Save(m.cfgPath, m.cfg)
	}
	return nil
}
