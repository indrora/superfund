# Superfund task runner. `just` lists the recipes.
#
# The dev recipes run a throwaway instance out of ./dev (gitignored): its own
# config.toml, a generated admin key and a data root. Nothing touches a real
# install.
#
# Recipes use sh. On Windows that is the sh.exe that ships with Git for
# Windows; it is found next to git.exe (see `git_root` below), so the recipes
# work from PowerShell and cmd as well as from Git Bash. Needs just >= 1.44
# (for the [script] attribute).

set shell := ["sh", "-cu"]
set windows-shell := ["sh", "-cu"]

# Windows: a stock Git for Windows install puts only <git>/cmd on PATH, so
# neither sh nor the Unix tools the recipes use (awk, seq, nohup, ...) can be
# found outside Git Bash. Put Git's own bin directories in front of PATH; just
# looks the shell up on this exported PATH, and the recipes inherit it.
# require() fails with a clear message if git isn't installed at all.
#
# Two things follow from this and must be kept in mind when editing:
#   * Backticks do NOT see exported variables, so they can't find sh on
#     Windows. Don't use backticks here; use just's built-in functions.
#   * `#!/usr/bin/env sh` shebang recipes need cygpath on just's own PATH on
#     Windows. Use the [script("sh")] attribute instead of a shebang.
git_root := if os_family() == "windows" { parent_directory(parent_directory(require("git"))) } else { "" }
export PATH := if os_family() == "windows" { git_root / "bin" + ";" + git_root / "usr" / "bin" + ";" + env("PATH") } else { env("PATH") }

exe := if os_family() == "windows" { ".exe" } else { "" }
bin := "bin/superfund" + exe
dev := "dev"
# Ports: SUPERFUND_HTTP_PORT / SUPERFUND_SSH_PORT pick them when dev-init
# writes dev/config.toml; after that the config file is the source of truth.
# The file is read with just's own functions (no shell, see above): take the
# first `port = N` line inside the [server.http] / [server.ssh] table. A
# missing file or a missing key gives "", which falls back to the env/default.
cfg_file := justfile_directory() / dev / "config.toml"
cfg_text := if path_exists(cfg_file) == "true" { read(cfg_file) } else { "" }
http_port_re := '(?s).*\[server\.http\][^\[]*?\n\s*port\s*=\s*(\d+).*'
ssh_port_re := '(?s).*\[server\.ssh\][^\[]*?\n\s*port\s*=\s*(\d+).*'
cfg_http_port := if cfg_text =~ http_port_re { replace_regex(cfg_text, http_port_re, "$1") } else { "" }
cfg_ssh_port := if cfg_text =~ ssh_port_re { replace_regex(cfg_text, ssh_port_re, "$1") } else { "" }
http_port := if cfg_http_port != "" { cfg_http_port } else { env_var_or_default("SUPERFUND_HTTP_PORT", "8080") }
ssh_port := if cfg_ssh_port != "" { cfg_ssh_port } else { env_var_or_default("SUPERFUND_SSH_PORT", "2323") }
log_level := env_var_or_default("SUPERFUND_LOG_LEVEL", "info")
air_version := "v1.67.5"
# The dev users: push keys that are not admins. dev-init makes a key for each
# (./dev/NAME_key) and lists it in the keyfile. Names must be plain words.
dev_users := "user user2 user3"
# Which dev user `just functl-user` and `just ssh-user` act as. Override it on
# the command line: `just user=user2 functl-user help`.
user := "user"
# SSH as the dev admin (ssh_opts) or as a dev user (user_ssh_opts).
ssh_common := "-o IdentitiesOnly=yes -o StrictHostKeyChecking=no -o UserKnownHostsFile=" + dev + "/known_hosts -o LogLevel=ERROR"
ssh_opts := "-i " + dev + "/admin_key " + ssh_common
user_ssh_opts := "-i " + dev + "/" + user + "_key " + ssh_common

# List recipes.
default:
    @just --list --unsorted

# --- build and check ---------------------------------------------------------

# Build the server binary into bin/.
build:
    go build -trimpath -o {{bin}} ./cmd/superfund

# Run all tests (end-to-end tests are skipped if git/ssh are missing).
test *args:
    go test {{args}} ./...

# Run only the fast unit tests.
test-short:
    go test -short ./...

# go vet.
vet:
    go vet ./...

# Format all Go code in place.
fmt:
    gofmt -w cmd internal

