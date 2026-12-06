// Package config loads and validates the gateway configuration.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/fakeyanss/luxi/conf"
	"github.com/rs/zerolog/log"
	"gopkg.in/yaml.v3"
)

const (
	// EmbeddedConfig is the -c value that selects the shipped config file.
	EmbeddedConfig = "embedded"
	defaultMaxBody = int64(5 * 1024 * 1024 * 1024)
)

var placeholderRE = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}|\$([A-Za-z_][A-Za-z0-9_]*)`)

// Config is the root configuration object.
type Config struct {
	Server     ServerConfig            `yaml:"server"`
	Log        LogConfig               `yaml:"log"`
	Identities []IdentityConfig        `yaml:"identities"`
	Dynamic    DynamicConfig           `yaml:"dynamic"`
	Mounts     []MountConfig           `yaml:"mounts"`
	Backends   BackendsConfig          `yaml:"backends"`
	Providers  map[string]ProviderSpec `yaml:"providers,omitempty"`
}

// ServerConfig controls the HTTP listener and request limits.
type ServerConfig struct {
	Addr               string          `yaml:"addr"`
	ReadTimeout        string          `yaml:"read_timeout"`
	WriteTimeout       string          `yaml:"write_timeout"`
	MaxBodySize        int64           `yaml:"max_body_size"`
	SkipAuth           bool            `yaml:"skip_auth"`
	VirtualHostDomains []string        `yaml:"virtual_host_domains,omitempty"`
	MetricsEnabled     bool            `yaml:"metrics_enabled"`
	PprofEnabled       bool            `yaml:"pprof_enabled"`
	RateLimit          RateLimitConfig `yaml:"rate_limit,omitempty"`
	ReadTimeoutD       time.Duration   `yaml:"-"`
	WriteTimeoutD      time.Duration   `yaml:"-"`
}

// RateLimitConfig configures single-node token buckets. luxi stays stateless:
// limits are per process and deliberately do not coordinate across instances.
type RateLimitConfig struct {
	Global   RateRule            `yaml:"global,omitempty"`
	Buckets  map[string]RateRule `yaml:"buckets,omitempty"`
	Backends map[string]RateRule `yaml:"backends,omitempty"`
}

// RateRule is requests per second plus burst. A zero rate disables the rule.
type RateRule struct {
	RPS   float64 `yaml:"rps"`
	Burst int     `yaml:"burst"`
}

// Enabled reports whether any rule is configured.
func (r RateLimitConfig) Enabled() bool {
	if r.Global.RPS > 0 {
		return true
	}
	for _, rule := range r.Buckets {
		if rule.RPS > 0 {
			return true
		}
	}
	for _, rule := range r.Backends {
		if rule.RPS > 0 {
			return true
		}
	}
	return false
}

// LogConfig controls structured logging.
type LogConfig struct {
	Level      string `yaml:"level"`
	Format     string `yaml:"format"`
	File       string `yaml:"file"`
	MaxSize    int    `yaml:"max_size"`
	MaxBackups int    `yaml:"max_backups"`
	MaxAge     int    `yaml:"max_age"`
}

// IdentityConfig is one client credential plus its visible bucket set.
type IdentityConfig struct {
	AccessKey      string   `yaml:"access_key"`
	SecretKey      string   `yaml:"secret_key"`
	AllowedBuckets []string `yaml:"allowed_buckets"`
}

// DynamicConfig describes the single backend that owns dynamic buckets.
// Backend selects one of the built-in backends; Provider selects a named
// native object-store provider. Exactly one of the two must be set.
type DynamicConfig struct {
	Enabled           bool   `yaml:"enabled"`
	Backend           string `yaml:"backend,omitempty"`
	Provider          string `yaml:"provider,omitempty"`
	Root              string `yaml:"root"`
	AllowDeleteBucket bool   `yaml:"allow_delete_bucket"`
}

// MountConfig statically maps a bucket name to a backend target.
type MountConfig struct {
	Name     string `yaml:"name"`
	Backend  string `yaml:"backend,omitempty"`
	Provider string `yaml:"provider,omitempty"`
	Target   string `yaml:"target"`
	Mode     string `yaml:"mode"`
}

// ProviderSpec is a named native object-store provider. Type selects the
// official Go SDK (oss, cos, tos, bos, gcs, azure, minio, ceph); all requests
// to that provider use its native protocol, never an S3-compatible preset.
type ProviderSpec struct {
	Type            string `yaml:"type"`
	Endpoint        string `yaml:"endpoint,omitempty"`
	Region          string `yaml:"region,omitempty"`
	AccessKey       string `yaml:"access_key,omitempty"`
	SecretKey       string `yaml:"secret_key,omitempty"`
	SecurityToken   string `yaml:"security_token,omitempty"`
	AccountName     string `yaml:"account_name,omitempty"`
	AccountKey      string `yaml:"account_key,omitempty"`
	ProjectID       string `yaml:"project_id,omitempty"`
	CredentialsFile string `yaml:"credentials_file,omitempty"`
	CredentialsJSON string `yaml:"credentials_json,omitempty"`
	Anonymous       bool   `yaml:"anonymous,omitempty"`
	Insecure        bool   `yaml:"insecure,omitempty"`
	ForcePathStyle  bool   `yaml:"force_path_style,omitempty"`

	// HTTPClient is not read from YAML; it exists so in-process tests can point
	// an SDK at an httptest server without changing production config shape.
	HTTPClient *http.Client `yaml:"-"`
}

// SupportedProviderTypes lists the native protocols luxi can speak upstream.
func SupportedProviderTypes() []string {
	return []string{"oss", "cos", "tos", "bos", "gcs", "azure", "minio", "ceph"}
}

// BackendName returns a stable label for logs/metrics. A named provider is
// rendered as "provider:<name>" so it can never be confused with a built-in
// backend type.
func (d DynamicConfig) BackendName() string {
	if d.Provider != "" {
		return "provider:" + d.Provider
	}
	return d.Backend
}

// BackendName mirrors DynamicConfig.BackendName for static mounts.
func (m MountConfig) BackendName() string {
	if m.Provider != "" {
		return "provider:" + m.Provider
	}
	return m.Backend
}

func isSupportedProviderType(t string) bool {
	for _, s := range SupportedProviderTypes() {
		if s == t {
			return true
		}
	}
	return false
}

// BackendsConfig holds backend-specific credentials and settings.
type BackendsConfig struct {
	Local  *LocalBackend  `yaml:"local,omitempty"`
	NFS    *NFSBackend    `yaml:"nfs,omitempty"`
	S3     *S3Backend     `yaml:"s3,omitempty"`
	WebDAV *WebDAVBackend `yaml:"webdav,omitempty"`
}

// LocalBackend configures a filesystem backend. Dynamic buckets live under
// Root; mounts supply their own Target path.
type LocalBackend struct {
	Root string `yaml:"root"`
}

// NFSBackend configures the NFS variant of the filesystem backend. The data
// layout is identical to local; these knobs cover NFS-specific behaviour.
// Root is optional: dynamic buckets use dynamic.root and mounts use the
// parent of their target directory.
type NFSBackend struct {
	Root        string `yaml:"root,omitempty"`
	Retries     *int   `yaml:"retries,omitempty"`
	RetryDelay  string `yaml:"retry_delay,omitempty"`
	VerifyMount bool   `yaml:"verify_mount"`
}

// NFSOptions is the normalized, validated NFS backend configuration.
type NFSOptions struct {
	Retries     int
	RetryDelay  time.Duration
	VerifyMount bool
}

// ParseNFS normalizes backends.nfs with defaults. A nil section is valid and
// yields the defaults, so existing configs using backend nfs keep working.
func (n *NFSBackend) ParseNFS() (NFSOptions, error) {
	opts := NFSOptions{Retries: 2, RetryDelay: 100 * time.Millisecond}
	if n == nil {
		return opts, nil
	}
	if n.Retries != nil {
		if *n.Retries < 0 {
			return NFSOptions{}, errors.New("backends.nfs.retries must be non-negative")
		}
		opts.Retries = *n.Retries
	}
	delay, err := parseDuration(n.RetryDelay, 100*time.Millisecond)
	if err != nil {
		return NFSOptions{}, fmt.Errorf("backends.nfs.retry_delay: %w", err)
	}
	if delay < 0 {
		return NFSOptions{}, errors.New("backends.nfs.retry_delay must be non-negative")
	}
	opts.RetryDelay = delay
	opts.VerifyMount = n.VerifyMount
	return opts, nil
}

// S3Backend is reserved for the S3 proxy backend (M3).
type S3Backend struct {
	Endpoint       string `yaml:"endpoint"`
	Region         string `yaml:"region"`
	AccessKey      string `yaml:"access_key"`
	SecretKey      string `yaml:"secret_key"`
	ForcePathStyle bool   `yaml:"force_path_style"`
}

// WebDAVBackend is reserved for the WebDAV backend (M3).
type WebDAVBackend struct {
	Endpoint string `yaml:"endpoint"`
	Username string `yaml:"username"`
	Password string `yaml:"password"`
}

// Default returns a configuration with safe development defaults.
func Default() *Config {
	return &Config{
		Server: ServerConfig{
			Addr:           ":9000",
			ReadTimeout:    "30s",
			WriteTimeout:   "30s",
			MaxBodySize:    defaultMaxBody,
			MetricsEnabled: true,
			PprofEnabled:   false,
			ReadTimeoutD:   30 * time.Second,
			WriteTimeoutD:  30 * time.Second,
		},
		Log: LogConfig{Level: "info", Format: "console", MaxSize: 100, MaxBackups: 7, MaxAge: 30},
		Identities: []IdentityConfig{{
			AccessKey:      "luxi",
			SecretKey:      "luxi-secret-change-me",
			AllowedBuckets: []string{"*"},
		}},
		Dynamic: DynamicConfig{
			Enabled: true,
			Backend: "local",
			Root:    "./data/luxi-buckets",
		},
	}
}

// Load reads, expands and validates a YAML config. An empty path or
// EmbeddedConfig selects the config embedded in the binary.
func Load(path string) (*Config, error) {
	var (
		raw []byte
		err error
	)
	if path == "" || path == EmbeddedConfig {
		raw, err = conf.FS.ReadFile("default.yaml")
	} else {
		raw, err = os.ReadFile(path)
	}
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	if path != "" && path != EmbeddedConfig {
		if info, statErr := os.Stat(path); statErr == nil && info.Mode().Perm()&0o077 != 0 {
			log.Warn().Str("path", path).Msg("config file is world-readable; backend credentials may be exposed")
		}
	}

	raw, missing := expandEnv(raw)
	cfg := Default()
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("config references unset environment variables: %s", strings.Join(missing, ", "))
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func expandEnv(raw []byte) ([]byte, []string) {
	var missing []string
	seen := make(map[string]bool)
	out := placeholderRE.ReplaceAllStringFunc(string(raw), func(match string) string {
		sub := placeholderRE.FindStringSubmatch(match)
		name := sub[1]
		if name == "" {
			name = sub[2]
		}
		value, ok := os.LookupEnv(name)
		if !ok {
			if !seen[name] {
				seen[name] = true
				missing = append(missing, name)
			}
			return ""
		}
		return value
	})
	return []byte(out), missing
}
