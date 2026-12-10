// Package app wires Superfund's components together and owns their
// lifecycle: open everything in dependency order, run background loops, apply
// config reloads, and shut down in reverse order.
package app

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"charm.land/log/v2"
	"github.com/indrora/superfund/internal/archive"
	"github.com/indrora/superfund/internal/config"
	"github.com/indrora/superfund/internal/drain"
	"github.com/indrora/superfund/internal/events"
	"github.com/indrora/superfund/internal/functl"
	"github.com/indrora/superfund/internal/githost"
	"golang.org/x/crypto/ssh"

	"github.com/indrora/superfund/internal/hooks"
	"github.com/indrora/superfund/internal/keys"
	"github.com/indrora/superfund/internal/mirror"
	"github.com/indrora/superfund/internal/repo"
	"github.com/indrora/superfund/internal/search"
	"github.com/indrora/superfund/internal/sshd"
	"github.com/indrora/superfund/internal/store"
	"github.com/indrora/superfund/internal/web"
	"golang.org/x/crypto/acme/autocert"
)

// Background loop intervals.
const (
	gcInterval    = 10 * time.Minute
	purgeInterval = time.Hour
)

// shutdownGrace is how long open SSH sessions and HTTP requests each get to
// finish on shutdown. A variable so tests can shorten it.
var shutdownGrace = 10 * time.Second

// App is a running Superfund instance.
type App struct {
	Log     *log.Logger
	Store   *store.Store
	Events  *events.Log
	Bus     *events.Bus
	Repos   *repo.Manager
	Keys    *keys.File
	Git     *githost.Service
	SSH     *sshd.Server
	Web     *web.Server
	Search  *search.Service
	Mirrors *mirror.Service
	Hooks   *hooks.Service
	Functl  *functl.Functl

	archives *archive.Cache

	started time.Time

	cfg    atomic.Pointer[config.Config]
	admins atomic.Pointer[keys.Set]

	reloadMu sync.Mutex
	wg       sync.WaitGroup
	// httpActive counts web requests in progress (trackHTTP).
	httpActive drain.Tracker
}

