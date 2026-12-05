package main

import (
	"fmt"
	"os"

	"github.com/fakeyanss/luxi/internal/app"
	"github.com/rs/zerolog/log"
)

func main() {
	if err := app.Main(os.Args[1:]); err != nil {
		log.Error().Err(err).Msg("luxi exited with error")
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
