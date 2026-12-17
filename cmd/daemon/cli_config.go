package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/devgianlu/go-librespot/daemon"
	"github.com/gofrs/flock"
	"github.com/knadh/koanf/parsers/yaml"
	"github.com/knadh/koanf/providers/confmap"
	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/providers/posflag"
	"github.com/knadh/koanf/v2"
	log "github.com/sirupsen/logrus"
	flag "github.com/spf13/pflag"
)

var errAlreadyRunning = errors.New("go-librespot is already running")

type cliConfig struct {
	StateDir   string `koanf:"state"`
	ConfigPath string `koanf:"config"`

	// Keep this around so the lockfile finalizer doesn't release it.
	stateLock *flock.Flock

	LogLevel            log.Level `koanf:"log_level"`
	LogDisableTimestamp bool      `koanf:"log_disable_timestamp"`

	DeviceId    string `koanf:"device_id"`
	DeviceName  string `koanf:"device_name"`
	DeviceType  string `koanf:"device_type"`
	ClientToken string `koanf:"client_token"`

	AudioBackend                 string `koanf:"audio_backend"`
	AudioBackendRuntimeSocket    string `koanf:"audio_backend_runtime_socket"`
	AudioDevice                  string `koanf:"audio_device"`
	MixerDevice                  string `koanf:"mixer_device"`
	MixerControlName             string `koanf:"mixer_control_name"`
	AudioBufferTime              int    `koanf:"audio_buffer_time"`
	AudioPeriodCount             int    `koanf:"audio_period_count"`
	AudioOutputPipe              string `koanf:"audio_output_pipe"`
	AudioOutputPipeFormat        string `koanf:"audio_output_pipe_format"`
	AudioOutputPipeWaitForReader bool   `koanf:"audio_output_pipe_wait_for_reader"`

	Bitrate                       int      `koanf:"bitrate"`
	VolumeSteps                   uint32   `koanf:"volume_steps"`
	InitialVolume                 uint32   `koanf:"initial_volume"`
	IgnoreLastVolume              bool     `koanf:"ignore_last_volume"`
	NormalisationDisabled         bool     `koanf:"normalisation_disabled"`
	NormalisationUseAlbumGain     bool     `koanf:"normalisation_use_album_gain"`
	NormalisationPregain          float32  `koanf:"normalisation_pregain"`
	CrossfadeDuration             int      `koanf:"crossfade_duration"`
	SkipDebounceMs                int      `koanf:"skip_debounce_ms"`
	ExternalVolume                bool     `koanf:"external_volume"`
	ZeroconfEnabled               bool     `koanf:"zeroconf_enabled"`
	ZeroconfPort                  int      `koanf:"zeroconf_port"`
	ZeroconfBackend               string   `koanf:"zeroconf_backend"`
	DisableAutoplay               bool     `koanf:"disable_autoplay"`
	ZeroconfInterfacesToAdvertise []string `koanf:"zeroconf_interfaces_to_advertise"`
	MprisEnabled                  bool     `koanf:"mpris_enabled"`
	FlacEnabled                   bool     `koanf:"flac_enabled"`
	DeviceIsGroup                 bool     `koanf:"device_is_group"`
	PreferFirewallFriendlyPorts   bool     `koanf:"prefer_firewall_friendly_ports"`
	AccesspointPorts              []int    `koanf:"accesspoint_ports"`

	Server struct {
		Enabled     bool   `koanf:"enabled"`
		Address     string `koanf:"address"`
		Port        int    `koanf:"port"`
		AllowOrigin string `koanf:"allow_origin"`
		CertFile    string `koanf:"cert_file"`
		KeyFile     string `koanf:"key_file"`

		ImageSize string `koanf:"image_size"`
	} `koanf:"server"`

	Cache struct {
		Enabled   bool   `koanf:"enabled"`
		Dir       string `koanf:"dir"`
		SizeLimit string `koanf:"size_limit"`
	} `koanf:"cache"`

	Metadata struct {
		Enabled      bool `koanf:"enabled"`
		ContextSweep bool `koanf:"context_sweep"`
		MaxTracks    int  `koanf:"max_tracks"`
	} `koanf:"metadata"`

	Search struct {
		Enabled bool `koanf:"enabled"`
	} `koanf:"search"`

	Credentials struct {
		Type        string `koanf:"type"`
		Interactive struct {
			CallbackPort int `koanf:"callback_port"`
		} `koanf:"interactive"`
		SpotifyToken struct {
			Username    string `koanf:"username"`
			AccessToken string `koanf:"access_token"`
		} `koanf:"spotify_token"`
		Zeroconf struct {
			PersistCredentials bool `koanf:"persist_credentials"`
		} `koanf:"zeroconf"`
	} `koanf:"credentials"`
}

