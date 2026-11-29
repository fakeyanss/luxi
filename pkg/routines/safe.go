// Package routines contains small goroutine helpers used by the service.
package routines

import (
	"fmt"
	"runtime/debug"

	"github.com/rs/zerolog/log"
)

// GoSafe runs fn in a goroutine and recovers panics.
func GoSafe(fn func()) {
	go RunSafe(fn)
}

// RunSafe runs fn and recovers panics.
func RunSafe(fn func()) {
	defer Recover()
	fn()
}

// Recover logs panics and runs optional cleanup functions.
func Recover(cleanups ...func()) {
	for _, cleanup := range cleanups {
		cleanup()
	}
	if p := recover(); p != nil {
		log.Error().Str("panic", fmt.Sprint(p)).Str("stack", string(debug.Stack())).Msg("recovered panic")
	}
}
