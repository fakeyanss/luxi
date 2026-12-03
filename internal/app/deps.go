package app

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/fakeyanss/luxi/internal/api"
	"github.com/fakeyanss/luxi/internal/auth"
	"github.com/fakeyanss/luxi/internal/backend/local"
	"github.com/fakeyanss/luxi/internal/backend/nfs"
	s3backend "github.com/fakeyanss/luxi/internal/backend/s3"
	"github.com/fakeyanss/luxi/internal/backend/webdav"
	"github.com/fakeyanss/luxi/internal/config"
	"github.com/fakeyanss/luxi/internal/contracts"
	"github.com/fakeyanss/luxi/internal/namespace"
	"github.com/fakeyanss/luxi/internal/observability"
	"github.com/fakeyanss/luxi/internal/providers"
	"github.com/fakeyanss/luxi/pkg/logger"
	"github.com/rs/zerolog/log"
)

func configureLogger(o config.LogOptions) (*logger.Logger, error) {
	return logger.Configure(logger.Config{
		ConsoleLoggingEnabled: o.Console,
		EncodeLogsAsJSON:      o.JSON,
		FileLoggingEnabled:    o.Name != "",
		LogLevel:              o.Level,
		Directory:             o.Dir,
		Filename:              o.Name,
		MaxSize:               o.MaxSize,
		MaxBackups:            o.Backups,
		MaxAge:                o.MaxAge,
	})
}

// DefaultRegion is advertised in SigV4 credential scopes. The local backend
// does not care about region, but clients do.
const DefaultRegion = "us-east-1"

func buildAPI(cfg *config.Config) (api.Dependencies, error) {
	logOpts, err := cfg.ParseLog()
	if err != nil {
		return api.Dependencies{}, err
	}
	logger, err := configureLogger(logOpts)
	if err != nil {
		return api.Dependencies{}, err
	}

	resolver, err := buildResolver(cfg)
	if err != nil {
		return api.Dependencies{}, err
	}
	return api.Dependencies{
		Config:    cfg,
		Resolver:  resolver,
		Auth:      auth.NewVerifier(cfg, DefaultRegion),
		AccessLog: observability.NewAccessLogger(*logger.Logger),
		Metrics:   observability.NewMetrics(),
		Version:   Version,
	}, nil
}

// constructCtx is used only while SDK clients are built. Per-request contexts
// come from the HTTP handler; no long-lived operation is tied to this one.
var constructCtx = context.Background()

func buildResolver(cfg *config.Config) (*namespace.Resolver, error) {
	var dynamic *namespace.Dynamic
	if cfg.Dynamic.Enabled {
		backend, err := buildDynamicBackend(constructCtx, cfg)
		if err != nil {
			return nil, fmt.Errorf("initialize dynamic backend: %w", err)
		}
		dynamic = &namespace.Dynamic{
			Backend:           backend,
			BackendName:       cfg.Dynamic.BackendName(),
			AllowDeleteBucket: cfg.Dynamic.AllowDeleteBucket,
		}
		log.Info().Str("backend", cfg.Dynamic.BackendName()).Msg("dynamic namespace ready")
	}

	mounts := make([]namespace.Mount, 0, len(cfg.Mounts))
	for _, m := range cfg.Mounts {
		backend, bucket, target, err := buildMountBackend(constructCtx, cfg, m)
		if err != nil {
			return nil, fmt.Errorf("initialize mount %q: %w", m.Name, err)
		}
		mounts = append(mounts, namespace.Mount{
			Name:        m.Name,
			Backend:     backend,
			BackendName: m.BackendName(),
			Bucket:      bucket,
			Mode:        m.Mode,
		})
		log.Info().Str("bucket", m.Name).Str("backend", m.BackendName()).Str("target", target).Str("mode", m.Mode).Msg("static mount ready")
	}
	return namespace.New(mounts, dynamic), nil
}

func buildDynamicBackend(ctx context.Context, cfg *config.Config) (contracts.StorageBackend, error) {
	if cfg.Dynamic.Provider != "" {
		spec, ok := cfg.Providers[cfg.Dynamic.Provider]
		if !ok {
			return nil, fmt.Errorf("unknown dynamic provider %q", cfg.Dynamic.Provider)
		}
		return providers.New(ctx, spec)
	}
	switch cfg.Dynamic.Backend {
	case "local":
		b, err := local.New(cfg.Dynamic.Root)
		if err != nil {
			return nil, err
		}
		log.Info().Str("root", b.Root()).Msg("filesystem dynamic root ready")
		return b, nil
	case "nfs":
		opts, err := cfg.Backends.NFS.ParseNFS()
		if err != nil {
			return nil, err
		}
		b, err := nfs.New(cfg.Dynamic.Root, opts)
		if err != nil {
			return nil, err
		}
		log.Info().Str("root", b.Root()).Int("retries", opts.Retries).Msg("NFS dynamic root ready")
		return b, nil
	case "s3":
		return s3backend.New(*cfg.Backends.S3)
	case "webdav":
		endpoint := strings.TrimRight(cfg.Backends.WebDAV.Endpoint, "/") + "/" + strings.Trim(cfg.Dynamic.Root, "/")
		return webdav.New(endpoint, cfg.Backends.WebDAV.Username, cfg.Backends.WebDAV.Password)
	default:
		return nil, fmt.Errorf("unknown dynamic backend %q", cfg.Dynamic.Backend)
	}
}

func buildMountBackend(ctx context.Context, cfg *config.Config, m config.MountConfig) (contracts.StorageBackend, string, string, error) {
	if m.Provider != "" {
		spec, ok := cfg.Providers[m.Provider]
		if !ok {
			return nil, "", "", fmt.Errorf("unknown provider %q", m.Provider)
		}
		b, err := providers.New(ctx, spec)
		if err != nil {
			return nil, "", "", err
		}
		bucket := strings.Trim(m.Target, "/")
		return b, bucket, bucket, nil
	}
	switch m.Backend {
	case "local":
		abs, err := filepath.Abs(m.Target)
		if err != nil {
			return nil, "", "", err
		}
		b, err := local.New(filepath.Dir(abs))
		if err != nil {
			return nil, "", "", err
		}
		return b, filepath.Base(abs), abs, nil
	case "nfs":
		abs, err := filepath.Abs(m.Target)
		if err != nil {
			return nil, "", "", err
		}
		opts, err := cfg.Backends.NFS.ParseNFS()
		if err != nil {
			return nil, "", "", err
		}
		b, err := nfs.New(filepath.Dir(abs), opts)
		if err != nil {
			return nil, "", "", err
		}
		return b, filepath.Base(abs), abs, nil
	case "s3":
		b, err := s3backend.New(*cfg.Backends.S3)
		if err != nil {
			return nil, "", "", err
		}
		bucket := strings.TrimPrefix(m.Target, "/")
		return b, bucket, bucket, nil
	case "webdav":
		b, err := webdav.New(cfg.Backends.WebDAV.Endpoint, cfg.Backends.WebDAV.Username, cfg.Backends.WebDAV.Password)
		if err != nil {
			return nil, "", "", err
		}
		bucket := strings.Trim(m.Target, "/")
		return b, bucket, bucket, nil
	default:
		return nil, "", "", fmt.Errorf("unknown mount backend %q", m.Backend)
	}
}