func (c *cliConfig) toDaemonConfig() *daemon.Config {
	dc := &daemon.Config{
		DeviceId:    c.DeviceId,
		DeviceName:  c.DeviceName,
		DeviceType:  c.DeviceType,
		ClientToken: c.ClientToken,

		AudioBackend:                 c.AudioBackend,
		AudioBackendRuntimeSocket:    c.AudioBackendRuntimeSocket,
		AudioDevice:                  c.AudioDevice,
		MixerDevice:                  c.MixerDevice,
		MixerControlName:             c.MixerControlName,
		AudioBufferTime:              c.AudioBufferTime,
		AudioPeriodCount:             c.AudioPeriodCount,
		AudioOutputPipe:              c.AudioOutputPipe,
		AudioOutputPipeFormat:        c.AudioOutputPipeFormat,
		AudioOutputPipeWaitForReader: c.AudioOutputPipeWaitForReader,

		Bitrate:                   c.Bitrate,
		VolumeSteps:               c.VolumeSteps,
		InitialVolume:             c.InitialVolume,
		IgnoreLastVolume:          c.IgnoreLastVolume,
		NormalisationDisabled:     c.NormalisationDisabled,
		NormalisationUseAlbumGain: c.NormalisationUseAlbumGain,
		NormalisationPregain:      c.NormalisationPregain,
		CrossfadeDuration:         c.CrossfadeDuration,
		SkipDebounce:              time.Duration(c.SkipDebounceMs) * time.Millisecond,
		ExternalVolume:            c.ExternalVolume,
		DisableAutoplay:           c.DisableAutoplay,

		ZeroconfEnabled:               c.ZeroconfEnabled,
		ZeroconfPort:                  c.ZeroconfPort,
		ZeroconfBackend:               c.ZeroconfBackend,
		ZeroconfInterfacesToAdvertise: c.ZeroconfInterfacesToAdvertise,

		FlacEnabled:   c.FlacEnabled,
		DeviceIsGroup: c.DeviceIsGroup,
		ImageSize:     c.Server.ImageSize,

		PreferFirewallFriendlyPorts: c.PreferFirewallFriendlyPorts,
		AccesspointPorts:            c.AccesspointPorts,
	}
	dc.Cache.Enabled = c.Cache.Enabled
	dc.Cache.Dir = c.Cache.Dir
	if dc.Cache.Dir == "" {
		// Default to the XDG cache directory ($XDG_CACHE_HOME, falling back to
		// $HOME/.cache), matching the reference librespot behaviour.
		if cacheDir, err := os.UserCacheDir(); err == nil {
			dc.Cache.Dir = filepath.Join(cacheDir, "go-librespot")
		} else {
			dc.Cache.Dir = filepath.Join(c.StateDir, "cache")
		}
	}
	// The value is validated in loadCLIConfig, so the error is unreachable here.
	dc.Cache.SizeLimit, _ = parseSize(c.Cache.SizeLimit)
	dc.Metadata.Enabled = c.Metadata.Enabled
	dc.Metadata.ContextSweep = c.Metadata.ContextSweep
	dc.Metadata.MaxTracks = c.Metadata.MaxTracks
	dc.Search.Enabled = c.Search.Enabled
	dc.Credentials.Type = c.Credentials.Type
	dc.Credentials.Interactive.CallbackPort = c.Credentials.Interactive.CallbackPort
	dc.Credentials.SpotifyToken.Username = c.Credentials.SpotifyToken.Username
	dc.Credentials.SpotifyToken.AccessToken = c.Credentials.SpotifyToken.AccessToken
	dc.Credentials.Zeroconf.PersistCredentials = c.Credentials.Zeroconf.PersistCredentials
	return dc
}

// backwards compatibility for config_dir flag
func aliasNormalizeFunc(f *flag.FlagSet, name string) flag.NormalizedName {
	switch name {
	case "config_dir":
		name = "state"
	}
	return flag.NormalizedName(name)
}

