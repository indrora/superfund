//go:build !unix

package main

import (
	"context"

	"github.com/indrora/superfund/internal/app"
)

// watchReload does nothing where there is no SIGHUP (Windows). Use
// `ssh ... functl config reload` instead.
func watchReload(context.Context, *app.App) {}
