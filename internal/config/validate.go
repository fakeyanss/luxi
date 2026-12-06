package config

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/fakeyanss/luxi/internal/contracts"
	"github.com/rs/zerolog/log"
)

var dnsLabelRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

// normalizeVirtualHostDomains validates the virtual-host allowlist and stores
// the normalized form (lowercase, no trailing dot) back into the config. An
// empty allowlist leaves path-style addressing as the only accepted form.
func normalizeVirtualHostDomains(domains []string) ([]string, error) {
	out := make([]string, 0, len(domains))
	seen := make(map[string]bool, len(domains))
	for _, raw := range domains {
		domain := strings.ToLower(strings.TrimSpace(raw))
		domain = strings.TrimSuffix(domain, ".")
		if domain == "" {
			return nil, errors.New("server.virtual_host_domains contains an empty domain")
		}
		if len(domain) > 253 {
			return nil, fmt.Errorf("server.virtual_host_domains domain %q is too long", raw)
		}
		for _, label := range strings.Split(domain, ".") {
			if !dnsLabelRE.MatchString(label) {
				return nil, fmt.Errorf("server.virtual_host_domains domain %q is not a valid DNS name", raw)
			}
		}
		if seen[domain] {
			return nil, fmt.Errorf("duplicate server.virtual_host_domains domain %q", domain)
		}
		seen[domain] = true
		out = append(out, domain)
	}
	return out, nil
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
	if err := validateRateRules(c.Server.RateLimit); err != nil {
		return err
	}
	domains, err := normalizeVirtualHostDomains(c.Server.VirtualHostDomains)
	if err != nil {
		return err
	}
	c.Server.VirtualHostDomains = domains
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
			if err := contracts.ValidateBucketName(bucket); err != nil {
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
		if err := contracts.ValidateBucketName(mount.Name); err != nil {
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
			if err := contracts.ValidateBucketName(strings.Trim(mount.Target, "/")); err != nil {
				return fmt.Errorf("mount %q provider target must be an upstream bucket name: %w", mount.Name, err)
			}
			continue
		}
		switch mount.Backend {
		case "local", "nfs":
			base := filepath.Base(filepath.Clean(mount.Target))
			if err := contracts.ValidateBucketName(base); err != nil {
				return fmt.Errorf("mount %q target directory name is not a valid bucket: %w", mount.Name, err)
			}
		case "s3":
			if c.Backends.S3 == nil {
				return fmt.Errorf("mount %q references s3 backend but backends.s3 is not configured", mount.Name)
			}
			if err := contracts.ValidateBucketName(strings.TrimPrefix(mount.Target, "/")); err != nil {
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

// validateRateRules rejects partially specified rules; a zero rate means the
// rule is off, so it must not carry a burst either.
func validateRateRules(r RateLimitConfig) error {
	check := func(scope, name string, rule RateRule) error {
		if rule.RPS < 0 || rule.Burst < 0 {
			return fmt.Errorf("server.rate_limit.%s%s: rps and burst must not be negative", scope, name)
		}
		if rule.RPS == 0 && rule.Burst > 0 {
			return fmt.Errorf("server.rate_limit.%s%s: burst requires a positive rps", scope, name)
		}
		return nil
	}
	if err := check("", "global", r.Global); err != nil {
		return err
	}
	for name, rule := range r.Buckets {
		if err := check("buckets.", name, rule); err != nil {
			return err
		}
	}
	for name, rule := range r.Backends {
		if err := check("backends.", name, rule); err != nil {
			return err
		}
	}
	return nil
}
