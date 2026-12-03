package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// ConnConfig mirrors the client connection settings shared with CLI & Android.
type ConnConfig struct {
	ServerAddr            string `json:"serverAddr"`
	Room                  string `json:"room"`
	Token                 string `json:"token"`
	// DeviceID is the persisted machine identity sent with MsgHello. The server
	// uses it to hand a reconnecting device its previous slot (and virtual IP)
	// instead of keeping the half-open connection as a phantom member.
	DeviceID              string `json:"deviceId"`
	// DeviceName is the human-readable label announced to other room members.
	DeviceName            string `json:"deviceName"`
	// FixedIP asks the server for a specific virtual address (e.g. 10.9.0.10).
	// Honoured when it is free and inside the room subnet.
	FixedIP               string `json:"fixedIp"`
	AuthUser              string `json:"authUser"`
	AuthSecret            string `json:"authSecret"`
	STUNList              string `json:"stunList"`
	TLS                   bool   `json:"tls"`
	TLSServerName         string `json:"tlsServerName"`
	TLSInsecureSkipVerify bool   `json:"tlsInsecureSkipVerify"`
	PortPrediction        bool   `json:"portPrediction"`
	EnableLAN             bool   `json:"enableLAN"`
	EnableUPnP            bool   `json:"enableUPnP"`
	EnableIPv6            bool   `json:"enableIPv6"`
	Plaintext             bool   `json:"plaintext"`
	LegacyMesh            bool   `json:"legacyMesh"`
	Debug                 bool   `json:"debug"`
	AutoTunnel            bool   `json:"autoTunnel"`
	TimeoutSec            int    `json:"timeoutSec"`
	PredictionSockets     int    `json:"predictionSockets"`
	PeerPortOffset        int    `json:"peerPortOffset"`
	SymmetricSpray        int    `json:"symmetricSpray"`
	SprayIPMax            int    `json:"sprayIPMax"`
	PunchPPS              int    `json:"punchPPS"`
	EscalateAfterMs       int    `json:"escalateAfterMs"`
	Theme                 string `json:"theme"` // "system" | "light" | "dark"
}

// Profile is a named saved room configuration for one-click switching.
type Profile struct {
	ID     string     `json:"id"`
	Name   string     `json:"name"`
	Config ConnConfig `json:"config"`
}

// PersistedState is stored atomically on disk inside the user config dir.
type PersistedState struct {
	Config   ConnConfig `json:"config"`
	Profiles []Profile  `json:"profiles"`
	TargetIP string     `json:"targetIp"`
}

func DefaultConnConfig() ConnConfig {
	return ConnConfig{
		PortPrediction:    true,
		EnableLAN:         true,
		EnableUPnP:        true,
		EnableIPv6:        true,
		AutoTunnel:        true,
		TimeoutSec:        15,
		PredictionSockets: 128,
		PeerPortOffset:    20,
		SymmetricSpray:    1024,
		SprayIPMax:        64,
		PunchPPS:          1500,
		EscalateAfterMs:   2000,
		Theme:             "system",
	}
}

func NormalizeConnConfig(c ConnConfig) ConnConfig {
	def := DefaultConnConfig()
	c.ServerAddr = strings.TrimSpace(c.ServerAddr)
	c.Room = strings.TrimSpace(c.Room)
	c.Token = strings.TrimSpace(c.Token)
	c.AuthUser = strings.TrimSpace(c.AuthUser)
	c.AuthSecret = strings.TrimSpace(c.AuthSecret)
	c.STUNList = strings.TrimSpace(c.STUNList)
	c.TLSServerName = strings.TrimSpace(c.TLSServerName)
	if c.TimeoutSec <= 0 {
		c.TimeoutSec = def.TimeoutSec
	}
	if c.PredictionSockets < 0 {
		c.PredictionSockets = def.PredictionSockets
	}
	if c.PeerPortOffset <= 0 {
		c.PeerPortOffset = def.PeerPortOffset
	}
	if c.SymmetricSpray <= 0 {
		c.SymmetricSpray = def.SymmetricSpray
	}
	if c.SprayIPMax <= 0 {
		c.SprayIPMax = def.SprayIPMax
	}
	if c.PunchPPS <= 0 {
		c.PunchPPS = def.PunchPPS
	}
	if c.EscalateAfterMs <= 0 {
		c.EscalateAfterMs = def.EscalateAfterMs
	}
	switch c.Theme {
	case "light", "dark", "system":
	default:
		c.Theme = "system"
	}
	return c
}

func (c ConnConfig) IsValid() bool {
	return strings.TrimSpace(c.ServerAddr) != "" && strings.TrimSpace(c.Room) != ""
}

func ValidateConnConfig(c ConnConfig) error {
	if strings.TrimSpace(c.ServerAddr) == "" {
		return errors.New("请填写信令服务器地址（例如 1.2.3.4:8080）")
	}
	if strings.TrimSpace(c.Room) == "" {
		return errors.New("请填写房间名（例如 demo）")
	}
	return nil
}

func DefaultConfigPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "p2p-gui", "config.json"), nil
}

func LoadPersistedState(path string) PersistedState {
	out := PersistedState{Config: DefaultConnConfig()}
	if path == "" {
		return out
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	var parsed PersistedState
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return out
	}
	parsed.Config = NormalizeConnConfig(parsed.Config)
	for i := range parsed.Profiles {
		parsed.Profiles[i].Config = NormalizeConnConfig(parsed.Profiles[i].Config)
	}
	return parsed
}

func SavePersistedState(path string, st PersistedState) error {
	if path == "" {
		return nil
	}
	st.Config = NormalizeConnConfig(st.Config)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
