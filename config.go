//go:build windows

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// Config lives in %APPDATA%\YAClipboard\config.json. It is small on purpose:
// the history itself is in the SQLite file next to it.
type Config struct {
	// Hotkey opens the history. The format is the same as YALauncher's:
	// modifiers joined with "+", the last part is the key ("ctrl+`").
	Hotkey string `json:"hotkey"`
	// WindowWidth is the popup width in 96 dpi units.
	WindowWidth int `json:"windowWidth"`
	// Autostart starts the program at logon. It uses Task Scheduler with
	// highest privileges so no UAC prompt appears at logon.
	Autostart bool `json:"autostart"`

	// InstalledExe remembers where the scheduled task points, so moving the
	// exe re-creates the task on the next start.
	InstalledExe string `json:"installedExe,omitempty"`
}

func defaultConfig() Config {
	return Config{
		Hotkey:      "ctrl+`",
		WindowWidth: 640,
		Autostart:   true,
	}
}

func dataDir() string {
	if dir, err := os.UserConfigDir(); err == nil && dir != "" {
		return filepath.Join(dir, appName)
	}
	if app := os.Getenv("APPDATA"); app != "" {
		return filepath.Join(app, appName)
	}
	return appName
}

func configPath() string { return filepath.Join(dataDir(), "config.json") }
func dbPath() string     { return filepath.Join(dataDir(), "clipboard.db") }

func loadConfig() (Config, bool) {
	cfg := defaultConfig()
	raw, err := os.ReadFile(configPath())
	if err != nil {
		_ = cfg.save()
		return cfg, true
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		logf("config: %s is unreadable (%v), using defaults", configPath(), err)
		return defaultConfig(), false
	}
	cfg.normalize()
	return cfg, false
}

func (c *Config) normalize() {
	if strings.TrimSpace(c.Hotkey) == "" {
		c.Hotkey = defaultConfig().Hotkey
	}
	if c.WindowWidth < 380 {
		c.WindowWidth = 380
	}
	if c.WindowWidth > 1400 {
		c.WindowWidth = 1400
	}
}

func (c Config) save() error {
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if err := os.MkdirAll(filepath.Dir(configPath()), 0o755); err != nil {
		return err
	}
	tmp := configPath() + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, configPath())
}
