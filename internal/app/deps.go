package app

import (
	"fmt"
	"path/filepath"

	"github.com/fakeyanss/luxi/internal/api"
	"github.com/fakeyanss/luxi/internal/auth"
	"github.com/fakeyanss/luxi/internal/backend/local"
	"github.com/fakeyanss/luxi/internal/config"
	"github.com/fakeyanss/luxi/internal/namespace"
	"github.com/fakeyanss/luxi/internal/observability"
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
		Version:   Version,
	}, nil
}

func buildResolver(cfg *config.Config) (*namespace.Resolver, error) {
	var dynamic *namespace.Dynamic
	if cfg.Dynamic.Enabled {
		backend, err := local.New(cfg.Dynamic.Root)
		if err != nil {
			return nil, fmt.Errorf("initialize dynamic backend: %w", err)
		}
		dynamic = &namespace.Dynamic{
			Backend:           backend,
			BackendName:       cfg.Dynamic.Backend,
			AllowDeleteBucket: cfg.Dynamic.AllowDeleteBucket,
		}
		log.Info().Str("root", backend.Root()).Msg("dynamic namespace ready")
	}

	mounts := make([]namespace.Mount, 0, len(cfg.Mounts))
	for _, m := range cfg.Mounts {
		abs, err := filepath.Abs(m.Target)
		if err != nil {
			return nil, fmt.Errorf("resolve mount %q target: %w", m.Name, err)
		}
		root := filepath.Dir(abs)
		bucket := filepath.Base(abs)
		backend, err := local.New(root)
		if err != nil {
			return nil, fmt.Errorf("initialize mount %q: %w", m.Name, err)
		}
		mounts = append(mounts, namespace.Mount{
			Name:        m.Name,
			Backend:     backend,
			BackendName: m.Backend,
			Bucket:      bucket,
			Mode:        m.Mode,
		})
		log.Info().Str("bucket", m.Name).Str("target", abs).Str("mode", m.Mode).Msg("static mount ready")
	}
	return namespace.New(mounts, dynamic), nil
}
