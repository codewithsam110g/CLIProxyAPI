package config

import (
	"fmt"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/observability"
)

// ObservabilityConfig configures the optional ClickHouse durable observability subsystem.
type ObservabilityConfig struct {
	// Enabled toggles asynchronous ClickHouse durable observability (default: false).
	Enabled bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	// ClickHouse holds connection, batching, storage cap, and body capture settings.
	ClickHouse ClickHouseObservabilityConfig `yaml:"clickhouse,omitempty" json:"clickhouse,omitempty"`
}

// ClickHouseObservabilityConfig configures the local ClickHouse HTTP backend.
type ClickHouseObservabilityConfig struct {
	Endpoint         string `yaml:"endpoint,omitempty" json:"endpoint,omitempty"`
	Database         string `yaml:"database,omitempty" json:"database,omitempty"`
	Username         string `yaml:"username,omitempty" json:"username,omitempty"`
	Password         string `yaml:"password,omitempty" json:"-"`
	BatchSize        int    `yaml:"batch-size,omitempty" json:"batch-size,omitempty"`
	FlushIntervalMs  int    `yaml:"flush-interval-ms,omitempty" json:"flush-interval-ms,omitempty"`
	MaxQueueItems    int    `yaml:"max-queue-items,omitempty" json:"max-queue-items,omitempty"`
	MaxQueueBytes    int64  `yaml:"max-queue-bytes,omitempty" json:"max-queue-bytes,omitempty"`
	MaxDiskBytes     int64  `yaml:"max-disk-bytes,omitempty" json:"max-disk-bytes,omitempty"`
	MinFreeDiskBytes int64  `yaml:"min-free-disk-bytes,omitempty" json:"min-free-disk-bytes,omitempty"`
	CaptureBodies    *bool  `yaml:"capture-bodies,omitempty" json:"capture-bodies,omitempty"`
	// CaptureBodiesMode is "errors" (default), "all", or "none". It wins over CaptureBodies when set.
	CaptureBodiesMode string `yaml:"capture-bodies-mode,omitempty" json:"capture-bodies-mode,omitempty"`
	// StripBase64Media replaces inline base64 media with a short placeholder (default: true).
	StripBase64Media *bool `yaml:"strip-base64-media,omitempty" json:"strip-base64-media,omitempty"`
	// DeltaMessages stores only new messages after the first turn of a session (default: true).
	DeltaMessages *bool  `yaml:"delta-messages,omitempty" json:"delta-messages,omitempty"`
	MaxBodyBytes  int    `yaml:"max-body-bytes,omitempty" json:"max-body-bytes,omitempty"`
	DiskCheckPath string `yaml:"disk-check-path,omitempty" json:"disk-check-path,omitempty"`
}

// DefaultObservabilityConfig returns default disabled observability configuration.
func DefaultObservabilityConfig() ObservabilityConfig {
	captureBodies := true
	stripBase64Media := true
	deltaMessages := true
	def := observability.DefaultConfig()
	return ObservabilityConfig{
		Enabled: false,
		ClickHouse: ClickHouseObservabilityConfig{
			Endpoint:          def.ClickHouse.Endpoint,
			Database:          def.ClickHouse.Database,
			Username:          def.ClickHouse.Username,
			BatchSize:         def.ClickHouse.BatchSize,
			FlushIntervalMs:   def.ClickHouse.FlushIntervalMs,
			MaxQueueItems:     def.ClickHouse.MaxQueueItems,
			MaxQueueBytes:     def.ClickHouse.MaxQueueBytes,
			MaxDiskBytes:      def.ClickHouse.MaxDiskBytes,
			MinFreeDiskBytes:  def.ClickHouse.MinFreeDiskBytes,
			CaptureBodies:     &captureBodies,
			CaptureBodiesMode: def.ClickHouse.CaptureBodiesMode,
			StripBase64Media:  &stripBase64Media,
			DeltaMessages:     &deltaMessages,
			MaxBodyBytes:      def.ClickHouse.MaxBodyBytes,
		},
	}
}

// ShouldCaptureBodies reports whether raw request/response bodies should be persisted.
func (c ClickHouseObservabilityConfig) ShouldCaptureBodies() bool {
	return c.CaptureBodies == nil || *c.CaptureBodies
}

