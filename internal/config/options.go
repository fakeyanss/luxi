package config

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/rs/zerolog"
)

func parseDuration(value string, fallback time.Duration) (time.Duration, error) {
	if strings.TrimSpace(value) == "" {
		return fallback, nil
	}
	return time.ParseDuration(value)
}

// LogOptions is the normalized logging configuration.
type LogOptions struct {
	Level   zerolog.Level
	Console bool
	JSON    bool
	Dir     string
	Name    string
	MaxSize int
	Backups int
	MaxAge  int
}

// ParseLog translates the YAML log section into normalized options.
func (c *Config) ParseLog() (LogOptions, error) {
	level, err := zerolog.ParseLevel(strings.ToLower(c.Log.Level))
	if err != nil {
		level = zerolog.InfoLevel
	}
	o := LogOptions{Level: level, Console: c.Log.File == ""}
	switch strings.ToLower(c.Log.Format) {
	case "json":
		o.JSON = true
	case "console", "text", "":
		o.JSON = false
	default:
		return o, fmt.Errorf("unsupported log format %q", c.Log.Format)
	}
	if c.Log.File != "" {
		o.Dir = filepath.Dir(c.Log.File)
		o.Name = filepath.Base(c.Log.File)
	}
	o.MaxSize = c.Log.MaxSize
	if o.MaxSize <= 0 {
		o.MaxSize = 100
	}
	o.Backups = c.Log.MaxBackups
	o.MaxAge = c.Log.MaxAge
	return o, nil
}

// IdentityByKey finds an identity by access key.
func (c *Config) IdentityByKey(accessKey string) (IdentityConfig, bool) {
	for _, id := range c.Identities {
		if id.AccessKey == accessKey {
			return id, true
		}
	}
	return IdentityConfig{}, false
}

// CanAccessBucket implements the identity -> allowed-bucket whitelist.
func (id IdentityConfig) CanAccessBucket(bucket string) bool {
	for _, allowed := range id.AllowedBuckets {
		if allowed == "*" || allowed == bucket {
			return true
		}
	}
	return false
}
