// Package sshd is Superfund's SSH front door (DESIGN.md §6): public-key
// auth against the admin keys and keyfile, then one of git-upload-pack,
// git-receive-pack, functl, or a help message.
package sshd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"time"

	"charm.land/log/v2"
	"charm.land/ssh"
	"charm.land/wish/v2"
	"github.com/indrora/superfund/internal/config"
	"github.com/indrora/superfund/internal/drain"
	"github.com/indrora/superfund/internal/githost"
	"github.com/indrora/superfund/internal/gitproto"
	"github.com/indrora/superfund/internal/keys"
	"github.com/indrora/superfund/internal/names"
)

// IdleTimeout closes sessions that move no data for this long.
const IdleTimeout = 10 * time.Minute

// Options are the server's dependencies. The func fields are called on every
// use, so config reloads and keyfile edits apply to the next connection.
type Options struct {
	Git    *githost.Service
	Keys   func() *keys.Set
	Admins func() *keys.Set
	Config func() *config.Config
	Log    *log.Logger
	// Functl handles `functl ...` for every authorized key; it decides from
	// the identity which commands exist. nil means not available yet.
	Functl func(ctx context.Context, id githost.Identity, args []string, stdout, stderr io.Writer) int
}

// Server is the SSH server.
type Server struct {
	opts Options
	srv  *ssh.Server
	log  *log.Logger

	// Sessions in progress. The ssh library doesn't wait for handlers when
	// it closes connections, so Shutdown does (sessions.Wait); a session
	// that starts once that has begun is refused.
	sessions drain.Tracker
}

// DrainTimeout is how long Shutdown waits for handlers of sessions it cut
// off. Their connections are closed, so they fail at their next read or
// write; this only covers work between two of those.
const DrainTimeout = 5 * time.Second

// Running is the number of sessions in progress.
func (s *Server) Running() int { return s.sessions.Running() }

// New builds the server. The host key at server.ssh.host_key is generated
// (ed25519) if it doesn't exist.
func New(opts Options) (*Server, error) {
	if opts.Git == nil || opts.Keys == nil || opts.Admins == nil || opts.Config == nil {
		return nil, errors.New("sshd: missing dependency")
	}
	if opts.Log == nil {
		opts.Log = log.Default()
	}
	s := &Server{opts: opts, log: opts.Log}

	cfg := opts.Config()
	if err := os.MkdirAll(filepath.Dir(cfg.Server.SSH.HostKey), 0o750); err != nil {
		return nil, fmt.Errorf("sshd: host key dir: %w", err)
	}
	srv, err := wish.NewServer(
		wish.WithAddress(net.JoinHostPort(cfg.Server.SSH.Host, fmt.Sprint(cfg.Server.SSH.Port))),
		wish.WithHostKeyPath(cfg.Server.SSH.HostKey),
		wish.WithVersion("Superfund"),
		wish.WithIdleTimeout(IdleTimeout),
		// Public keys only: no password or keyboard-interactive handlers are
		// installed, so those methods are refused.
		wish.WithPublicKeyAuth(s.authorize),
		wish.WithMiddleware(func(ssh.Handler) ssh.Handler { return s.handle }),
	)
	if err != nil {
		return nil, fmt.Errorf("sshd: %w", err)
	}
	s.srv = srv
	return s, nil
}

// Serve accepts connections on l until Shutdown.
func (s *Server) Serve(l net.Listener) error {
	err := s.srv.Serve(l)
	if errors.Is(err, ssh.ErrServerClosed) {
		return nil
	}
	return err
}

// Shutdown stops accepting connections and waits (until ctx ends) for open
// sessions to finish. Sessions still open then are cut off, and Shutdown
// waits up to DrainTimeout more for their handlers to return, so whatever
// they were writing (refs, events) is done before the caller closes the
// store. It reports an error if some never returned.
func (s *Server) Shutdown(ctx context.Context) error {
	err := s.srv.Shutdown(ctx)
	if errors.Is(err, context.DeadlineExceeded) {
		err = s.srv.Close()
	}
	if werr := s.sessions.Wait(DrainTimeout); werr != nil {
		err = errors.Join(err, fmt.Errorf("sshd: sessions: %w", werr))
	}
	return err
}

func (s *Server) lookup(pub ssh.PublicKey) (keys.Key, bool, bool) {
	if k, ok := s.opts.Admins().Lookup(pub); ok {
		return k, true, true
	}
	if k, ok := s.opts.Keys().Lookup(pub); ok {
		return k, false, true
	}
	return keys.Key{}, false, false
}

// authorize is the public-key auth callback: only admin and keyfile keys get
// in (§6.1). There is no anonymous SSH.
func (s *Server) authorize(ctx ssh.Context, pub ssh.PublicKey) bool {
	_, _, ok := s.lookup(pub)
	if !ok {
		s.log.Debug("ssh key refused", "fp", keys.Fingerprint(pub), "addr", ctx.RemoteAddr())
	}
	return ok
}

