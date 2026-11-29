package app

import (
	"flag"
	"fmt"
	"os"
)

// Version is overridden at build time with -ldflags "-X ...Version=...".
var Version = "dev"

// Settings are command-line settings.
type Settings struct {
	ConfigPath  string
	ShowVersion bool
}

func parseSettings(args []string) (Settings, error) {
	fs := flag.NewFlagSet("luxi", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var s Settings
	defaultPath := os.Getenv("LUXI_CONFIG")
	if defaultPath == "" {
		defaultPath = "embedded"
	}
	fs.StringVar(&s.ConfigPath, "c", defaultPath, "config file path, or 'embedded' for the shipped config")
	fs.BoolVar(&s.ShowVersion, "v", false, "print version and exit")
	if err := fs.Parse(args); err != nil {
		return s, err
	}
	if fs.NArg() > 0 {
		return s, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	return s, nil
}
