// Package config manages helium-sync configuration, device identity, and paths.
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/google/uuid"
)

const (
	DefaultHeliumDir    = ".config/net.imput.helium"
	ConfigDirName       = "helium-sync"
	StateDirName        = "helium-sync"
	ConfigFileName      = "config.json"
	DeviceIDFileName    = "device_id"
	LockFileName        = "helium-sync.lock"
	DefaultSyncInterval = 15 // minutes
	DefaultKeepLast     = 10
	DefaultKeepDaily    = 14
)

// Config represents the application configuration.
type Config struct {
	HeliumDir    string   `json:"helium_dir"`
	SyncInterval int      `json:"sync_interval_minutes"`
	SyncProfiles []string `json:"sync_profiles,omitempty"`
	LogLevel     string   `json:"log_level"`

	// Backend is "s3" (default) or "rclone".
	Backend      string `json:"backend,omitempty"`
	RcloneRemote string `json:"rclone_remote,omitempty"`

	S3Bucket    string `json:"s3_bucket,omitempty"`
	S3Region    string `json:"s3_region,omitempty"`
	S3Endpoint  string `json:"s3_endpoint,omitempty"`
	S3PathStyle bool   `json:"s3_path_style,omitempty"`
	AWSProfile  string `json:"aws_profile,omitempty"`
	SSE         bool   `json:"sse_s3"`

	// RequireEncryption (default true) refuses a store that does not encrypt
	// on this machine, such as a plain rclone remote or S3.
	RequireEncryption *bool `json:"require_encryption,omitempty"`

	// Snapshot is "auto" (default), "zfs" or "none".
	Snapshot string `json:"snapshot,omitempty"`

	// IncludePaths and ExcludeNames replace the built-in lists when set.
	IncludePaths []string `json:"include_paths,omitempty"`
	ExcludeNames []string `json:"exclude_names,omitempty"`

	KeepLast  int `json:"keep_last,omitempty"`
	KeepDaily int `json:"keep_daily,omitempty"`
}

var (
	configOnce sync.Once
	cached     *Config
	cachedErr  error
)

// ConfigDir returns the config directory path.
func ConfigDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", ConfigDirName)
}

// StateDir returns the state/log directory path.
func StateDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state", StateDirName)
}

// ConfigFilePath returns the full path to config.json.
func ConfigFilePath() string {
	return filepath.Join(ConfigDir(), ConfigFileName)
}

// DeviceIDPath returns the path to the device_id file.
func DeviceIDPath() string {
	return filepath.Join(ConfigDir(), DeviceIDFileName)
}

// LockFilePath returns the path to the lock file.
func LockFilePath() string {
	return filepath.Join(ConfigDir(), LockFileName)
}

// DefaultHeliumPath returns the default Helium browser config path.
func DefaultHeliumPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, DefaultHeliumDir)
}

// EncryptionRequired returns the effective require_encryption setting.
func (c *Config) EncryptionRequired() bool {
	return c.RequireEncryption == nil || *c.RequireEncryption
}

// Load reads the configuration from disk.
func Load() (*Config, error) {
	configOnce.Do(func() {
		cached, cachedErr = loadFromDisk()
	})
	return cached, cachedErr
}

// ForceLoad reads the configuration without caching.
func ForceLoad() (*Config, error) {
	return loadFromDisk()
}

func loadFromDisk() (*Config, error) {
	data, err := os.ReadFile(ConfigFilePath())
	if err != nil {
		return nil, fmt.Errorf("reading config: %w", err)
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parsing config: %w", err)
	}
	if cfg.SyncInterval <= 0 {
		cfg.SyncInterval = DefaultSyncInterval
	}
	if cfg.LogLevel == "" {
		cfg.LogLevel = "info"
	}
	if cfg.Backend == "" {
		cfg.Backend = "s3"
	}
	if cfg.Snapshot == "" {
		cfg.Snapshot = "auto"
	}
	if cfg.KeepLast <= 0 {
		cfg.KeepLast = DefaultKeepLast
	}
	if cfg.KeepDaily < 0 {
		cfg.KeepDaily = 0
	} else if cfg.KeepDaily == 0 {
		cfg.KeepDaily = DefaultKeepDaily
	}
	switch cfg.Backend {
	case "s3", "rclone":
	default:
		return nil, fmt.Errorf("invalid backend %q (want s3 or rclone)", cfg.Backend)
	}
	switch cfg.Snapshot {
	case "auto", "zfs", "none":
	default:
		return nil, fmt.Errorf("invalid snapshot %q (want auto, zfs or none)", cfg.Snapshot)
	}
	return &cfg, nil
}

// Save writes the configuration to disk.
func Save(cfg *Config) error {
	dir := ConfigDir()
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("creating config dir: %w", err)
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshaling config: %w", err)
	}
	if err := os.WriteFile(ConfigFilePath(), data, 0600); err != nil {
		return fmt.Errorf("writing config: %w", err)
	}
	// Reset cache
	configOnce = sync.Once{}
	cached = nil
	cachedErr = nil
	return nil
}

// GetDeviceID returns the persistent device ID, creating one if needed.
func GetDeviceID() (string, error) {
	path := DeviceIDPath()
	data, err := os.ReadFile(path)
	if err == nil {
		id := string(data)
		if len(id) > 0 {
			return id, nil
		}
	}
	// Generate new device ID
	id := uuid.New().String()
	dir := ConfigDir()
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", fmt.Errorf("creating config dir: %w", err)
	}
	if err := os.WriteFile(path, []byte(id), 0600); err != nil {
		return "", fmt.Errorf("writing device ID: %w", err)
	}
	return id, nil
}

// Exists returns true if a config file exists.
func Exists() bool {
	_, err := os.Stat(ConfigFilePath())
	return err == nil
}
