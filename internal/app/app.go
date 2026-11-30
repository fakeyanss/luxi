// Package app wires configuration, backends and the HTTP server together.
package app

import (
	"fmt"
	"net/http"

	"github.com/fakeyanss/luxi/internal/api"
	"github.com/fakeyanss/luxi/internal/config"
	"github.com/rs/zerolog/log"
)

// Main runs the gateway process.
func Main(args []string) error {
	settings, err := parseSettings(args)
	if err != nil {
		return err
	}
	if settings.ShowVersion {
		fmt.Println(Version)
		return nil
	}

	cfg, err := config.Load(settings.ConfigPath)
	if err != nil {
		return err
	}
	deps, err := buildAPI(cfg)
	if err != nil {
		return err
	}

	handler := api.NewHandler(deps)
	srv := &http.Server{
		Addr:              cfg.Server.Addr,
		Handler:           handler,
		ReadTimeout:       cfg.Server.ReadTimeoutD,
		WriteTimeout:      cfg.Server.WriteTimeoutD,
		ReadHeaderTimeout: cfg.Server.ReadTimeoutD,
	}
	log.Info().
		Str("addr", cfg.Server.Addr).
		Bool("skip_auth", cfg.Server.SkipAuth).
		Int64("max_body_size", cfg.Server.MaxBodySize).
		Msg("luxi gateway starting")
	return serve(srv, func() {
		if err := reloadConfig(settings.ConfigPath, handler); err != nil {
			log.Error().Err(err).Msg("configuration reload failed; keeping previous configuration")
			return
		}
		log.Info().Msg("configuration reloaded")
	})
}