# Fail if anything isn't gofmt'd.
fmt-check:
    @out="$(gofmt -l cmd internal)"; if [ -n "$out" ]; then echo "not gofmt'd:"; echo "$out"; exit 1; fi

# Everything CI would run: format check, vet, tests.
check: fmt-check vet test

# go mod tidy.
tidy:
    go mod tidy

# Cross-compile release binaries into dist/.
[script("sh")]
dist:
    set -eu
    mkdir -p dist
    for target in linux/amd64 linux/arm64 darwin/arm64 freebsd/amd64 windows/amd64; do
        os="${target%/*}"; arch="${target#*/}"; ext=""
        [ "$os" = windows ] && ext=".exe"
        echo "building $os/$arch"
        CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath -ldflags="-s -w" \
            -o "dist/superfund-$os-$arch$ext" ./cmd/superfund
    done

# Remove build output.
clean:
    rm -rf bin dist

# --- dev instance ------------------------------------------------------------

# Create ./dev with a config, an admin key and a few non-admin push keys (idempotent).
[script("sh")]
dev-init:
    set -eu
    mkdir -p {{dev}}
    if [ ! -f {{dev}}/admin_key ]; then
        ssh-keygen -q -t ed25519 -N "" -C superfund-dev-admin -f {{dev}}/admin_key
    fi
    touch {{dev}}/my_keys
    # A few keys that may push but are not admins, for trying what a normal
    # user sees (`just functl-user`, `just ssh-user`) and for telling users
    # apart (.push-keys). They go in the keyfile, not in admin_keys. This also
    # runs for a ./dev made before the keys existed; the server watches the
    # keyfile, so no restart is needed.
    for name in {{dev_users}}; do
        # The name becomes a file name and a key comment: keep it a plain word.
        case "$name" in
            *[!A-Za-z0-9_-]*) echo "bad dev user name: $name" >&2; exit 1 ;;
        esac
        key="{{dev}}/${name}_key"
        if [ ! -f "$key" ]; then
            ssh-keygen -q -t ed25519 -N "" -C "superfund-dev-$name" -f "$key"
        fi
        # Match on the key itself (field 2), so a re-run never adds it twice.
        pub="$(cut -d' ' -f2 "$key.pub")"
        if [ -z "$pub" ]; then echo "$key.pub is empty or unreadable" >&2; exit 1; fi
        if ! grep -qF -- "$pub" {{dev}}/my_keys; then
            # Start on a fresh line even if the file doesn't end in a newline.
            if [ -s {{dev}}/my_keys ] && [ -n "$(tail -c 1 {{dev}}/my_keys)" ]; then echo >> {{dev}}/my_keys; fi
            cat "$key.pub" >> {{dev}}/my_keys
            echo "added the dev user key $name to {{dev}}/my_keys"
        fi
    done
    if [ ! -f {{dev}}/config.toml ]; then
        cat > {{dev}}/config.toml <<EOF
    [server]
    name = "Superfund (dev)"
    admin_keys = ["$(cat {{dev}}/admin_key.pub)"]

    [server.ssh]
    host = "127.0.0.1"
    port = {{ssh_port}}
    user = "git"
    host_key = "host_ed25519"

    [server.http]
    host = "127.0.0.1"
    port = {{http_port}}

    [server.hooks]
    run_hooks = true
    # Dev: hooks run as you. In production, run as root and set a hooks user.
    user = ""
    group = ""

    [repos]
    keyfile = "my_keys"
    root = "my_repos"

    [search]
    debounce = "2s"
    EOF
        echo "created {{dev}}/config.toml"
    fi
    if [ -x {{bin}} ]; then ./{{bin}} -config {{dev}}/config.toml -check; fi

# Build and run the dev server in the foreground (Ctrl-C to stop).
run: build dev-init
    ./{{bin}} -config {{dev}}/config.toml -log-level {{log_level}}

# Run the dev server and rebuild/restart it whenever Go code, templates or
# static files change (air; uses `air` from PATH or runs a pinned version).
[script("sh")]
watch: dev-init
    set -eu
    if command -v air >/dev/null 2>&1; then air=air; else air="go run github.com/air-verse/air@{{air_version}}"; fi
    exec $air -c .air.toml         --build.cmd "go build -o bin/air/superfund{{exe}} ./cmd/superfund"         --build.bin "bin/air/superfund{{exe}}"         --build.args_bin "-config,{{dev}}/config.toml,-log-level,{{log_level}}"

