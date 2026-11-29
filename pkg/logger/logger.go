// Package logger configures the process-wide zerolog logger.
package logger

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/rs/zerolog/pkgerrors"
	"gopkg.in/natefinch/lumberjack.v2"
)

// Config controls logger construction.
type Config struct {
	ConsoleLoggingEnabled bool
	EncodeLogsAsJSON      bool
	FileLoggingEnabled    bool
	LogLevel              zerolog.Level
	Directory             string
	Filename              string
	MaxSize               int
	MaxBackups            int
	MaxAge                int
}

// Logger is a thin wrapper around zerolog.Logger.
type Logger struct {
	*zerolog.Logger
}

// Configure builds the global logger and returns a handle for callers that
// need an explicit logger instance.
func Configure(cfg Config) (*Logger, error) {
	var writers []io.Writer
	if cfg.ConsoleLoggingEnabled {
		writers = append(writers, newConsoleWriter(os.Stderr))
	}
	if cfg.FileLoggingEnabled {
		fw, err := newRollingFile(cfg)
		if err != nil {
			return nil, err
		}
		if cfg.EncodeLogsAsJSON {
			writers = append(writers, fw)
		} else {
			writers = append(writers, newConsoleWriter(fw))
		}
	}
	if len(writers) == 0 {
		writers = append(writers, io.Discard)
	}

	zerologGlobalConfiguration()
	l := zerolog.New(io.MultiWriter(writers...)).
		Level(cfg.LogLevel).
		With().
		Caller().
		Timestamp().
		Logger()
	log.Logger = l

	return &Logger{Logger: &l}, nil
}

func newConsoleWriter(w io.Writer) zerolog.ConsoleWriter {
	return zerolog.ConsoleWriter{
		Out:        w,
		NoColor:    true,
		TimeFormat: time.RFC3339Nano,
		FormatLevel: func(i any) string {
			return strings.ToUpper(fmt.Sprintf("| %-6s|", i))
		},
		FormatMessage:    func(i any) string { return fmt.Sprintf("%s |", i) },
		FormatFieldName:  func(i any) string { return fmt.Sprintf("%s=", i) },
		FormatFieldValue: func(i any) string { return fmt.Sprintf("%s", i) },
	}
}

func newRollingFile(cfg Config) (io.Writer, error) {
	if err := os.MkdirAll(cfg.Directory, 0o755); err != nil {
		return nil, fmt.Errorf("create log directory %q: %w", cfg.Directory, err)
	}
	return &lumberjack.Logger{
		Filename:   filepath.Join(cfg.Directory, cfg.Filename),
		MaxBackups: cfg.MaxBackups,
		MaxSize:    cfg.MaxSize,
		MaxAge:     cfg.MaxAge,
		LocalTime:  true,
	}, nil
}

func zerologGlobalConfiguration() {
	zerolog.CallerMarshalFunc = func(_ uintptr, file string, line int) string {
		short := file
		for i := len(file) - 1; i > 0; i-- {
			if file[i] == '/' {
				short = file[i+1:]
				break
			}
		}
		return short + ":" + fmt.Sprint(line)
	}
	zerolog.TimeFieldFormat = time.RFC3339Nano
	zerolog.MessageFieldName = "m"
	zerolog.CallerFieldName = "c"
	zerolog.ErrorStackMarshaler = pkgerrors.MarshalStack
}
