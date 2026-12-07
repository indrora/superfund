//go:build unix

package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/indrora/superfund/internal/app"
)

// watchReload reloads the config on SIGHUP until ctx is done.
func watchReload(ctx context.Context, a *app.App) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGHUP)
	go func() {
		defer signal.Stop(ch)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ch:
				a.Log.Info("SIGHUP received; reloading configuration")
				if err := a.Reload(); err != nil {
					a.Log.Error("reload failed; keeping the current configuration", "err", err)
				}
			}
		}
	}()
}