// handle runs one session.
func (s *Server) handle(sess ssh.Session) {
	if !s.sessions.Start() {
		// Shutdown is already waiting for sessions; one that slipped in on
		// an accepted connection wouldn't be waited for, so it doesn't run.
		_, _ = io.WriteString(sess.Stderr(), "ERROR: server is shutting down; try again shortly\n")
		_ = sess.Exit(1)
		return
	}
	defer s.sessions.Done()
	start := time.Now()
	code := 1
	raw := sess.RawCommand()
	defer func() {
		if p := recover(); p != nil {
			s.log.Error("panic in ssh session", "panic", p, "stack", string(debug.Stack()))
			_, _ = io.WriteString(sess.Stderr(), "ERROR: internal server error\n")
			code = 1
		}
		_ = sess.Exit(code)
		s.log.Debug("ssh session done", "cmd", raw, "exit", code, "took", time.Since(start).Round(time.Millisecond))
	}()

	// Look the key up again: it may have been removed since auth.
	k, admin, ok := s.lookup(sess.PublicKey())
	if !ok {
		_, _ = io.WriteString(sess.Stderr(), "ERROR: your key is no longer authorized\n")
		return
	}
	id := githost.Identity{Key: k, Admin: admin, RemoteAddr: sess.RemoteAddr().String()}
	code = s.dispatch(sess, id, raw)
}

// dispatch interprets the command line (§6.2) and returns the exit status.
func (s *Server) dispatch(sess ssh.Session, id githost.Identity, raw string) int {
	stderr := sess.Stderr()
	if strings.TrimSpace(raw) == "" {
		_, _, isPty := sess.Pty()
		s.help(sess, id, isPty)
		return 0
	}
	args, err := splitCommand(raw)
	if err != nil || len(args) == 0 {
		fmt.Fprintf(stderr, "ERROR: can't parse command: %v\n", err)
		return 1
	}

	// "git upload-pack x" is the same as "git-upload-pack x".
	if args[0] == "git" && len(args) > 1 {
		args = append([]string{"git-" + args[1]}, args[2:]...)
	}
	ctx := sess.Context()
	switch args[0] {
	case "git-upload-pack", "git-receive-pack":
		if len(args) != 2 {
			fmt.Fprintf(stderr, "ERROR: usage: %s '<repo>'\n", args[0])
			return 1
		}
		name, err := names.FromClientPath(args[1])
		if err != nil {
			fmt.Fprintf(stderr, "ERROR: %v\n", err)
			return 1
		}
		if args[0] == "git-upload-pack" {
			err = s.opts.Git.UploadPack(ctx, name, &id, gitproto.SSHUpload, sess, sess, stderr)
		} else {
			err = s.opts.Git.ReceivePack(ctx, name, id, sess, sess, stderr)
		}
		if err != nil {
			if !errors.Is(err, githost.ErrDenied) {
				s.log.Warn("git session failed", "cmd", args[0], "repo", name, "who", id.Key.Name(), "err", err)
			}
			return 1
		}
		return 0

	case "git-upload-archive":
		fmt.Fprintln(stderr, "ERROR: git archive over SSH is not supported; download snapshots from the web UI")
		return 1

	case "functl":
		// Anyone whose key is authorized may run functl. What they may do
		// with it is functl's business: it builds its command tree from id,
		// and someone who is not an admin gets a tree without the admin
		// commands.
		if s.opts.Functl == nil {
			fmt.Fprintln(stderr, "ERROR: functl is not available yet")
			return 1
		}
		return s.opts.Functl(ctx, id, args[1:], sess, stderr)

	default:
		fmt.Fprintf(stderr, "ERROR: unknown command %q; this server only speaks git and functl\n", args[0])
		return 127
	}
}

// help is shown for `ssh git@host` with no command.
func (s *Server) help(w io.Writer, id githost.Identity, pty bool) {
	cfg := s.opts.Config()
	url := cfg.Server.SSH.PublicURL
	if url == "" {
		url = fmt.Sprintf("ssh://%s@%s", cfg.Server.SSH.User,
			net.JoinHostPort(cfg.Server.SSH.Host, fmt.Sprint(cfg.Server.SSH.Port)))
	}
	url = strings.TrimSuffix(url, "/")

	var b strings.Builder
	fmt.Fprintf(&b, "%s\n\n", cfg.Server.Name)
	fmt.Fprintf(&b, "Hi %s (%s).\n", id.Key.Name(), id.Key.Fingerprint)
	if id.Admin {
		b.WriteString("You are an admin: you can push anywhere except mirrors, and run every functl command.\n")
	} else {
		b.WriteString("You can push to any repository that doesn't restrict pushes with .push-keys.\n")
		b.WriteString("Pushing to a repository that doesn't exist creates it.\n")
	}
	fmt.Fprintf(&b, "\n  git remote add superfund %s/repo/NAME.git\n", url)
	b.WriteString("  git push superfund main\n")
	fmt.Fprintf(&b, "  git clone %s/repo/NAME.git\n", url)
	// functl help lists what this key may do: everything for an admin, the
	// everyday repository commands for anyone else.
	b.WriteString("\n  ssh ... functl help\n")
	b.WriteString("\nInteractive shells are not supported.\n")
	out := b.String()
	if pty {
		// A PTY in raw mode needs explicit carriage returns.
		out = strings.ReplaceAll(out, "\n", "\r\n")
	}
	_, _ = io.WriteString(w, out)
}
