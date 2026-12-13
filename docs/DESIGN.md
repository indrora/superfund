# Superfund — Design

> A git server for throwing things onto the internet and letting them rot in peace.

This document is the implementation plan for Superfund v1. It records every decision
made during planning, the reasoning where it is not obvious, and the known risks.
Things marked **(decided)** came from the owner; things marked **(default)** are
implementation choices that can be revisited without changing the shape of the system.

---

## 1. Goals and non-goals

**Goals (v1)**

- SSH push/fetch for anyone in the keyfile; repos auto-created on first push.
- Read-only web UI (cgit-like, sparse) with smart-HTTP clone, snapshots, bundles,
  syntax highlighting, README rendering, blame, Atom feeds.
- Zoekt-backed full-text code search, per-repo and global.
- Read-only mirrors of upstream repos on a cadence, with history preservation.
- In-repo post-push hooks, run asynchronously in a throwaway checkout.
- Event log / accounting, per-repo and global, visible on the web.
- `functl` CLI over SSH: everything for admins, the everyday repository commands for other keys.
- Single static Go binary. Runs on Linux, *BSD, macOS and Windows.

**Non-goals (v1)**

- Git LFS, Prometheus metrics, Docker/systemd packaging, quotas, rate limits.
- Anonymous SSH. (Anonymous read is HTTP only.)
- Web write operations of any kind. No issues, no PRs, no accounts.
- Git protocol v2, shallow clone, partial clone (limits of go-git's server, see §16).
- Chain-push to further upstreams. The seams are reserved (§13) but not implemented.

---

## 2. Decision summary

| Area | Decision |
|---|---|
| Git | `github.com/go-git/go-git/v5` for **everything**, wire protocol included. No `git` binary at runtime. **(decided)** |
| SSH | `charm.land/wish/v2` (on `charmbracelet/ssh`). **(decided)** |
| Logging | `charm.land/log/v2`. **(decided)** |
| HTTP | Gin. Fiber runs on fasthttp, which is awkward for streaming smart-HTTP and incompatible with `net/http` handlers. **(default)** |
| DB | BadgerDB v4. Mostly cache; the rest is the event log and repo metadata. **(decided)** |
| Search | Zoekt (`github.com/sourcegraph/zoekt`), full query syntax exposed. **(decided)** |
| Index scope | All branch heads + tags (subject to the 64-ref zoekt cap, §10.3). **(decided)** |
| Repo names | Flat. `/repo/NAME.git` on both SSH and HTTP, so URLs look the same. **(decided)** |
| Push to missing repo | Auto-create. **(decided)** |
| `.push-keys` | Read from the default branch **before** the push; effective set = keyfile ∩ `.push-keys`; admins bypass. **(decided)** |
| Key store | `keyfile` is canonical; `functl` rewrites it atomically; the server watches it. **(decided)** |
| Visibility | Public by default; `unlisted` hides from index, global search and global log, but direct URL and clone still work. **(decided)** |
| SSH read | Keyfile (and admin) keys only. Anonymous read is HTTP. **(decided)** |
| Hooks | In-repo file, from **each pushed ref's own tree**, async, in a temp checkout, with timeout; per-repo overrides. **(decided)** |
| Hooks on Windows | Run as the server user (no privilege drop) with a startup warning. Isolation is a TODO. **(decided)** |
| Mirrors | Never lose anything: rewritten/deleted upstream refs are preserved locally. **(decided)** |
| Timestamp refs | Only when the tip moved; name from committer date in UTC; collision → `-<shortsha>`. **(decided)** |
| Mirror auth | Per-mirror token or SSH key, referenced by env var / file path, never inline. **(decided)** |
| Mirror mgmt | `functl mirror add/del` edits `config.toml`. **(decided)** |
| Interactive SSH | Plain help text, then disconnect. **(decided)** |
| Event log | Pushes (incl. force pushes, deletions), admin actions, mirror runs, hook runs. Full detail on web, IPs included. Configurable TTL. **(decided)** |
| `repo delete` | Soft delete to trash, purge later. **(decided)** |
| `repo lock` | Admins bypass. **(decided)** |
| Limits | None for v1. **(decided)** |
| Exposure | Works behind a reverse proxy; optional in-process TLS. **(decided)** |
| New repo HEAD | First pushed branch, preferring `main`, then `master`, if present in that push. **(decided)** |
| Reindex | Debounced async queue. **(decided)** |
| Archives | Streamed while being cached on disk, keyed by commit; LRU by size. **(decided)** |
| Frontend | `html/template`, minimal JS where reasonable, assets via `go:embed`. **(decided)** |

---

## 3. Architecture

One process, `superfund`, with these long-lived components:

```
            ┌──────────── SSH (wish) ─────────────┐      ┌──────── HTTP (gin) ───────┐
            │ auth: keyfile ∪ admin_keys          │      │ browse / raw / blame      │
            │ git-upload-pack  git-receive-pack   │      │ smart-HTTP upload-pack    │
            │ functl …         (no cmd) → help    │      │ snapshots / bundles       │
            └──────┬───────────────┬──────────────┘      │ search / events / feeds   │
                   │               │                     └──────┬────────────────────┘
                   ▼               ▼                            ▼
              ┌─────────┐   ┌────────────┐   ┌──────────┐  ┌──────────┐  ┌──────────┐
              │ gitproto│   │  functl    │   │  render  │  │ archive  │  │ search   │
              └────┬────┘   └─────┬──────┘   └────┬─────┘  └────┬─────┘  └────┬─────┘
                   │              │               │             │             │
                   ▼              ▼               ▼             ▼             ▼
              ┌──────────────────────── repo manager ─────────────────────────────┐
              │ names, open/create, meta, lock, visibility, trash, HEAD            │
              └───────────────┬───────────────────────────────┬────────────────────┘
                              ▼                               ▼
                       root/repos/*.git                 store (Badger)
                              ▲                               ▲
              ┌───────────────┴──────────┐                    │
              │       event bus          │────────────────────┘
              │ push / mirror / admin    │──► indexer queue (zoekt)
              │                          │──► hook runner
              │                          │──► cache invalidation
              │                          │──► [reserved] push-mirror
              └──────────────────────────┘
                              ▲
                     mirror scheduler
```

The **event bus** is the central seam. Anything that changes refs (a push, a mirror sync, an
admin action) publishes one typed event. The log writer, the indexer, the hook runner and the
cache invalidator are subscribers. Chain-push will be added later as one more subscriber.
The bus is an in-process fan-out with a bounded buffered channel per subscriber. It uses no
external broker. A subscriber that falls behind gets a warning logged and never blocks a push.

**Missed events.** Events are recorded before they are fanned out, so a drop never loses a log
entry. The subscriber is told about it: `Subscription.Missed` is a coalesced signal, and
`TakeMissed` returns one payload-free event (type and repo) per distinct pair dropped since
the last call, so memory stays bounded by repos × types. Each subscriber makes up for drops
in its own way:

- **search** re-checks every repo and every indexed name, as at startup (§10.1);
- **hooks** can't run hooks for pushes whose refs are unknown, so each affected repo gets a
  `hook.skipped` event saying events were dropped (§9.5);
- the **archive cache** drops the named repos' archives, and everything if it missed a
  rename (the old name is unknown) or a cache flush.

### 3.1 Package layout

```
cmd/superfund/            main: flags, config load, wiring, signal handling
internal/config/          TOML schema, defaults, validation, durations ("1d"), reload
internal/keys/            authorized_keys parse/rewrite, SHA256 fingerprints, fsnotify watcher
internal/store/           Badger wrapper: keyspace helpers, events, cache, TTL, schema version
internal/repo/            repo manager: name validation, create/open, meta, trash, HEAD
internal/gitproto/        go-git server glue: SSH + smart-HTTP framing, authz hook, report-status
internal/sshd/            wish server, command dispatch, help text
internal/functl/          command tree, built per caller (writes to the SSH session)
internal/events/          event types + bus
internal/hooks/           runner; sandbox_unix.go / sandbox_windows.go
internal/mirror/          scheduler, fetch-to-staging, preservation, timestamp refs
internal/search/          zoekt indexing queue + searcher + query rewriting
internal/archive/         zip / tar.gz / bundle writers + disk LRU
internal/render/          chroma highlighting, goldmark + bluemonday
internal/web/             gin routes, handlers, templates/, static/
internal/names/           repo names, and the one file-name standard (§5.1)
internal/gitutil/         shared git plumbing: HEAD, tags, tree walks, push checks
internal/app/             wiring, reload, background loops, shutdown
```

### 3.2 Shutdown

On SIGINT/SIGTERM the background loops' context ends, then `internal/app` stops the SSH and
HTTP listeners **at the same time, each with its own grace period** (10s). One shared
deadline would let a slow HTTP clone use up the time open pushes were meant to get. When a
listener's grace runs out, its remaining connections are cut and the app waits up to 5s more
(`sshd.DrainTimeout`) for their handlers to return, so nothing is still writing refs or
events when the store closes. Hooks still queued at shutdown, and a hook killed by it, are
recorded as `hook.skipped` / `hook.run` with reason "server shutting down" (§9.5).

---

## 4. Configuration

The README sample is not valid TOML: `host=127.0.0.1` and `name=myMirroredRepo` need quotes.
This is the full v1 schema:

```toml
[server]
name = "Super fun git server"
admin_keys = ["ssh-ed25519 AAAA... alice@laptop"]   # can always push (except to mirrors)

[server.ssh]
host = "127.0.0.1"
port = 2323
user = "git"                       # informational; shown in clone URLs
host_key = "host_ed25519"          # relative to repos.root; generated on first run
public_url = "ssh://git@my.superfund.site:2323"   # used for displayed clone URLs

[server.http]
host = "127.0.0.1"
port = 8080
public_url = "https://my.superfund.site"          # used for displayed clone URLs + feeds
trusted_proxies = ["127.0.0.1/32"]                # X-Forwarded-For honored only from these
# Optional in-process TLS. Either both cert+key or autocert, not both.
# tls_cert = "/etc/superfund/cert.pem"
# tls_key  = "/etc/superfund/key.pem"
# autocert_domains = ["my.superfund.site"]

[server.hooks]
run_hooks = true
user = "nobody"                    # Unix only; ignored on Windows (§9.4)
group = "nobody"
timeout = "60s"                    # default; per-repo override via functl
max_output = "1MiB"                # captured stdout+stderr, truncated beyond this
workers = 2                        # global concurrency; always 1 per repo

[repos]
keyfile = "my_keys"
root = "my_repos"
mirror_cadence = "1d"
trash_retention = "7d"

[log]
retention = "90d"                  # 0 = forever (Badger TTL)
web_show_remote_addr = true        # decided: full detail on web; knob exists for later

[search]
max_refs_per_repo = 64             # zoekt hard cap (§10.3)
debounce = "30s"
workers = 1

[cache]
archive_max = "2GiB"               # on-disk archive/bundle LRU budget

[[repos.mirror]]
name = "myMirroredRepo"
upstream = "git+https://github.com/some/none"     # "git+" prefix is stripped
cadence = "2h"
timestamp = true
timestamp_branch = ["main"]
# auth_token_env  = "MIRROR_GH_TOKEN"     # HTTP basic, token as password
# auth_token_file = "/etc/superfund/gh.token"
# ssh_key = "/etc/superfund/mirror_ed25519"
# ssh_known_hosts = "/etc/superfund/known_hosts"

# Reserved for chain-push (§13). Parsed and validated, not acted on in v1.
# [[repos.push_mirror]]
# repo = "myrepo"
# remote = "ssh://git@github.com/me/myrepo.git"
# ssh_key = "/etc/superfund/push_ed25519"
```

**Durations** accept Go syntax plus a `d` suffix (days). **Sizes** accept `KiB/MiB/GiB`.
**Relative paths** resolve against the directory holding `config.toml`. The exceptions are
`host_key` and other files under the data root, which resolve against `repos.root`.

**Validation (fail closed at startup):** reject unknown keys. Reject mirror names that are
not valid repo names, are duplicated, or collide with an existing non-mirror repo. Reject a
hooks user/group that cannot be applied on Unix (§9.4). Reject secrets written inline (a
`token =` key does not exist on purpose).

**Reload:** SIGHUP on Unix and `functl config reload` everywhere. These reload hot: admin
keys, mirrors (add/remove/cadence), `run_hooks` and the hook timeout/output defaults, log
retention, search debounce and ref limit, the archive cache size. Listener addresses, TLS,
`trusted_proxies`, `repos.root`, `repos.keyfile`, and the settings a service reads only when
it starts (`hooks.user`/`hooks.group`, `hooks.workers`, `search.workers`) need a restart. A
reload that changes them logs a warning and keeps the old values (`config.RestartRequired`).

### 4.1 `functl` editing `config.toml`

Go has no mainstream round-trip TOML writer that keeps comments. So `functl` makes
**text-level edits**:

- `mirror add` appends a new `[[repos.mirror]]` block at the end of the file.
- `mirror del` finds the block by its lines: the `[[repos.mirror]]` header, any comments
  directly above it, and every line up to the next table header. It needs exactly one
  `name = ...` line matching the mirror. (The plan was to use go-toml's `unstable` parser for
  byte spans. That API isn't stable, and the line scan plus the re-parse check below is
  enough.)
- The re-parse check compares old and new configs. The edit must add or remove exactly that
  one mirror, leaving every other mirror and every other setting unchanged.
- Every edit is then re-parsed and validated. It is written to `config.toml.tmp`, fsynced and
  renamed over the original, with the previous file kept as `config.toml.bak`. The server
  then reloads.
- Concurrent `functl` edits are serialized by an in-process mutex. Edits from outside are
  caught because the file's mtime/hash is compared before writing, and a mismatch aborts.

`functl` does not edit hand-written mirror blocks that it cannot locate unambiguously. It
reports the problem and tells the admin to edit the file by hand.

---

## 5. Storage layout

```
root/
  host_ed25519                 SSH host key (generated on first run, 0600)
  db/                          Badger
  repos/<name>.git/            bare repos (go-git filesystem storage)
  trash/<name>-<unixts>.git/   soft-deleted repos
  index/                       zoekt shards
  cache/archives/<name>/       <sha>.zip, <sha>.tar.gz, <refstate>.bundle
  tmp/                         hook checkouts, push quarantines, partial archives
                               (cleared at startup)
  autocert/                    Let's Encrypt certificates (only with autocert_domains)
```

### 5.1 Repo names

- Pattern `^[a-z0-9][a-z0-9._-]{0,99}$` after lowercasing. A trailing `.git` is stripped.
  `..` and names ending in `.lock` are rejected.
- **Names are lowercased.** Windows and macOS filesystems are case-insensitive, and two
  repos that differ only in case would collide on disk. **(default — revisit if mixed case
  matters)**
- SSH accepts `/repo/NAME.git`, `repo/NAME.git`, `/NAME.git`, `NAME.git` and `NAME`.
  Displayed URLs always use `/repo/NAME.git`.
- Names that end in `.` or are Windows device names (`con`, `aux.c`, ...) are refused on
  every OS.

**File names (`internal/names`).** One standard on every OS, so a push accepted, archived or
checked out on Linux behaves the same on Windows and macOS:

- `CheckTreePath`, for every path read out of a git tree (push checks, archives, search,
  hook checkouts), refuses what git refuses everywhere (`core.protectNTFS`/`protectHFS`):
  empty, `.` and `..` components, NUL, backslashes, and every spelling of `.git` some
  filesystem treats as the real thing (any case, trailing dots/spaces, `::$INDEX_ALLOCATION`,
  `GIT~1`, HFS+ ignorable code points).
- `CheckPortable` / `CheckPortablePath`, for names the server creates on its own disk (hook
  checkout files), add: Windows' forbidden characters `<>:"|?*`, device names with any
  extension, trailing dots and spaces, control characters, invalid UTF-8, and components over
  255 bytes.

### 5.2 Badger keyspace

All values are JSON unless noted. Keys are `/`-separated byte strings.

| Prefix | Purpose | Lifetime |
|---|---|---|
| `schema/version` | migration guard | permanent |
| `meta/repo/<name>` | `{visibility, locked, description, created, instance, mirror, global_log, hooks:{enabled,timeout,max_output}}` (HEAD lives in the git repo itself, not here) | permanent |
| `ev/r/<name>/<ulid>` | per-repo event | `log.retention` TTL |
| `ev/g/<ulid>` | global event (§11) | `log.retention` TTL |
| `mirror/<name>/state` | last sync time/result, upstream tips seen, last timestamp ref per branch | permanent |
| `index/<name>/state` | ref→sha map last indexed, time, error | permanent (cache) |
| `refgen/<name>` | counter bumped on every ref change; used in cache keys | permanent |
| `cache/c/<name>/<…>` | content-addressed cache (blame by blob+commit, highlighted blob, rendered README, commit counts) | LRU-ish via TTL (e.g. 14d) |
| `cache/r/<name>/<refgen>/<…>` | ref-dependent cache (refs page, summary, last-commit-per-path) | TTL; naturally orphaned on refgen bump |
| `archive/<name>/<key>` | `{path, size, atime}` for the disk LRU | mirrors disk |
| `trash/<name>-<ts>` | `{original, deleted_at, by}` | until purge |

**Cache rule:** a cache key either contains an immutable object id or contains `refgen`.
Then nothing needs explicit invalidation. A push bumps `refgen` and stale entries fall out
through their TTL. The **entire** `cache/` prefix can be dropped at any time
(`functl cache flush`) without losing data.

---

## 6. SSH server

Built on `wish` with these middlewares, outermost first: panic recovery, `charm log`
access logging, and the command dispatcher.

### 6.1 Authentication

- **Public key only.** Password and keyboard-interactive are disabled.
- A key is accepted if its SHA256 fingerprint is in `admin_keys ∪ keyfile`. Everyone else
  is refused at auth time, so there is no anonymous SSH.
- The fingerprint is put in the session context, along with an `isAdmin` bit and a display
  name taken from the key's comment, or the short fingerprint if there is no comment.
- The keyfile is reloaded on fsnotify events, debounced by 250 ms. If a reload fails to
  parse, the previous good set is kept and an error is logged.

### 6.2 Command dispatch

`SSH_ORIGINAL_COMMAND` is split with a strict POSIX-shell lexer. Unbalanced quotes are
rejected, and so are any metacharacters other than quoting.

| Command | Action |
|---|---|
| `git-upload-pack '<path>'` / `git upload-pack …` | fetch/clone (§7.1) |
| `git-receive-pack '<path>'` / `git receive-pack …` | push (§7.2) |
| `git-upload-archive …` | rejected (use HTTP snapshots) |
| `functl …` | CLI (§15). Any authorized key; the commands offered depend on whether it is an admin key |
| *(no command / pty)* | help text: banner, your fingerprint and name, whether you're an admin, clone URL format, push example. Exit 0 |
| anything else | `unknown command`, exit 127 |

`GIT_PROTOCOL` (protocol v2 negotiation) is ignored. Clients fall back to v0/v1.

---

## 7. Git protocol (go-git)

The wire protocol lives in `internal/gitproto`. It is built on go-git's `pktline`,
`packfile`, `revlist` and `sideband` packages, but **not** on
`plumbing/transport/server`. That package's upload-pack never reads the client's `have`
lines, so every fetch would resend the whole history and real git clients can desync
during negotiation. Its receive-pack also updates refs without checking their old values.
**go-git v6 is in beta. v1 targets v5 (currently v5.19.x)**, and revisiting v6 for protocol
v2 is still on the table.

Capabilities advertised. Upload-pack: `ofs-delta`, `side-band-64k`, `side-band`,
`no-progress`, `symref=HEAD:…`, `agent`. Receive-pack: `report-status`, `delete-refs`,
`ofs-delta`, side-band, `no-thin`, `agent`. Not supported: protocol v2, `multi_ack`, shallow,
`filter`, thin packs, `atomic`, push options, push certs.

### 7.1 Fetch (SSH and HTTP)

1. Resolve the name. If it is missing or in trash, reply `repository "x" not found`.
2. Over SSH the key was already authenticated, so read is allowed. Over HTTP anyone can
   read, and unlisted repos are still served.
3. Advertise `refs/heads/*`, `refs/tags/*` (with peeled tags) and HEAD. Other refs, such as
   `refs/superfund/*`, are never advertised. A `want` for anything not advertised is
   refused.
4. Negotiate in plain mode: `ACK` the first common commit, `NAK` at each flush until then,
   and a final `NAK` after `done` only if nothing was common. Objects reachable from every
   recognised `have` are left out of the pack. `shallow`/`deepen`/`filter` get an `ERR`
   line.
5. Publish `fetch` **only to the process log**, with wants, commons and object count. It
   does not go to the event log, because clones were not chosen for accounting.

### 7.2 Push (SSH only)

The order matters. Authorization happens **before** any objects are written.

1. Resolve the name. If it exists, apply the **repo-level** rules (§8: mirror, lock,
   `.push-keys`) *before advertising refs*. A refusal is written to stderr as
   `ERROR: …`, which git prints verbatim, and the session exits 1. No pack is ever sent.
2. Advertise refs. A repo that doesn't exist yet is advertised as empty, from an in-memory
   storer.
3. Read the ref commands. An empty command list ("everything up-to-date") ends the
   session.
4. Apply the **per-ref** rules below. If every command is refused, the pack (if any) is
   read and discarded so the client can receive its report, and the repo is not created.
5. If the repo is missing, create it (`PlainInit`, bare, under the per-name lock). Two
   simultaneous first pushes are fine: the loser uses the winner's repo.
6. Store the pack in a **quarantine**: a scratch object store under `root/tmp/push-*`, on
   the same filesystem as the repos. `gitutil.CheckIncoming` then vets it against the
   repository, like git's `receive.fsckObjects` plus its connectivity check: every new tip
   exists, every incoming commit, tree and tag links only to objects in the push or the
   repository (submodule entries excepted), each of the type the link calls for (a tree
   for a commit's tree, a commit for a parent, a blob for a file entry, what a tag
   declares; `invalid objects` otherwise), and every tree entry name passes
   `names.CheckTreePath` (§5.1). Only if that passes are the object files moved in (index
   files before their packs), under the repo lock and only after checking that the repo is
   still the one the pack was checked against (same name, `created` and random `instance`
   in its metadata): a repo deleted, renamed or replaced while the pack uploaded refuses
   every ref and stores nothing, rather than having its directory made again. Otherwise every ref is refused (`missing necessary objects`
   or `tree contains an unsafe path`), nothing is stored, and an auto-created repo is
   removed again. The repository is trusted to be complete, because everything in it passed
   this check, so the walk covers only the incoming objects. Clients are asked for
   self-contained packs (`no-thin`), so the quarantine needs no read-through to the
   repository. Then branches must point at commits.
7. Under the repo lock, apply each allowed command with **compare-and-set**: the ref's
   current value must equal the client's old id (`stale info` otherwise), creates must not
   exist yet, and deletes must match.
8. If HEAD is unborn and this push created branches, point HEAD at `main`, else `master`,
   else the first branch pushed. This also covers repos made by `functl repo create` and
   repos where only tags were pushed before. If nothing landed in an auto-created repo, it
   is removed again.
9. For each successful command, work out its kind: `create`, `delete`, `ff` or `force`.
   Tag moves are always `force`. Branch updates use a bounded ancestry walk (200k commits),
   and if that hits its limit the kind is `force?`.
10. Send report-status (over side-band when negotiated, with `remote: Created repository
    x` on band 2), then bump `refgen/<name>` and publish `repo.create` (if created) and one
    `push` event with the successful commands.

**Ref rules** (step 4; failures are per ref and reported as `ng <ref> <reason>`):

- Only `refs/heads/*` and `refs/tags/*` can be written, with valid names.
  `refs/superfund/*` is reserved.
- The **default branch** (HEAD's target) can only be deleted last. Deleting it while any
  other branch or tag would remain is refused, and the client is told how to delete the
  repository instead: delete every other branch and tag, then
  `git push --force origin :<default>`. Deleting it as the last ref **deletes the
  repository**: it moves to the trash (`repo.delete`, note "last branch deleted by push"),
  where an admin can restore it. The refs are re-read under the repo lock, so a concurrent
  push that added a ref keeps the repository. The same rule applies to admins.
- Force pushes are **allowed**, since this is a dumping ground, and **logged** as `force`.

---

## 8. Authorization

```
can_push(key, repo):
  if repo.mirror:                 deny "mirror"
  if key ∈ admin_keys:            allow            # lock and .push-keys bypassed
  if key ∉ keyfile:               deny             # unreachable: auth already required this
  if repo.locked:                 deny "locked"
  pk := read ".push-keys" from repo's CURRENT default-branch tree (pre-push)
  if pk missing:                  allow
  if pk unparsable:               deny "bad .push-keys" (fail closed; log)
  if key.fingerprint ∈ pk:        allow
  deny ".push-keys"
```

- A new repo has no pre-push tree, so the keyfile alone applies.
- `.push-keys` is in authorized_keys format and matched by fingerprint. Options and comments
  are ignored. An **empty** `.push-keys` means only admins can push.
- Because the **pre-push** default branch is the authority, a push can never grant itself
  access. A change to `.push-keys` takes effect on the push after the one that lands it on
  the default branch.

---

## 9. Post-push hooks

### 9.1 Trigger

- The hook runner subscribes to `push` events. It ignores mirror syncs, because nobody with
  a key pushed that content.
- For **each updated ref** that was not deleted (branches and tags), it looks for
  `.superfund/post-push` **in that ref's new tree**. If the file is missing, nothing runs.
- On Unix the blob's git mode must be `100755`. Otherwise it is skipped and a
  `hook.skipped` event logged with reason `not executable`.
- Per-repo `hooks.enabled=false` (functl) or global `run_hooks=false` turns hooks off.

> **Risk, accepted:** anyone who can push can run arbitrary code as `hooks.user` on the host.
> That is the deliberate tradeoff of in-repo hooks. The mitigations are the privilege drop,
> a clean environment, a timeout, and a throwaway checkout. There is no filesystem or
> network sandbox in v1.

### 9.2 Execution

1. Jobs are serialized per repo (FIFO) and limited globally by `hooks.workers`.
2. Check out the ref's tree with go-git into `root/tmp/hook-<ulid>/`. This is a plain tree
   with no `.git`. Files are owned by the hooks user where possible.
3. Exec `./.superfund/post-push` with `cwd` set to the checkout.
   - **Clean environment.** Nothing is inherited from the server, which may hold mirror
     tokens. The hook gets only `PATH=/usr/local/bin:/usr/bin:/bin` and `HOME=<checkout>`,
     plus `SUPERFUND_REPO`, `SUPERFUND_REF`, `SUPERFUND_OLD`, `SUPERFUND_NEW`,
     `SUPERFUND_KIND`, `SUPERFUND_PUSHER` (display name), `SUPERFUND_PUSHER_FP` and
     `SUPERFUND_EVENT`.
   - stdin carries one line `<old> <new> <ref>`, like git's post-receive.
4. The timeout comes from the per-repo override, else the global setting. On timeout the
   **process group** is killed (Unix `Setpgid` + `kill(-pgid)`, Windows Job Object).
5. stdout and stderr are captured together, up to `max_output`, and the rest is truncated
   with a marker.
6. Write a `hook.run` event `{ref, sha, exit, duration, timed_out, output}`, then delete the
   checkout, whatever the outcome.

### 9.3 Windows invocation

Windows has no exec bit, so the runner tries in this order: `.superfund/post-push.ps1`
through `powershell -NoProfile -NonInteractive -File`, then `.superfund/post-push.cmd`,
then `.superfund/post-push` through `sh.exe` if one is on `PATH` (Git for Windows).
**(default)**

### 9.4 Privilege drop

- **Unix:** `SysProcAttr.Credential{Uid, Gid}` for `hooks.user` / `hooks.group`. If the
  server isn't root and lacks the capability, and the configured user differs from the
  current user, **startup fails** with a clear error rather than silently running hooks
  unprivileged. Setting `user` to the server's own user is allowed and logs a warning.
- **Windows:** no drop (decided). Hooks run as the service account and a warning is logged
  at startup. **TODO:** restricted token / AppContainer / Job Object limits.

### 9.5 As implemented in M7

- `internal/hooks` subscribes to `push` events. Deleted refs are ignored, and so is any repo
  flagged `mirror`. Whether hooks are enabled is checked when the push arrives and again
  before the hook runs, so a `functl repo hooks --enabled off` takes effect for queued jobs.
- **Queue:** each repo has a FIFO of at most 64 jobs. A full queue records `hook.skipped`.
  A repo with queued jobs has one drain goroutine that runs them one at a time, in push
  order, and exits when its queue is empty. Each running hook holds one of `hooks.workers`
  slots, so at most that many run at once across all repos; a job waiting for a slot stays
  in the queue (and in `functl status`'s queue depth). `hooks.workers` is read at startup.
- **Dropped events:** if the bus drops push events (§3), the refs they updated are unknown,
  so their hooks can't run; each affected repo with hooks enabled gets a `hook.skipped`
  saying events were dropped.
- **Shutdown:** a running hook is killed (its context ends) and recorded as `hook.run` with
  error "server shutting down"; every job still queued is recorded as `hook.skipped` with
  that reason. Nothing is dropped silently.
- **Checkout:** go-git writes the tree to `root/tmp/hook-<ulid>` (mode 0700, chowned to the
  hooks user). Every path must pass `names.CheckPortablePath` (§5.1), the same rule on
  every OS, so a hook that checks out on Linux checks out on Windows too. Files are created with `O_EXCL`, so entries
  that collide by case are refused. Symlinks are created only on Unix, and only after every
  file is written, so nothing is ever written through one. Each symlink's parent must
  resolve inside the checkout. Submodules are skipped.
- **Environment:** on Unix, exactly `PATH` and `HOME` plus the `SUPERFUND_*` variables
  above. Windows also needs `SystemRoot`, `ComSpec`, `PATHEXT`, `TEMP`/`TMP` and
  `USERPROFILE` (the last three point at the checkout). Its `PATH` holds only the system
  directories, plus `sh.exe`'s own directory when the hook runs through it.
- **Killing:** on Unix, `Setpgid` plus `kill(-pgid, SIGKILL)`. This also runs after a normal
  exit, so a hook can't leave a daemon behind. On Windows the process is created
  **suspended**, put in a Job Object with `KILL_ON_JOB_CLOSE` and only then resumed, so
  nothing escapes the job. A timeout calls `TerminateJobObject`. `WaitDelay` (5s) stops a
  leftover holder of the output pipe from hanging the worker.
- **Windows:** PowerShell also gets `-ExecutionPolicy Bypass`, because the default policy
  refuses unsigned scripts. `powershell.exe` and `cmd.exe` are found under `%SystemRoot%`
  before `PATH`.
- **Privilege drop (Unix):** `hooks.user`/`group` are resolved when the server starts if
  `run_hooks` is on. As root, hooks get that uid/gid and no supplementary groups. As
  non-root, the configured user must be the server's own, otherwise **startup fails**. File
  capabilities aren't detected, so run as root to drop. An empty `user` means "as the server"
  (with a warning); `just dev-init` uses this. The hooks user needs search (`x`) permission on
  `repos.root` and `root/tmp` to reach its checkout.
- `hook.run` carries `{ref, sha, script, pusher, push_id, exit, duration, timed_out, output,
  truncated, error}`. `exit` is -1 when the hook was killed or never started. `hook.skipped`
  carries `{ref, sha, script, reason}`. Both use the system actor.
- Tested on Windows, and on Linux (WSL) both as a normal user and as root, including the drop
  to `nobody`.

---

## 10. Search (zoekt)

### 10.1 Indexing

- The indexer subscribes to `push` and `mirror.sync` events and enqueues the repo name.
- A **debounce** of `search.debounce` (default 30s) starts from the latest enqueue, so a
  burst of pushes produces one run. Workers are limited to `search.workers`.
- ~~It uses zoekt's `gitindex` package~~ **Changed in M5:** the pinned zoekt's `gitindex`
  shells out to the `git` binary (`cat-file`, `rev-parse`), which Superfund doesn't need at
  runtime. Instead, `internal/search` walks each selected ref's tree with go-git and feeds
  zoekt's `index.Builder` directly. The same blob at the same path in several refs becomes
  one document listing all of them. Ctags is off, so no `universal-ctags` is needed. Shards
  go to `root/index/`.
- **Shard names:** each build writes `<repo>@<ulid>_v16.NNNNN.zoekt` (zoekt escapes `@` to
  `%40`) and then deletes the previous generation. zoekt would normally rename the new
  shard over the old one, but on Windows the searcher keeps loaded shards memory-mapped and
  a mapped file can't be replaced. `@` can't appear in repo names, so prefixes never clash.
- A run is skipped when the selected refs and their tips equal `index/<name>/state`, so the
  startup catch-up (every repo is checked) is cheap. Runs for one repo are serialized.
- Events: `push`, `mirror.sync`, `repo.create`, `repo.restore` and `repo.set` enqueue (debounced);
  `repo.delete` drops shards and state; `repo.rename` drops the old name and forces a run
  for the new one.
- Ref selection (§10.3) is recomputed on every run. `index/<name>/state` records what was
  indexed.
- Deleting a repo (trash) removes its shards. A repo that changes visibility does not need
  a reindex, because filtering happens at query time.
- `functl reindex [REPO]` forces a run, or a full rebuild if no repo is given.
- **Queue:** a repo waiting for a worker is held once (a queued run absorbs further
  enqueues), so the queue is bounded by the number of repos and never drops one, however
  many the startup catch-up or a full reindex queues.
- **Missed events:** if the bus dropped events for the indexer (§3), it re-runs the startup
  catch-up: every repo, and every name that still has shards, is checked; a run reindexes
  what changed and drops the index of repos that no longer exist.

### 10.2 Querying

- The full zoekt query language is exposed, including `repo:`, `file:`, `lang:`,
  `branch:`, `case:` and regex.
- The **global search** page rewrites the user's query to `(<q>) -repo:^(unlisted1|…)$`.
  The unlisted set comes from `meta/`. If that set is very large, results are filtered
  after the query instead.
- **Per-repo search** forces `repo:^<name>$` and drops the visibility filter, because the
  user already has the URL.
- The searcher is zoekt's directory searcher on `root/index/`, which watches the directory
  for new shards. Results are rendered server-side with match highlighting and links to
  `blob?h=<ref>#L<n>`.
- Hard limits on time (5s) and match count protect the box. There are no per-IP limits in
  v1.
- **As implemented:** global search excludes unlisted repos with a `RepoSet`, not a regexp.
  Results show at most 50 files and 5 chunks per file, with one line of context. Query syntax
  errors are a 400 with zoekt's message. zoekt's `log/slog` output goes through charm log at
  warn level.

### 10.3 The 64-ref cap

Zoekt stores branch membership in a `uint64` mask, so **one repo can index at most 64
refs**. "All heads + tags" will go past that on real repos. Selection, in priority order:

1. The HEAD branch.
2. Other branches, newest committer date first.
3. Tags, newest tagger or commit date first.

Mirror preservation refs and timestamp refs (§11) are **never** indexed. Refs with identical
tips are deduplicated by zoekt anyway. The cap is configurable down from 64 but not up.

---

## 11. Mirrors

### 11.1 Scheduling

- Each mirror's cadence is its own `cadence`, else `repos.mirror_cadence`, with ±10% jitter.
- `mirror/<name>/state.last_sync` survives restarts, so a server that was down syncs
  overdue mirrors at startup, staggered.
- **Startup sweep.** The scheduler's first act is to check every configured mirror and
  mark each one that isn't *in sync* (never synced, last sync failed, or overdue) as due
  now. A failed sync is otherwise not retried until a full cadence later, and a sync cut
  short by a shutdown counts as failed, so without the sweep a restart could leave a
  mirror out of sync for up to a day. The sweep logs what it found; the syncs then start
  one per tick like any others.
- One sync per mirror at a time. Every sync, whether the scheduler, `functl mirror sync` or
  `functl mirror add` asked for it, is a task of the mirror service: asking for a mirror
  that is already syncing joins that sync rather than starting another. Syncs run under the
  service's context, not the asker's, so an admin's session ending doesn't cancel one; the
  server's shutdown cancels them all and waits for them.
- `functl mirror sync NAME` starts a sync and returns at once. With `--wait` it stays for the
  result and shows what changed; if the session ends first, the sync carries on.

### 11.2 Sync algorithm (never lose anything)

1. Turn the upstream into a go-git URL by stripping `git+`. `git+https://` becomes
   `https://` and `git+ssh://` becomes `ssh://`.
2. Build auth from `auth_token_*` (HTTP basic, user `x-access-token`) or `ssh_key` +
   `ssh_known_hosts`. Unknown hosts are rejected and there is no TOFU. Secrets are read at
   sync time and never logged.
3. **Fetch into staging**:
   `+refs/heads/*:refs/superfund/incoming/heads/*` and
   `+refs/tags/*:refs/superfund/incoming/tags/*`. The staging namespace makes the fetch
   itself harmless, because it can't touch visible refs.
4. Diff staging against the visible `refs/heads/*` and `refs/tags/*`. Preservation refs and
   timestamp refs are excluded from "deleted" detection.
   - **New** → create.
   - **Fast-forward** → update.
   - **Non-fast-forward** → first create `refs/heads/<b>-rewritten-<UTC YYYY-MM-DD-hh-mm>`
     at the old tip, then update.
   - **Deleted upstream** → rename to `refs/heads/<b>-deleted-<UTC …>`.
   - **Tag moved** → `refs/tags/<t>-moved-<UTC …>` at the old target, then update.
     **Tag deleted** → `refs/tags/<t>-deleted-<UTC …>`.
   - Preservation timestamps are **sync time**, because they record when the change was
     seen.
5. **Timestamp refs** (`timestamp=true`): for each branch in `timestamp_branch` whose tip
   changed this sync, create `refs/heads/<b>-<YYYY-MM-DD-hh-mm>` from **that tip's
   committer date in UTC**. If the name exists at a different sha, append `-<shortsha7>`.
   If it exists at the same sha, do nothing.
6. Set HEAD to match upstream's HEAD symref if the server advertises it; otherwise keep it.
7. Delete `refs/superfund/incoming/*`, bump `refgen`, and publish `mirror.sync` with
   `{added, updated, rewritten, deleted, timestamps, duration, error}`.

**Collisions:** if upstream creates a branch whose name equals an existing local
preservation or timestamp ref, the upstream branch wins the plain name. The local ref is
first renamed with a `-local-<shortsha>` suffix. History is never dropped.

**Mirror → normal repo:** `functl mirror convert NAME` removes the mirror block from
config, clears `meta.mirror`, and keeps all refs. From then on it is pushable.

### 11.3 As implemented in M6

- **Preserved refs are tracked by name** in `mirror/<name>/state.preserved`, not recognized
  by suffix pattern. A real upstream branch called `x-deleted-2020-01-01-00-00` is still
  mirrored normally. Only refs Superfund made itself are exempt from "deleted" detection and
  are moved aside on a collision.
- **The state is saved as each preserved ref is made**, before the ref is written, not once
  at the end of the sync. A crash in between leaves the state naming a ref that doesn't
  exist (harmless), never the reverse, which would make our ref look like an upstream branch
  deleted upstream and preserve it again.
- **Unreadable state** doesn't stop a mirror: it is logged as an error and the sync runs
  with fresh state, which then replaces it. History lives in the repo, so nothing is lost;
  the cost is that refs preserved earlier no longer look like ours and are preserved once
  more as `-deleted-` refs.
- An empty `timestamp_branch` (with `timestamp = true`) means upstream's default branch.
- An upstream that advertises no refs is an error, not "everything was deleted". A
  misconfigured URL or a wiped upstream never triggers a mass rename.
- `mirror.sync` events are published only when refs changed, when the sync failed, or when an
  admin ran it with `functl mirror sync`. Quiet scheduled syncs only update `state`, so the
  log doesn't fill with no-ops.
- The scheduler checks every 5s and starts the most overdue mirror, one at a time. Each sync
  holds the repo lock, so it can't interleave with a push to a mirror being converted.
  Syncs time out after 30 minutes. Jitter is ±10% with a floor of 1 minute.
- `functl mirror add NAME URL [--cadence --timestamp --timestamp-branch a,b --token-env
  --token-file --ssh-key --ssh-known-hosts]` refuses names of existing repos before touching
  `config.toml`. It starts the first sync at once rather than waiting for the scheduler.
- `functl mirror del NAME` stops mirroring but **keeps the repository read-only**, because
  deleting a mirror's data is too easy to do by accident. Use `mirror convert` to make it
  pushable, or `repo delete` to trash it.
- **Sync status.** Each mirror is *never synced*, *syncing*, *in sync* or *out of sync*.
  Out of sync means the last sync failed, or a sync is more than 5 minutes overdue (the
  server was down, or the scheduler fell behind), so the mirror may lag its upstream by more
  than its cadence. The status is derived from the stored state and the clock each time it
  is shown, never stored: a stored "in sync" would go on claiming so through an outage.
  `functl mirror list` shows it with the reason, `functl status` names the mirrors syncing
  and out of sync, and the repo page shows it with the reason on hover.
- The repo page shows the upstream, the last successful sync and the sync status.
- **Index status.** Mirrors show when search last indexed them or, while a run is pending,
  where it stands: *waiting* (debouncing after a change), *queued* (waiting for a worker) or
  *indexing*. `functl mirror list` has an INDEXED column with the same, marking a failed
  last run; the repo page shows it after the sync status.

---

## 12. Event log

### 12.1 Event types

| Type | Scope | Payload |
|---|---|---|
| `push` | repo | pusher name+fp, remote addr, created?, commands `[{ref, old, new, kind}]` where kind ∈ create/ff/force/delete |
| `repo.create` / `repo.delete` / `repo.rename` / `repo.lock` / `repo.unlock` / `repo.visibility` / `repo.set` | repo + global | actor, before/after |
| `key.add` / `key.del` | global | actor, fingerprint, comment |
| `mirror.add` / `mirror.del` / `mirror.convert` | global + repo | actor, upstream (credentials stripped) |
| `mirror.sync` | repo | result counts, error |
| `hook.run` / `hook.skipped` | repo | ref, sha, exit, duration, timed_out, output (truncated) |
| `repo.restore` | repo + global | actor, trash id |
| `admin.*` | global | `functl` invocations not covered above (reindex, gc, cache flush, config reload, trash purge), plus automatic trash expiry (`admin.trash.purge`, system actor) |

### 12.2 Per-repo vs global

- Every repo-scoped event is written to `ev/r/<name>/`.
- The **global log** (`ev/g/`) gets every global-scoped event. It also gets repo events
  from repos whose `meta.global_log=true`.
- **Default:** `global_log=true` for public repos and `false` for unlisted ones, so an
  unlisted repo does not leak into the global feed. Toggle with
  `functl repo set NAME global-log on|off`. **(default — interpretation of "global log for
  global actions + selected repos")**
- Event IDs are ULIDs, so prefix scans come out in time order. Retention uses Badger TTL
  from `log.retention`.

### 12.3 Web visibility

Full detail is published, **remote IP addresses included** (decided), along with full
fingerprints and hook output. See §16 for the privacy note.

---

## 13. Chain-push (reserved, not implemented)

- `[[repos.push_mirror]]` is parsed and validated, and a warning is logged that it is
  inactive.
- Event bus subscriber slot `pushmirror` exists as a no-op.
- Reserved Badger prefix `pushmirror/<repo>/<remote>/state` (last pushed tips, last error,
  retry backoff).
- The intended design: on `push`, queue a debounced job, then `go-git Remote.Push` with
  `+refs/heads/*` and `+refs/tags/*` (configurable), using exponential backoff. Every
  attempt is logged.

---

## 14. Web UI

Gin, `html/template`, one embedded CSS file, and a small amount of JS: line-anchor
highlighting, copy-clone-URL, and lazy blame loading. Every page works without JS.
Refs go in query parameters, cgit style (`?h=<ref>` or `?id=<sha>`), because branch names
contain `/` and would make path routing ambiguous.

### 14.1 Routes

| Route | Page |
|---|---|
| `GET /` | repo index (public only): name, description, last push, mirror badge |
| `GET /search?q=` | global zoekt search |
| `GET /log` · `GET /log.atom` | global event log / feed |
| `GET /repo/:name` | summary: README (from HEAD root), clone URLs, recent commits, branches, tags |
| `GET /repo/:name/tree/*path?h=` | directory listing (+ README in that dir if present) |
| `GET /repo/:name/blob/*path?h=` | highlighted file, line anchors |
| `GET /repo/:name/raw/*path?h=` | raw bytes, `Content-Type` sniffed but **never** `text/html` (served as `text/plain` + `X-Content-Type-Options: nosniff`) |
| `GET /repo/:name/blame/*path?h=` | blame (cached) |
| `GET /repo/:name/commits?h=&path=` | paginated log |
| `GET /repo/:name/commit/:sha` | commit + diff (with size limits) |
| `GET /repo/:name/refs` | branches + tags |
| `GET /repo/:name/search?q=` | per-repo search |
| `GET /repo/:name/events` · `/events.atom` | per-repo event log / feed |
| `GET /repo/:name/commits.atom?h=` | commit feed |
| `GET /repo/:name/snapshot/:file` | `<name>-<ref>.zip` / `.tar.gz`; ref resolved to sha first |
| `GET /repo/:name.bundle?h=` | git bundle (all refs, or one ref) |
| `GET /repo/:name.git/info/refs?service=git-upload-pack` | smart HTTP advertisement |
| `POST /repo/:name.git/git-upload-pack` | smart HTTP fetch |
| `* /repo/:name.git/git-receive-pack` / `?service=git-receive-pack` | **403** "read-only; push over SSH" |

Gin's router may not accept `:name` and `:name.git` / `:name.bundle` as siblings. If not,
`/repo/*rest` is sent to a small hand-written dispatcher. **(implementation detail)**

### 14.2 Rendering and safety

- **Light and dark.** The UI follows the browser's `prefers-color-scheme`; there is no
  switch and no script involved. `style.css` takes every colour from variables defined
  once for light and once, under the media query, for dark. `chroma.css` carries the
  `github` and `github-dark` styles, each inside its own media query so exactly one
  applies.
- **Highlighting:** chroma v2, using CSS classes rather than inline styles. Files over 1 MiB
  or detected as binary are not highlighted and get a raw link.
- **README:** goldmark (GFM) passed through bluemonday UGC policy. Relative links and
  images are rewritten to `blob` / `raw` URLs at the same ref.
- **Diffs** are capped per file and in total, with a "diff too large" fallback.
- **Headers:** a strict CSP (`default-src 'self'`, no inline script) and
  `X-Frame-Options: DENY`.
- **Remote address:** taken from `X-Forwarded-For` only when the peer is in
  `trusted_proxies`.

### 14.2.1 As implemented in M3

- **Routing:** gin can't put `:name` and `:name.git` side by side, so `/repo/*rest` goes to a
  hand-written dispatcher (`internal/web/server.go`). Git endpoints work with or without
  `.git`; a browser opening the clone URL is redirected to the summary.
- **Route changes from §14.1:** the per-repo event log is `/repo/:name/log`; path history
  is `/repo/:name/commits/*path` (not `?path=`). `?id=` is accepted as a synonym for `?h=`.
  Blame, search, snapshots, bundles and Atom feeds are not in M3.
- **Look:** vendored Open Props (MIT) plus one stylesheet, light only. The only script is
  `static/app.js`: two vanilla web components, `<sf-time>` (relative times) and
  `<sf-copy>` (copy button on clone URLs). Without JS the page shows absolute UTC times
  and select-on-focus inputs. The ref picker and clone menu are `<details>`, no JS.
- **Tree pages** show the last commit touching each entry, from a first-parent walk
  cached in Badger under `cache/c/<repo>/lastchanges/<commit>/<dir>` (immutable, so never
  invalidated; dropped with the repo's cache). A page view walks at most 2000 commits.
  If entries are still undated then, the page shows what it has and says so, and a
  background walk (two at a time, progress saved every 10,000 commits) finishes the
  job for the next view. A walk stopped by a read error or by the request ending isn't
  cached.
- **Raw:** text is `text/plain; charset=utf-8`, PNG/JPEG/GIF/WebP/ICO/BMP get their image
  type, anything else is an `application/octet-stream` attachment. SVG is deliberately
  not served as an image. Raw responses carry `CSP: sandbox; default-src 'none'`.
- **Limits:** blobs over 4 MiB are not shown inline; commit pages go 50 per page, at most
  50 000 deep; page rendering has a 30 s deadline (clones don't).
- **Smart HTTP:** request bodies are capped at 16 MiB (after gzip), dumb-HTTP paths and
  requests without `?service=` get a 403 asking for a newer git.
- **TLS:** `tls_cert`/`tls_key` or `autocert_domains` (TLS-ALPN-01 on the same port, cache
  in `<root>/autocert`); otherwise plain HTTP, normally behind a reverse proxy.

### 14.3 Archives and bundles

- Snapshots: zip and tar.gz built by walking the go-git tree at the resolved commit. Paths
  are prefixed `<name>-<shortsha>/`.
- Bundles: go-git has **no bundle writer**, so this writes the v2 format directly: the header
  `# v2 git bundle\n`, ref lines, a blank line, then a packfile from go-git's packfile
  encoder over the reachable object set.
- **Cache:** the cache key is the commit sha for snapshots and a hash of the included ref
  tips for bundles. On the first request the archive is streamed to the client while being
  teed to `root/tmp/`, then renamed into `root/cache/archives/`. If the client disconnects,
  the partial file is discarded. `singleflight` ensures concurrent identical requests do
  the work once. LRU eviction by atime keeps the total under `cache.archive_max`.

**As implemented (M4, `internal/archive`):**

- Routes: `/repo/NAME/snapshot/NAME-REF.zip|.tar.gz` (`.tgz` too). `?h=` wins over the ref in
  the file name, so branch names containing `/` still work; a file name without the
  `NAME-` prefix means the default branch. `/repo/NAME.bundle` bundles every branch and
  tag plus `HEAD` (so `git clone x.bundle` checks out the default branch); `?h=` limits it
  to one branch or tag. `refs/superfund/*` is never bundled.
- Cache files: `cache/archives/<repo>/<sha>.<ext>` and `<sha256(ref lines)[:32]>.bundle`.
  LRU uses **mtime**, bumped on every hit, because atime is often disabled. Eviction runs
  after each new file is stored. Followers of a failed shared build (first client hung up)
  build their own copy uncached rather than fail.
- Snapshots keep git modes (755/644), store symlinks as symlinks, skip submodules, and
  carry the commit ID in the zip comment / tar pax header, like `git archive`.
- Downloads are exempt from the 30 s page deadline. A repo's archives are deleted when it
  is renamed or deleted. `cache.archive_max = 0` disables caching (built every time).

### 14.4 Commit graph

- The Commits page draws history as a graph, like `git log --graph`, with branch and tag
  labels on their commits. "All branches" (`?all=1`) starts from every branch and tag tip.
  History of a path (`/commits/<path>`) stays a plain list, because path filtering removes
  the parentage the graph would draw.
- **Order** is git's `--date-order`. The server collects the page plus 500 commits, newest
  first by committer time, then topo-sorts them (Kahn's algorithm, newest first among the
  ready commits). Children always come before parents, even with equal timestamps or clock
  skew inside that window.
- **Lanes** are assigned from the first commit, even on later pages, so lines join up
  across pages. A parent that another lane is already waiting for joins that lane at once.
  Freed lanes are reused, and lanes keep their colour.
- **Index.** Each view's layout is computed once and kept in Badger: views are "all", one
  per ref (`ref:<full name>`) and one per bare commit (`?h=<sha>`, immutable). Keys:
  `cache/c/<repo>/graphmeta/<view id>` (tips, row count, generation) and
  `cache/c/<repo>/graph/<view id>/<gen>/<chunk>`, 1000 rows per chunk numbered up from the
  oldest row, all with a 7-day TTL (refreshed on every write). A build lays out
  `maxCommitsSkip + 50` rows (+500 for the date-order margin); a page is a chunk read plus
  50 commit lookups.
- **Updates.** Pushes (and mirror syncs, restores) refresh the repo's cached views in the
  background; a page that finds its view's tips changed does the same, so missed events
  and restarts cost only the first view. If every old tip is still a tip or a parent of a
  new commit, the new commits are laid out on their own and put **above** the old rows; a
  line into an old commit runs down a lane free in the rows it crosses, and only the rows
  it touches (usually just the top chunk) are rewritten. Otherwise — force push, deleted
  ref, more than 5000 new commits — the view is rebuilt under a new generation. New
  commits always sort above old rows, like `--topo-order`; a fresh build would interleave a
  late-merged branch by date. One build runs per view; a page waits up to 3 s for it, then
  lays out just its own rows directly (also the fallback when the store is missing or an
  entry is corrupt, which is dropped).
- **Drawing.** Each row is sent as a short string, e.g. `1.2m i1.2 o1.2 o2.5 p0.0` (node in
  lane 1, colour 2, a merge; a line in from the top of lane 1, lines out to lanes 1 and 2,
  lane 0 passing by). The `<sf-graph>` web component turns it into an `<svg>` of `<use>`s
  of eight fragments defined once in the page (vertical, half verticals, S-curves in and
  out, node, merge node, stub); CSS places them from `--x`/`--d` custom properties set
  through the CSSOM, so the CSP needs no inline styles. Colours are `.g0`–`.g7`. Rows are
  34px and lines overdraw by 1px so rows join. Without JavaScript the list still works,
  just without the graph. Very wide graphs are clipped at 30rem.

### 14.5 Signed commits

`internal/sigs` checks the `gpgsig` header of each commit shown. The result is one of three
badges:

| Badge | Meaning |
|---|---|
| **Verified** | An SSH signature (`gpg.format=ssh`, PROTOCOL.sshsig, namespace `git`, sha256/sha512), valid over the commit, made by a key in the **keys file or `admin_keys`**: the keys allowed to push here. |
| **Unverified** | Well-formed, but the signer can't be confirmed: an SSH key not registered here, or any GPG/X.509 signature. The server keeps no PGP keyring. The GPG issuer key ID is shown. |
| **Bad signature** | It doesn't match the commit (it was altered after signing) or can't be parsed. |

- The commit page explains the result in a `<details>` popover: type, signer, key
  fingerprint or ID, and why. Lists show a compact badge with a tooltip. Unsigned commits
  show nothing.
- The signer is the key's name in the keys file. Git's `allowed_signers` ties keys to email
  addresses; Superfund's keys have none, so the committer email is **not** checked against
  the key.
- Removing a key from the keys file turns its old commits from Verified into Unverified.
- Signed tags are checked by the same code (`sigs.Tag`) but not shown yet.
- Not yet: a PGP keyring (`[server] pgp_keys`) to verify GPG signatures.

---

## 15. `functl`

Open to every authorized key, with two tiers (below). Output is plain text to the SSH
session. The exit code is 0 on success, 1 on failure and 2 on a usage error. Every mutating
command writes an event attributed to whoever ran it, including their remote address. Flags may appear anywhere among the
arguments. Arguments are split by sshd's strict word parser (§6.2), so text containing
quotes or shell metacharacters must be quoted.

**Who gets what.** The command tree is built for the caller. A command or flag the caller
may not use is never added to it, so it is absent from `functl help` and using it is the
same usage error (exit 2, `unknown command` / `unknown flag`) as a misspelt one. sshd does
no gating of its own.

- **Any push key:** `repo list|show|create|rename|describe|set-head|set|hooks|delete`,
  `mirror sync` and `cache flush <repo>` (the repo is required).
- **Admins only:** `key …`, `trash …`, `log`, `status`, `config reload`, `reindex`,
  `repo visibility|lock|unlock`, `repo list --all`, `repo create --unlisted`,
  `mirror list|add|del|convert`, `cache flush` with no repo, and the `path` row of
  `repo show`.
- Someone who is not an admin may change, rename or delete a repository only if they may
  push to it (§8, `githost.Service.CanPush`): not a locked repo, not a mirror, and not one
  whose `.push-keys` omits their key. So `repo lock` freezes a repository's settings as
  well as its refs. Creating a repository needs no more than a push does.

Implemented (M2):

```
functl help [command]
functl key list
functl key add <authorized_keys line>       # may be unquoted; words are rejoined
functl key del <SHA256:fingerprint>         # "SHA256:" prefix optional

functl repo list [--all]                    # all live repos; --all adds the trash
functl repo show <name>                     # settings, HEAD, branch/tag counts, path
functl repo create <name> [--description text] [--unlisted]
functl repo rename <old> <new>
functl repo describe <name> <text…>         # raw text; no text clears it
functl repo visibility <name> public|unlisted
functl repo set-head <name> <branch>        # branch must exist
functl repo set <name> global-log on|off|default
functl repo hooks <name> [--enabled on|off|default] [--timeout 5m|default] [--max-output 4MiB|default] [--reset]
functl repo lock <name>
functl repo unlock <name>
functl repo delete <name>                   # → trash
functl trash list
functl trash restore <id> [newname]
functl trash purge <id> | --expired

functl log [<repo>] [--since 24h] [--type push|repo.] [-n 50] [--before ID]
functl status
functl config reload                        # the only way to reload on Windows
functl cache flush [<repo>]
functl reindex [<repo>]                     # M5: forced run; all repos if none given
```

Planned, and not listed in `functl help` until they exist:

```
functl mirror list|add|del|sync|convert …   # M6
functl gc [<repo>]                          # M8
```

- `key add` and `key del` edit the keyfile at the text level: append a line, or remove
  lines by fingerprint. Comments and ordering are kept. The write is atomic and leaves a
  `.bak`. Admin keys live only in `config.toml`. `key add` refuses an admin key, and
  `key del` refuses one that is only an admin key.
- Names that `config.toml` uses for mirrors can't be created, renamed onto, renamed from
  or deleted with `functl`, because the next reload would fight the change.
- A rename moves the directory and the metadata, and moves the repo's event log
  (`ev/r/<old>/` → `ev/r/<new>/`, keeping each entry's TTL). Stored events keep the name
  they were recorded under. Once search exists (M5), a rename will also drop the repo's
  shards and enqueue a reindex.
- `status` will gain index and hook queue depths and mirror next-runs as those
  milestones land.
- Trash is purged automatically after `repos.trash_retention`. `trash purge` is
  permanent and does not ask for confirmation.

---

## 16. Risks and open items

| # | Risk | Mitigation / status |
|---|---|---|
| R1 | **In-repo hooks = arbitrary code execution for every keyholder.** | Accepted (decided). Mitigated by the privilege drop, clean env, timeout and throwaway checkout. No sandbox in v1. Windows has no privilege drop at all. |
| R2 | **Public IPs and fingerprints in the web event log.** IP addresses are personal data in some jurisdictions. | Decided as-is. `log.web_show_remote_addr` exists so this can be turned off without a code change. |
| R3 | Protocol limits: no protocol v2, no shallow/partial clone, no thin packs, pushes are not atomic across refs. (Connectivity is now checked before a push's objects are kept, §7.2.) | Accepted. The protocol loops in `internal/gitproto` are small and covered by end-to-end tests with real `git`/`ssh` (clone, incremental fetch, force push, tags, refusals). |
| R4 | Zoekt has **no tagged releases** (pseudo-versions only), brings a heavy dependency tree (gRPC, protobuf, opentracing), and caps at 64 refs per repo. | Pin a pseudo-version and wrap behind `internal/search` so it can be replaced. The ref cap is handled by §10.3. A probe build (2026-12-06) of zoekt `index`/`query`/`search` + go-git server + wish/log v2 succeeded for windows/linux/freebsd/darwin amd64 (~31 MB binary). |
| R5 | `functl` editing `config.toml` is text surgery. | Re-parse and validate before an atomic rename, keep a `.bak`, refuse ambiguous edits, detect concurrent external edits. |
| R6 | Lowercasing repo names. | Chosen for cross-platform safety. Revisit if mixed case is wanted. |
| R7 | `.push-keys` takes effect one push late (pre-push authority). | Intended. Documented in the README. |
| R8 | Event log of `push` from an unlisted repo leaking into the global feed. | `global_log` defaults to off for unlisted repos. |
| R9 | Hook output may contain secrets that a hook printed, and it is shown publicly. | Documented: hook output is public. |

---

## 17. Milestones

Each milestone is a branch and PR, with an integration test suite that drives a real `git`
client against the server. `git` is needed only for tests and the tests are skipped if it
is absent.

1. **M0 – skeleton:** config (+validation, durations), charm log, Badger store + schema
   version, repo manager (names, create, meta, trash), keys (parse, fingerprint, watch,
   atomic rewrite), event bus + log writer.
2. **M1 – SSH git:** wish server, auth, dispatch, help text, upload-pack, receive-pack with
   pre-authorization, auto-create, HEAD selection, push kinds, `push` events.
3. **M2 – functl:** key, repo, trash, log, status, config reload.
4. **M3 – web core:** index, summary, tree, blob (chroma), raw, commits, commit/diff, refs,
   README, smart-HTTP clone, receive-pack 403, security headers, proxy handling, optional
   TLS/autocert.
5. **M4 – archives:** zip, tar.gz, bundle writer, tee-to-cache, singleflight, LRU.
6. **M5 – search:** zoekt indexer queue + debounce, ref selection, searcher, global and
   per-repo pages, unlisted filtering, `functl reindex`.
7. **M6 – mirrors:** scheduler, auth, staging fetch, preservation, timestamp refs, HEAD
   sync, `functl mirror *` including config.toml editing.
8. **M7 – hooks:** runner, per-repo queue, checkout, clean env, Unix privilege drop,
   Windows invocation + Job Object kill, per-repo overrides.
9. **M8 – polish:** blame (cached), Atom feeds (global log, repo events, commits), event
   pages, gc, cache flush, docs.

---

## 18. Dependencies (pinned at M0)

| Module | Version seen 2026-12-06 |
|---|---|
| `github.com/go-git/go-git/v5` | v5.19.4 |
| `charm.land/wish/v2` | v2.0.6 |
| `charm.land/log/v2` | v2.0.1 |
| `github.com/gin-gonic/gin` | v1.12.0 |
| `github.com/dgraph-io/badger/v4` | v4.9.6 |
| `github.com/sourcegraph/zoekt` | pseudo-version `v0.0.0-20261202210104-d3b208e5cdb0` |
| `github.com/pelletier/go-toml/v2` | v2.4.3 (config + positional parser for functl edits) |
| `github.com/alecthomas/chroma/v2` | v2.27.0 |
| `github.com/yuin/goldmark` | v1.8.7 |
| `github.com/microcosm-cc/bluemonday` | v1.0.27 |
| `github.com/fsnotify/fsnotify` | (already transitive via zoekt) |
| `github.com/oklog/ulid/v2` | event IDs |
| `golang.org/x/sync/singleflight` | archive dedup |
