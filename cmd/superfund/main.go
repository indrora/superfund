// Command superfund is a git server for throwing things onto the internet.
// See docs/DESIGN.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"charm.land/log/v2"
	"github.com/indrora/superfund/internal/app"
	"github.com/indrora/superfund/internal/config"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "superfund:", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		cfgPath   = flag.String("config", "config.toml", "path to config.toml")
		logLevel  = flag.String("log-level", "info", "debug, info, warn or error")
		logFormat = flag.String("log-format", "text", "text, logfmt or json")
		checkOnly = flag.Bool("check", false, "validate the config and exit")
	)
	flag.Parse()
	if flag.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %v", flag.Args())
	}

	logger, err := newLogger(*logLevel, *logFormat)
	if err != nil {
		return err
	}
	log.SetDefault(logger)
	// zoekt logs through log/slog, chattily (a line per shard). Route it
	// through our logger, warnings and up only.
	zl := logger.WithPrefix("zoekt")
	zl.SetLevel(max(log.WarnLevel, logger.GetLevel()))
	slog.SetDefault(slog.New(zl))

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	if *checkOnly {
		fmt.Printf("%s: ok\n", cfg.Path)
		return nil
	}
	logger.Info("starting", "config", cfg.Path, "name", cfg.Server.Name)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	a, err := app.New(cfg, logger)
	if err != nil {
		return err
	}
	watchReload(ctx, a) // SIGHUP on Unix; a no-op on Windows

	runErr := a.Run(ctx)
	logger.Info("shutting down")
	closeErr := a.Close()
	return errors.Join(runErr, closeErr)
}

func newLogger(level, format string) (*log.Logger, error) {
	lvl, err := log.ParseLevel(level)
	if err != nil {
		return nil, fmt.Errorf("-log-level: %w", err)
	}
	var f log.Formatter
	switch format {
	case "text":
		f = log.TextFormatter
	case "logfmt":
		f = log.LogfmtFormatter
	case "json":
		f = log.JSONFormatter
	default:
		return nil, fmt.Errorf("-log-format: want text, logfmt or json, not %q", format)
	}
	return log.NewWithOptions(os.Stderr, log.Options{
		Level:           lvl,
		Formatter:       f,
		ReportTimestamp: true,
	}), nil
}