// New opens the data root, database, keyfile and repo manager, and
// reconciles repos on disk with the database and config. On error, anything
// already opened is closed.
func New(cfg *config.Config, logger *log.Logger) (a *App, err error) {
	if cfg == nil {
		return nil, errors.New("app: nil config")
	}
	if logger == nil {
		logger = log.Default()
	}
	a = &App{Log: logger, started: time.Now()}
	a.cfg.Store(cfg)
	defer func() {
		if err != nil {
			_ = a.Close()
		}
	}()

	admins, err := keys.SetFromLines(cfg.Server.AdminKeys)
	if err != nil {
		return nil, fmt.Errorf("server.admin_keys: %w", err)
	}
	a.admins.Store(admins)

	if err := os.MkdirAll(cfg.Repos.Root, 0o750); err != nil {
		return nil, fmt.Errorf("data root: %w", err)
	}
	// Badger locks its directory, so a second instance on the same root fails
	// here instead of corrupting anything.
	if a.Store, err = store.Open(filepath.Join(cfg.Repos.Root, "db"), logger); err != nil {
		return nil, err
	}
	if a.Repos, err = repo.NewManager(cfg.Repos.Root, a.Store, logger.WithPrefix("repo")); err != nil {
		return nil, err
	}
	a.Events = events.NewLog(a.Store, cfg.Log.Retention.D(), a.showInGlobalLog)
	a.Bus = events.NewBus(a.Events, logger.WithPrefix("events"))

	if a.Keys, err = keys.OpenFile(cfg.Repos.Keyfile, logger.WithPrefix("keys")); err != nil {
		return nil, err
	}

	if err := a.reconcile(cfg); err != nil {
		return nil, err
	}

	a.Git = &githost.Service{Repos: a.Repos, Bus: a.Bus, Log: logger.WithPrefix("git")}
	a.Search, err = search.New(search.Options{
		Dir:    filepath.Join(cfg.Repos.Root, "index"),
		Repos:  a.Repos,
		Store:  a.Store,
		Bus:    a.Bus,
		Config: a.Config,
		Log:    logger.WithPrefix("search"),
	})
	if err != nil {
		return nil, err
	}
	a.Mirrors, err = mirror.New(mirror.Options{
		Repos:  a.Repos,
		Store:  a.Store,
		Bus:    a.Bus,
		Config: a.Config,
		Log:    logger.WithPrefix("mirror"),
	})
	if err != nil {
		return nil, err
	}
	// Fails startup if hooks.user can't be honored (§9.4).
	a.Hooks, err = hooks.New(hooks.Options{
		Repos:  a.Repos,
		Bus:    a.Bus,
		Config: a.Config,
		Log:    logger.WithPrefix("hooks"),
	})
	if err != nil {
		return nil, err
	}
	a.archives, err = archive.NewCache(a.Repos.ArchiveCacheDir(), a.Repos.TmpDir(),
		func() int64 { return int64(a.Config().Cache.ArchiveMax) }, logger.WithPrefix("archive"))
	if err != nil {
		return nil, err
	}
	a.Functl = functl.New(functl.Backend{
		Repos:   a.Repos,
		Keys:    a.Keys,
		Admins:  a.Admins,
		Events:  a.Events,
		Bus:     a.Bus,
		Store:   a.Store,
		Config:  a.Config,
		Reload:  a.Reload,
		Started: a.started,
		Log:     logger.WithPrefix("functl"),
		Search:  a.Search,
		Mirrors: a.Mirrors,
		Hooks:   a.Hooks,
		// Non-admins change a repository with functl only if they may push to it.
		CanPush: a.Git.CanPush,
		// functl flushes archives itself, so it reports only once they are gone.
		Archives: a.archives,
	})
	a.SSH, err = sshd.New(sshd.Options{
		Git:    a.Git,
		Keys:   func() *keys.Set { return a.Keys.Set() },
		Admins: a.Admins,
		Config: a.Config,
		Log:    logger.WithPrefix("ssh"),
		Functl: a.Functl.Run,
	})
	if err != nil {
		return nil, err
	}
	a.Web, err = web.New(web.Options{
		Repos:    a.Repos,
		Git:      a.Git,
		Events:   a.Events,
		Store:    a.Store,
		Archives: a.archives,
		Search:   a.Search,
		MirrorInfo: func(name string) (web.MirrorInfo, bool) {
			st, err := a.Mirrors.MirrorStatus(name)
			if err != nil {
				return web.MirrorInfo{}, false
			}
			mi := web.MirrorInfo{Upstream: st.Config.Upstream, LastSync: st.State.LastSuccess,
				Status: string(st.Sync), Reason: st.Reason}
			if a.Search != nil {
				ix := a.Search.IndexStatus(name)
				mi.Indexed, mi.Indexing = ix.Last.IndexedAt, ix.Queue
			}
			return mi, true
		},
		// A commit signature is "verified" when it's made by a key that
		// may push here: the keys file or an admin key.
		TrustedKey: func(pub ssh.PublicKey) (string, bool) {
			if k, ok := a.Keys.Set().Lookup(pub); ok {
				return k.Name(), true
			}
			if k, ok := a.Admins().Lookup(pub); ok {
				return k.Name(), true
			}
			return "", false
		},
		Config: a.Config,
		Log:    logger.WithPrefix("web"),
	})
	if err != nil {
		return nil, err
	}
	logger.Info("ready",
		"root", cfg.Repos.Root,
		"keys", a.Keys.Set().Len(),
		"admins", admins.Len(),
		"mirrors", len(cfg.Repos.Mirror))
	if len(cfg.Repos.PushMirror) > 0 { // chain-push (§13)
		logger.Warn("repos.push_mirror is configured but chain-push is not implemented yet; ignoring it",
			"count", len(cfg.Repos.PushMirror))
	}
	return a, nil
}

// Config returns the current config. Treat it as read-only.
func (a *App) Config() *config.Config { return a.cfg.Load() }

// Admins returns the current admin key set.
func (a *App) Admins() *keys.Set { return a.admins.Load() }

// showInGlobalLog is the events.GlobalLogPolicy: a repo's events go to the
// global log if its effective global_log setting is on. Unknown repos (e.g.
// one just deleted) stay out of the global log.
func (a *App) showInGlobalLog(name string) bool {
	if a.Repos == nil {
		return false
	}
	meta, err := a.Repos.Get(name)
	return err == nil && meta.ShowInGlobalLog()
}

func mirrorNames(cfg *config.Config) []string {
	out := make([]string, 0, len(cfg.Repos.Mirror))
	for _, m := range cfg.Repos.Mirror {
		out = append(out, m.Name)
	}
	return out
}

// reconcile runs repo reconciliation and records what it changed.
func (a *App) reconcile(cfg *config.Config) error {
	rep, err := a.Repos.Reconcile(mirrorNames(cfg))
	if err != nil {
		return err
	}
	note := func(repoName, why string) {
		ev, err := events.New(events.TypeRepoCreate, repoName, events.SystemActor, events.ChangeData{Note: why})
		if err == nil {
			_, _ = a.Bus.Publish(ev)
		}
	}
	for _, n := range rep.Adopted {
		note(n, "adopted from disk")
	}
	for _, n := range rep.CreatedMirrors {
		note(n, "created for configured mirror")
	}
	return nil
}

