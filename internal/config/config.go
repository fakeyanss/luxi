// Package config loads and validates the gateway configuration.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/fakeyanss/luxi/conf"
	"github.com/fakeyanss/luxi/internal/domain"
	"github.com/rs/zerolog"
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
	Addr           string        `yaml:"addr"`
	ReadTimeout    string        `yaml:"read_timeout"`
	WriteTimeout   string        `yaml:"write_timeout"`
	MaxBodySize    int64         `yaml:"max_body_size"`
	SkipAuth       bool          `yaml:"skip_auth"`
	MetricsEnabled bool          `yaml:"metrics_enabled"`
	PprofEnabled   bool          `yaml:"pprof_enabled"`
	ReadTimeoutD   time.Duration `yaml:"-"`
	WriteTimeoutD  time.Duration `yaml:"-"`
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

// validateProviderSpec enforces per-type credential requirements at startup.
func validateProviderSpec(name string, p ProviderSpec) error {
	if !isSupportedProviderType(p.Type) {
		return fmt.Errorf("provider %q has unsupported type %q (supported: %s)", name, p.Type,
			strings.Join(SupportedProviderTypes(), ", "))
	}
	switch p.Type {
	case "azure":
		if p.AccountName == "" || p.AccountKey == "" {
			return fmt.Errorf("provider %q (azure) requires account_name and account_key", name)
		}
	case "gcs":
		// Credentials come from a file, an inline JSON blob, or ADC. A project
		// id is only required for bucket creation/listing.
	default:
		if p.AccessKey == "" || p.SecretKey == "" {
			return fmt.Errorf("provider %q (%s) requires access_key and secret_key", name, p.Type)
		}
	}
	switch p.Type {
	case "oss", "tos", "bos", "minio", "ceph":
		if p.Endpoint == "" && p.Type != "oss" {
			return fmt.Errorf("provider %q (%s) requires endpoint", name, p.Type)
		}
	}
	if p.Type == "oss" && p.Region == "" {
		return fmt.Errorf("provider %q (oss) requires region", name)
	}
	if p.Type == "tos" && p.Region == "" {
		return fmt.Errorf("provider %q (tos) requires region", name)
	}
	return nil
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

// Validate enforces fail-fast startup invariants from the design document.
func (c *Config) Validate() error {
	if c == nil {
		return errors.New("nil config")
	}
	if c.Server.Addr == "" {
		return errors.New("server.addr is required")
	}
	var err error
	if c.Server.ReadTimeoutD, err = parseDuration(c.Server.ReadTimeout, 30*time.Second); err != nil {
		return fmt.Errorf("server.read_timeout: %w", err)
	}
	if c.Server.WriteTimeoutD, err = parseDuration(c.Server.WriteTimeout, 30*time.Second); err != nil {
		return fmt.Errorf("server.write_timeout: %w", err)
	}
	if c.Server.MaxBodySize <= 0 {
		c.Server.MaxBodySize = defaultMaxBody
	}
	if c.Server.SkipAuth {
		log.Warn().Msg("server.skip_auth is enabled: signature verification is disabled")
	}
	if _, err := c.Backends.NFS.ParseNFS(); err != nil {
		return err
	}

	if len(c.Identities) == 0 {
		return errors.New("at least one identity is required")
	}
	seenAK := make(map[string]bool, len(c.Identities))
	for _, id := range c.Identities {
		if id.AccessKey == "" || id.SecretKey == "" {
			return errors.New("identity access_key and secret_key are required")
		}
		if seenAK[id.AccessKey] {
			return fmt.Errorf("duplicate identity access_key %q", id.AccessKey)
		}
		seenAK[id.AccessKey] = true
		if len(id.AllowedBuckets) == 0 {
			return fmt.Errorf("identity %q must declare allowed_buckets", id.AccessKey)
		}
		for _, bucket := range id.AllowedBuckets {
			if bucket == "*" {
				continue
			}
			if err := domain.ValidateBucketName(bucket); err != nil {
				return fmt.Errorf("identity %q has invalid bucket %q: %w", id.AccessKey, bucket, err)
			}
		}
	}

	seenProvider := make(map[string]bool, len(c.Providers))
	for name, spec := range c.Providers {
		if name == "" || strings.ContainsAny(name, ":/") {
			return fmt.Errorf("invalid provider name %q", name)
		}
		if seenProvider[name] {
			return fmt.Errorf("duplicate provider %q", name)
		}
		seenProvider[name] = true
		if err := validateProviderSpec(name, spec); err != nil {
			return err
		}
	}

	seenMount := make(map[string]bool, len(c.Mounts))
	for _, mount := range c.Mounts {
		if err := domain.ValidateBucketName(mount.Name); err != nil {
			return fmt.Errorf("mount name %q: %w", mount.Name, err)
		}
		if seenMount[mount.Name] {
			return fmt.Errorf("duplicate mount bucket %q", mount.Name)
		}
		seenMount[mount.Name] = true
		if mount.Target == "" {
			return fmt.Errorf("mount %q has no target", mount.Name)
		}
		if mount.Backend != "" && mount.Provider != "" {
			return fmt.Errorf("mount %q declares both backend and provider", mount.Name)
		}
		if mount.Backend == "" && mount.Provider == "" {
			return fmt.Errorf("mount %q declares neither backend nor provider", mount.Name)
		}
		switch mount.Mode {
		case "ro", "rw":
		default:
			return fmt.Errorf("mount %q has invalid mode %q (want ro or rw)", mount.Name, mount.Mode)
		}
		if mount.Provider != "" {
			if _, ok := c.Providers[mount.Provider]; !ok {
				return fmt.Errorf("mount %q references unknown provider %q", mount.Name, mount.Provider)
			}
			if err := domain.ValidateBucketName(strings.Trim(mount.Target, "/")); err != nil {
				return fmt.Errorf("mount %q provider target must be an upstream bucket name: %w", mount.Name, err)
			}
			continue
		}
		switch mount.Backend {
		case "local", "nfs":
			base := filepath.Base(filepath.Clean(mount.Target))
			if err := domain.ValidateBucketName(base); err != nil {
				return fmt.Errorf("mount %q target directory name is not a valid bucket: %w", mount.Name, err)
			}
		case "s3":
			if c.Backends.S3 == nil {
				return fmt.Errorf("mount %q references s3 backend but backends.s3 is not configured", mount.Name)
			}
			if err := domain.ValidateBucketName(strings.TrimPrefix(mount.Target, "/")); err != nil {
				return fmt.Errorf("mount %q s3 target must be an upstream bucket name: %w", mount.Name, err)
			}
		case "webdav":
			if c.Backends.WebDAV == nil {
				return fmt.Errorf("mount %q references webdav backend but backends.webdav is not configured", mount.Name)
			}
		default:
			return fmt.Errorf("mount %q references unknown backend %q", mount.Name, mount.Backend)
		}
	}

	if c.Dynamic.Enabled {
		if c.Dynamic.Backend != "" && c.Dynamic.Provider != "" {
			return errors.New("dynamic declares both backend and provider")
		}
		if c.Dynamic.Backend == "" && c.Dynamic.Provider == "" {
			return errors.New("dynamic declares neither backend nor provider")
		}
		if c.Dynamic.Provider != "" {
			if _, ok := c.Providers[c.Dynamic.Provider]; !ok {
				return fmt.Errorf("dynamic references unknown provider %q", c.Dynamic.Provider)
			}
		} else {
			switch c.Dynamic.Backend {
			case "local", "nfs":
				if c.Dynamic.Root == "" {
					return errors.New("dynamic.root is required when dynamic is enabled")
				}
			case "s3":
				if c.Backends.S3 == nil {
					return errors.New("dynamic backend s3 requires backends.s3 configuration")
				}
			case "webdav":
				if c.Backends.WebDAV == nil {
					return errors.New("dynamic backend webdav requires backends.webdav configuration")
				}
				if c.Dynamic.Root == "" {
					return errors.New("dynamic.root is required for the webdav backend")
				}
			default:
				return fmt.Errorf("dynamic backend %q is not supported", c.Dynamic.Backend)
			}
		}
	}
	return nil
}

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
