//go:build !unix

package main

import (
	"context"

	"github.com/indrora/superfund/internal/app"
)

// watchReload does nothing where there is no SIGHUP (Windows). Use
// `functl config reload` instead once it exists (M2).
func watchReload(context.Context, *app.App) {}