// ShouldStripBase64Media reports whether inline base64 media is replaced before storage.
func (c ClickHouseObservabilityConfig) ShouldStripBase64Media() bool {
	return c.StripBase64Media == nil || *c.StripBase64Media
}

// ShouldStoreDeltaMessages reports whether later session turns store only new messages.
func (c ClickHouseObservabilityConfig) ShouldStoreDeltaMessages() bool {
	return c.DeltaMessages == nil || *c.DeltaMessages
}

// ToRuntimeConfig converts config YAML settings into observability.Config with defaults applied.
func (c ObservabilityConfig) ToRuntimeConfig() observability.Config {
	return observability.Config{
		Enabled: c.Enabled,
		ClickHouse: observability.ClickHouseConfig{
			Endpoint:          c.ClickHouse.Endpoint,
			Database:          c.ClickHouse.Database,
			Username:          c.ClickHouse.Username,
			Password:          c.ClickHouse.Password,
			BatchSize:         c.ClickHouse.BatchSize,
			FlushIntervalMs:   c.ClickHouse.FlushIntervalMs,
			MaxQueueItems:     c.ClickHouse.MaxQueueItems,
			MaxQueueBytes:     c.ClickHouse.MaxQueueBytes,
			MaxDiskBytes:      c.ClickHouse.MaxDiskBytes,
			MinFreeDiskBytes:  c.ClickHouse.MinFreeDiskBytes,
			CaptureBodies:     c.ClickHouse.ShouldCaptureBodies(),
			CaptureBodiesMode: c.ClickHouse.CaptureBodiesMode,
			StripBase64Media:  c.ClickHouse.ShouldStripBase64Media(),
			DeltaMessages:     c.ClickHouse.ShouldStoreDeltaMessages(),
			MaxBodyBytes:      c.ClickHouse.MaxBodyBytes,
			DiskCheckPath:     c.ClickHouse.DiskCheckPath,
		},
	}.WithDefaults()
}

// Validate checks observability settings when enabled.
func (c ObservabilityConfig) Validate() error {
	if !c.Enabled {
		return nil
	}
	if err := c.ToRuntimeConfig().Validate(); err != nil {
		return fmt.Errorf("observability configuration: %w", err)
	}
	return nil
}

// NormalizeObservabilityConfig fills unset observability defaults while keeping it disabled by default.
func (cfg *Config) NormalizeObservabilityConfig() {
	if cfg == nil {
		return
	}
	def := DefaultObservabilityConfig()
	ch := cfg.Observability.ClickHouse
	if ch.Endpoint == "" {
		ch.Endpoint = def.ClickHouse.Endpoint
	}
	if ch.Database == "" {
		ch.Database = def.ClickHouse.Database
	}
	if ch.Username == "" {
		ch.Username = def.ClickHouse.Username
	}
	if ch.BatchSize <= 0 {
		ch.BatchSize = def.ClickHouse.BatchSize
	}
	if ch.FlushIntervalMs <= 0 {
		ch.FlushIntervalMs = def.ClickHouse.FlushIntervalMs
	}
	if ch.MaxQueueItems <= 0 {
		ch.MaxQueueItems = def.ClickHouse.MaxQueueItems
	}
	if ch.MaxQueueBytes <= 0 {
		ch.MaxQueueBytes = def.ClickHouse.MaxQueueBytes
	}
	if ch.MaxDiskBytes <= 0 {
		ch.MaxDiskBytes = def.ClickHouse.MaxDiskBytes
	}
	if ch.MinFreeDiskBytes <= 0 {
		ch.MinFreeDiskBytes = def.ClickHouse.MinFreeDiskBytes
	}
	if ch.CaptureBodies == nil {
		captureBodies := true
		ch.CaptureBodies = &captureBodies
	}
	if ch.CaptureBodiesMode == "" {
		ch.CaptureBodiesMode = observability.ClickHouseConfig{CaptureBodies: *ch.CaptureBodies}.EffectiveCaptureBodiesMode()
	}
	if ch.StripBase64Media == nil {
		ch.StripBase64Media = def.ClickHouse.StripBase64Media
	}
	if ch.DeltaMessages == nil {
		ch.DeltaMessages = def.ClickHouse.DeltaMessages
	}
	if ch.MaxBodyBytes <= 0 {
		ch.MaxBodyBytes = def.ClickHouse.MaxBodyBytes
	}
	cfg.Observability.ClickHouse = ch
}