func loadCLIConfig(cfg *cliConfig) error {
	f := flag.NewFlagSet("config", flag.ContinueOnError)
	f.SetNormalizeFunc(aliasNormalizeFunc)
	f.Usage = func() {
		fmt.Println(f.FlagUsages())
		os.Exit(0)
	}
	userConfigDir, err := os.UserConfigDir()
	if err != nil {
		return err
	}
	defaultConfigPath := filepath.Join(userConfigDir, "go-librespot", "config.yaml")
	f.StringVar(&cfg.ConfigPath, "config", defaultConfigPath, "the configuration file")

	userStateDir, err := UserStateDir()
	if err != nil {
		return err
	}
	defaultStatePath := filepath.Join(userStateDir, "go-librespot")
	f.StringVar(&cfg.StateDir, "state", defaultStatePath, "the state directory")

	var configOverrides []string
	f.StringArrayVarP(&configOverrides, "conf", "c", nil, "override config values (format: field=value, use field1.field2=value for nested fields)")

	if err := f.Parse(os.Args[1:]); err != nil {
		return err
	}

	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return fmt.Errorf("failed creating state directory: %w", err)
	}

	lockFilePath := filepath.Join(cfg.StateDir, "lockfile")
	cfg.stateLock = flock.New(lockFilePath)
	if locked, err := cfg.stateLock.TryLock(); err != nil {
		return fmt.Errorf("could not lock state directory: %w", err)
	} else if !locked {
		return fmt.Errorf("%w (lockfile: %s)", errAlreadyRunning, lockFilePath)
	}

	k := koanf.New(".")

	_ = k.Load(confmap.Provider(map[string]interface{}{
		"log_level": log.InfoLevel,

		"device_type": "computer",
		"bitrate":     160,

		"audio_backend":            defaultAudioBackend(),
		"audio_device":             "default",
		"audio_output_pipe_format": "s16le",
		"mixer_control_name":       "Master",

		"volume_steps":   100,
		"initial_volume": 100,

		"skip_debounce_ms": 600,

		"credentials.type": "zeroconf",

		"cache.enabled":    false,
		"cache.size_limit": "1GB",

		"metadata.enabled":       false,
		"metadata.context_sweep": false,
		"metadata.max_tracks":    800,

		"search.enabled": false,

		"zeroconf_backend": "builtin",

		"server.address":    "localhost",
		"server.image_size": "default",
	}, "."), nil)

	var configPath string
	if _, err := os.Stat(cfg.ConfigPath); os.IsNotExist(err) {
		// postel: allow .yml in place of .yaml
		configPath = strings.TrimSuffix(cfg.ConfigPath, filepath.Ext(cfg.ConfigPath)) + ".yml"
	} else {
		configPath = cfg.ConfigPath
	}

	if err := k.Load(file.Provider(configPath), yaml.Parser()); err != nil {
		if !os.IsNotExist(err) {
			return fmt.Errorf("failed reading configuration file: %w", err)
		}
	}

	if err := k.Load(posflag.Provider(f, ".", k), nil); err != nil {
		return fmt.Errorf("failed loading command line configuration: %w", err)
	}

	if len(configOverrides) > 0 {
		overrideMap := make(map[string]interface{})
		for _, override := range configOverrides {
			parts := strings.SplitN(override, "=", 2)
			if len(parts) != 2 {
				return fmt.Errorf("invalid config override format: %s (expected field=value)", override)
			}
			key := strings.TrimSpace(parts[0])
			value := strings.TrimSpace(parts[1])
			if key == "" {
				return fmt.Errorf("invalid config override: empty field name in %s", override)
			}
			overrideMap[key] = value
		}
		if err := k.Load(confmap.Provider(overrideMap, "."), nil); err != nil {
			return fmt.Errorf("failed loading config overrides: %w", err)
		}
	}

	if err := k.Unmarshal("", &cfg); err != nil {
		return fmt.Errorf("failed to unmarshal configuration: %w", err)
	}

	if cfg.DeviceName == "" {
		cfg.DeviceName = "go-librespot"

		hostname, _ := os.Hostname()
		if hostname != "" {
			cfg.DeviceName += " " + hostname
		}
	}

	if _, err := parseSize(cfg.Cache.SizeLimit); err != nil {
		return fmt.Errorf("invalid cache.size_limit: %w", err)
	}

	return nil
}

func defaultAudioBackend() string {
	switch runtime.GOOS {
	case "windows":
		return "wasapi"
	case "darwin":
		return "audio-toolbox"
	default:
		return "alsa"
	}
}

// parseSize parses a human-readable size string such as "1GB", "500MB" or a
// plain byte count. An empty string or "0" means no limit (returns 0).
func parseSize(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}

	upper := strings.ToUpper(s)
	var multiplier int64 = 1
	// Ordered longest-first so "GB" is matched before the "B" suffix.
	for _, unit := range []struct {
		suffix string
		factor int64
	}{
		{"TB", 1 << 40},
		{"GB", 1 << 30},
		{"MB", 1 << 20},
		{"KB", 1 << 10},
		{"B", 1},
	} {
		if strings.HasSuffix(upper, unit.suffix) {
			multiplier = unit.factor
			upper = strings.TrimSpace(strings.TrimSuffix(upper, unit.suffix))
			break
		}
	}

	value, err := strconv.ParseFloat(upper, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	if value < 0 {
		return 0, fmt.Errorf("size cannot be negative: %q", s)
	}

	return int64(value * float64(multiplier)), nil
}
