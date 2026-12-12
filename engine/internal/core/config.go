package core

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"

	"github.com/BxiiDN/AllClouds/engine/internal/blockfs"
)

// Provider names.
const (
	ProviderDrive   = "drive"
	ProviderTeraBox = "terabox"
)

// AccountConfig is the non-secret description of a cloud account. Tokens
// and cookies are stored separately, encrypted (see storage.go).
type AccountConfig struct {
	ID       string `json:"id"`
	Provider string `json:"provider"`
	Label    string `json:"label"`
	Added    int64  `json:"added"`
}

// DriveConfig describes a Cloud SSD drive.
type DriveConfig struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Letter    string   `json:"letter"` // "X"
	Accounts  []string `json:"accounts"`
	BlockSize int64    `json:"blockSize"`
	AutoMount bool     `json:"autoMount"`
	Created   int64    `json:"created"`
}

// Settings are global engine settings.
type Settings struct {
	Mode           blockfs.Mode    `json:"mode"`
	Tuning         *blockfs.Tuning `json:"tuning,omitempty"` // custom override of the preset
	DriveClientID  string          `json:"driveClientId,omitempty"`
	DownloadLimitK int64           `json:"downloadLimitKBps,omitempty"` // 0 = unlimited
	UploadLimitK   int64           `json:"uploadLimitKBps,omitempty"`
}

// Config is persisted as config.json in the data directory.
type Config struct {
	Version  int             `json:"version"`
	Accounts []AccountConfig `json:"accounts"`
	Drives   []DriveConfig   `json:"drives"`
	Settings Settings        `json:"settings"`

	mu   sync.Mutex
	path string
}

func loadConfig(dir string) (*Config, error) {
	c := &Config{Version: 1, path: filepath.Join(dir, "config.json"), Settings: Settings{Mode: blockfs.ModeBalanced}}
	b, err := os.ReadFile(c.path)
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, c); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *Config) save() error {
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := c.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, c.path)
}

// Tuning returns the effective tuning.
func (s Settings) EffectiveTuning() blockfs.Tuning {
	if s.Tuning != nil {
		t := *s.Tuning
		t.Validate()
		return t
	}
	return blockfs.PresetTuning(s.Mode)
}