// Run starts the listeners and background work and blocks until ctx is
// done. It fails fast if a listener can't bind.
func (a *App) Run(ctx context.Context) error {
	cfg := a.Config()
	sshAddr := net.JoinHostPort(cfg.Server.SSH.Host, fmt.Sprint(cfg.Server.SSH.Port))
	sshL, err := net.Listen("tcp", sshAddr)
	if err != nil {
		return fmt.Errorf("ssh listen: %w", err)
	}
	a.Log.Info("ssh listening", "addr", sshL.Addr().String())
	a.goLoop(func() {
		if err := a.SSH.Serve(sshL); err != nil {
			a.Log.Error("ssh server stopped", "err", err)
		}
	})

	httpSrv, err := a.startHTTP(cfg)
	if err != nil {
		_ = sshL.Close()
		return err
	}

	if err := a.Keys.Watch(ctx); err != nil {
		// Not fatal: `functl config reload` and SIGHUP still reload keys.
		a.Log.Warn("cannot watch keyfile; edits need a reload to take effect", "err", err)
	}
	a.goLoop(func() { a.Store.RunGC(ctx, gcInterval) })
	a.goLoop(func() { a.Search.Run(ctx) })
	archiveEvents := a.Bus.Subscribe("archive", 64)
	a.goLoop(func() { a.archives.Listen(ctx, archiveEvents) })
	graphEvents := a.Bus.Subscribe("graph", 64) // pushes extend cached commit graphs
	a.goLoop(func() { a.Web.Listen(ctx, graphEvents) })
	a.goLoop(func() { a.Mirrors.Run(ctx) })
	a.goLoop(func() { a.Hooks.Run(ctx) })
	a.goLoop(func() { a.purgeLoop(ctx) })

	<-ctx.Done()
	a.shutdown(a.stopHTTP(httpSrv), stopper{name: "ssh", stop: a.SSH.Shutdown})
	return nil
}

// stopper is one listener's shutdown: stop gracefully until ctx ends, then
// cut off what's left and wait (bounded) for its handlers to return.
type stopper struct {
	name string
	stop func(ctx context.Context) error
}

// shutdown runs every stopper at once, each with its own shutdownGrace: one
// shared deadline let a slow HTTP clone use up the time open pushes over
// SSH were meant to get. When it returns, no handler is still writing
// (refs, events), so Close can shut the store.
func (a *App) shutdown(stoppers ...stopper) {
	var wg sync.WaitGroup
	for _, st := range stoppers {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
			defer cancel()
			if err := st.stop(ctx); err != nil {
				a.Log.Warn("shutdown", "listener", st.name, "err", err)
			}
		})
	}
	wg.Wait()
}

// stopHTTP is the stopper for the web listener.
func (a *App) stopHTTP(srv *http.Server) stopper {
	return stopper{name: "http", stop: func(ctx context.Context) error {
		err := srv.Shutdown(ctx)
		if err != nil {
			_ = srv.Close() // cut off requests still running
		}
		if werr := a.httpActive.Wait(sshd.DrainTimeout); werr != nil {
			err = errors.Join(err, fmt.Errorf("requests: %w", werr))
		}
		return err
	}}
}

// trackHTTP counts requests in progress for shutdown (net/http doesn't
// wait for handlers once Close has cut their connections). A request on an
// already-accepted connection that arrives once stopHTTP is draining is
// refused, since nothing would wait for it.
func (a *App) trackHTTP(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !a.httpActive.Start() {
			w.Header().Set("Connection", "close")
			http.Error(w, "server is shutting down", http.StatusServiceUnavailable)
			return
		}
		defer a.httpActive.Done()
		h.ServeHTTP(w, r)
	})
}

