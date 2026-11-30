package app

import (
	"sync"

	"github.com/fakeyanss/luxi/internal/api"
	"github.com/fakeyanss/luxi/internal/config"
)

var reloadMu sync.Mutex

// reloadConfig rebuilds the full dependency graph from disk and atomically
// swaps it into the running HTTP handler. A failed reload leaves the previous
// configuration serving traffic.
func reloadConfig(path string, handler *api.Handler) error {
	reloadMu.Lock()
	defer reloadMu.Unlock()

	cfg, err := config.Load(path)
	if err != nil {
		return err
	}
	deps, err := buildAPI(cfg)
	if err != nil {
		return err
	}
	handler.Update(deps)
	return nil
}