# Build and start the dev server in the background.
[script("sh")]
start: build dev-init
    set -eu
    if [ -f {{dev}}/superfund.pid ] && kill -0 "$(cat {{dev}}/superfund.pid)" 2>/dev/null; then
        echo "already running (pid $(cat {{dev}}/superfund.pid))"; exit 0
    fi
    nohup ./{{bin}} -config {{dev}}/config.toml -log-level {{log_level}} > {{dev}}/server.log 2>&1 &
    echo $! > {{dev}}/superfund.pid
    for _ in $(seq 1 40); do
        if curl -fs -o /dev/null http://127.0.0.1:{{http_port}}/; then
            echo "superfund is up: http://127.0.0.1:{{http_port}}/  ssh://git@127.0.0.1:{{ssh_port}}"
            exit 0
        fi
        if ! kill -0 "$(cat {{dev}}/superfund.pid)" 2>/dev/null; then
            echo "superfund exited; last log lines:"; tail -n 20 {{dev}}/server.log; exit 1
        fi
        sleep 0.25
    done
    echo "superfund didn't answer on :{{http_port}} yet; see {{dev}}/server.log"

# Stop the background dev server.
[script("sh")]
stop:
    set -u
    pidfile={{dev}}/superfund.pid
    if [ ! -f "$pidfile" ]; then echo "not running"; exit 0; fi
    pid="$(cat "$pidfile")"
    if kill -0 "$pid" 2>/dev/null; then
        # SIGTERM shuts down gracefully on Unix. On Windows this terminates the
        # process; Badger recovers on the next start.
        kill "$pid"
        for _ in $(seq 1 40); do kill -0 "$pid" 2>/dev/null || break; sleep 0.25; done
        echo "stopped (pid $pid)"
    else
        echo "not running (stale pid file)"
    fi
    rm -f "$pidfile"

# Restart the background dev server.
restart: stop start

# Is the dev server running?
[script("sh")]
status:
    if [ -f {{dev}}/superfund.pid ] && kill -0 "$(cat {{dev}}/superfund.pid)" 2>/dev/null; then
        echo "running (pid $(cat {{dev}}/superfund.pid)) http://127.0.0.1:{{http_port}}/"
    else
        echo "not running"
    fi

# Follow the dev server's log.
logs:
    tail -n 50 -f {{dev}}/server.log

# Run a command over SSH as the dev admin, e.g. `just ssh functl status`.
ssh *args:
    ssh {{ssh_opts}} -p {{ssh_port}} git@127.0.0.1 {{args}}

# Run functl as the dev admin, e.g. `just functl repo list`.
functl *args:
    ssh {{ssh_opts}} -p {{ssh_port}} git@127.0.0.1 functl {{args}}

# Fail early, with the choices, if `user` is not one of the dev users.
[private]
[script("sh")]
_dev-user:
    set -eu
    if [ ! -f {{dev}}/{{user}}_key ]; then
        echo "no key for dev user '{{user}}' (have: {{dev_users}}); run 'just dev-init'" >&2
        exit 1
    fi

# Run a command over SSH as a dev user (a push key, not an admin).
ssh-user *args: _dev-user
    ssh {{user_ssh_opts}} -p {{ssh_port}} git@127.0.0.1 {{args}}

# Run functl as a dev user, to see what a non-admin gets, e.g. `just functl-user help` or `just user=user2 functl-user help`.
functl-user *args: _dev-user
    ssh {{user_ssh_opts}} -p {{ssh_port}} git@127.0.0.1 functl {{args}}

# Push every local branch and tag of this checkout to the dev server as repo NAME.
push-self name="superfund":
    GIT_SSH_COMMAND="ssh {{ssh_opts}}" git push ssh://git@127.0.0.1:{{ssh_port}}/repo/{{name}}.git '+refs/heads/*:refs/heads/*' '+refs/tags/*:refs/tags/*'

# Push the current branch as NAME's main, so the summary page has something on it.
push-main name="superfund":
    GIT_SSH_COMMAND="ssh {{ssh_opts}}" git push ssh://git@127.0.0.1:{{ssh_port}}/repo/{{name}}.git HEAD:refs/heads/main

# Open the dev web UI in a browser.
[script("sh")]
open:
    url=http://127.0.0.1:{{http_port}}/
    case "$(uname -s)" in
        Darwin) open "$url" ;;
        MINGW*|MSYS*|CYGWIN*) start "$url" ;;
        *) xdg-open "$url" ;;
    esac

# Stop the dev server and delete ./dev entirely (keys, config, repos).
nuke: stop
    rm -rf {{dev}}