// startHTTP binds the web listener and serves it in the background: plain
// HTTP (normally behind a reverse proxy), TLS from tls_cert/tls_key, or TLS
// with certificates from Let's Encrypt for autocert_domains (§14.3).
func (a *App) startHTTP(cfg *config.Config) (*http.Server, error) {
	hc := cfg.Server.HTTP
	addr := net.JoinHostPort(hc.Host, fmt.Sprint(hc.Port))
	srv := &http.Server{
		Handler:           a.trackHTTP(a.Web.Handler()),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		// No WriteTimeout: clones of big repos legitimately take a while.
		MaxHeaderBytes: 64 << 10,
	}
	mode := "http"
	switch {
	case hc.TLSCert != "" && hc.TLSKey != "":
		cert, err := tls.LoadX509KeyPair(hc.TLSCert, hc.TLSKey)
		if err != nil {
			return nil, fmt.Errorf("server.http tls: %w", err)
		}
		srv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}
		mode = "https"
	case len(hc.AutocertDomains) > 0:
		m := &autocert.Manager{
			Prompt:     autocert.AcceptTOS,
			HostPolicy: autocert.HostWhitelist(hc.AutocertDomains...),
			Cache:      autocert.DirCache(filepath.Join(cfg.Repos.Root, "autocert")),
		}
		// TLS-ALPN-01 challenges are answered on this same listener, so no
		// port 80 is needed.
		srv.TLSConfig = m.TLSConfig()
		srv.TLSConfig.MinVersion = tls.VersionTLS12
		mode = "https (autocert)"
	}
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("http listen: %w", err)
	}
	if srv.TLSConfig != nil {
		l = tls.NewListener(l, srv.TLSConfig)
	}
	a.Log.Info("web listening", "addr", l.Addr().String(), "mode", mode)
	a.goLoop(func() {
		if err := srv.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) {
			a.Log.Error("http server stopped", "err", err)
		}
	})
	return srv, nil
}

func (a *App) goLoop(fn func()) {
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		fn()
	}()
}

// purgeLoop deletes trash older than repos.trash_retention, once at startup
// and then every purgeInterval.
func (a *App) purgeLoop(ctx context.Context) {
	t := time.NewTicker(purgeInterval)
	defer t.Stop()
	for {
		purged, err := a.Repos.PurgeExpired(a.Config().Repos.TrashRetention.D())
		if err != nil {
			a.Log.Error("trash purge failed", "err", err)
		}
		for _, e := range purged {
			ev, err := events.New(events.TypeAdminTrashPurge, e.Name, events.SystemActor,
				events.ChangeData{Note: "expired", Before: e.ID})
			if err == nil {
				_, _ = a.Bus.Publish(ev)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Reload re-reads config.toml and the keyfile and applies what can change
// without a restart (DESIGN.md §4). Settings that need a restart are logged
// and otherwise ignored until then.
func (a *App) Reload() error {
	a.reloadMu.Lock()
	defer a.reloadMu.Unlock()

	old := a.Config()
	cfg, err := config.Load(old.Path)
	if err != nil {
		return err
	}
	admins, err := keys.SetFromLines(cfg.Server.AdminKeys)
	if err != nil {
		return fmt.Errorf("server.admin_keys: %w", err)
	}
	if changed := cfg.RestartRequired(old); len(changed) > 0 {
		a.Log.Warn("these settings changed but need a restart to apply", "settings", changed)
		// Keep running with the values the listeners and data root use.
		cfg.Server.SSH.Host, cfg.Server.SSH.Port = old.Server.SSH.Host, old.Server.SSH.Port
		cfg.Server.SSH.HostKey = old.Server.SSH.HostKey
		cfg.Server.HTTP.Host, cfg.Server.HTTP.Port = old.Server.HTTP.Host, old.Server.HTTP.Port
		cfg.Server.HTTP.TLSCert, cfg.Server.HTTP.TLSKey = old.Server.HTTP.TLSCert, old.Server.HTTP.TLSKey
		cfg.Server.HTTP.AutocertDomains = old.Server.HTTP.AutocertDomains
		cfg.Repos.Root = old.Repos.Root
		cfg.Repos.Keyfile = old.Repos.Keyfile
		// Read only when the services started; keeping the old values makes
		// what functl status shows match what is running.
		cfg.Server.HTTP.TrustedProxies = old.Server.HTTP.TrustedProxies
		cfg.Server.Hooks.User, cfg.Server.Hooks.Group = old.Server.Hooks.User, old.Server.Hooks.Group
		cfg.Server.Hooks.Workers = old.Server.Hooks.Workers
		cfg.Search.Workers = old.Search.Workers
	}
	if err := a.reconcile(cfg); err != nil {
		return err
	}
	if err := a.Keys.Reload(); err != nil {
		return err
	}

	a.admins.Store(admins)
	a.Events.SetRetention(cfg.Log.Retention.D())
	a.cfg.Store(cfg)
	a.Log.Info("configuration reloaded", "keys", a.Keys.Set().Len(), "admins", admins.Len(), "mirrors", len(cfg.Repos.Mirror))
	return nil
}

// Close waits for background loops (Run's ctx must be done first) and closes
// everything in reverse order of opening.
func (a *App) Close() error {
	a.wg.Wait()
	if a.Bus != nil {
		a.Bus.Close()
	}
	if a.Store != nil {
		return a.Store.Close()
	}
	return nil
}
