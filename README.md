# Superfund: A git server for throwing shit onto the internet

Superfund is a simple git server that provides 

* An SSH interface to push code to
* A web interface to read code/browse repositories

## Structure

config.toml:

```toml
[server]
name="Super fun git server"
# These keys can always push (except mirrors)
admin_keys= ["ssh-ed25519 ..."]

[server.ssh]
port=2323
host="127.0.0.1"
user="git"
# host_key="host_ed25519"          # relative to repos.root; made on first run
# public_url="ssh://git@my.superfund.site:2323"   # what clone URLs show

[server.http]
port=8080
host="127.0.0.1"
# public_url="https://my.superfund.site"
trusted_proxies=["127.0.0.1/32", "::1/128"]   # who may set X-Forwarded-For
# Optional TLS: either a cert and key, or Let's Encrypt, not both.
# tls_cert="/etc/superfund/cert.pem"
# tls_key="/etc/superfund/key.pem"
# autocert_domains=["my.superfund.site"]

[server.hooks]
# Run post-push hooks? Anyone who can push can run code. Think first.
run_hooks=false
# Who to run them as (Unix; needs root to switch user)
user="nobody"
group="nobody"
timeout="60s"
max_output="1MiB"
workers=2          # hooks running at once, across all repos


[repos]
# Allowed SSH keys that are allowed to push 
keyfile="my_keys"
# Where to keep files
root="my_repos"
mirror_cadence="1d"
trash_retention="7d"   # deleted repos are purged after this

[log]
retention="90d"        # 0 keeps events forever
web_show_remote_addr=true

[search]
max_refs_per_repo=64   # zoekt can't do more than 64
debounce="30s"         # wait this long after a push before indexing
workers=1

[cache]
archive_max="2GiB"     # disk used by cached snapshots and bundles

[[repos.mirror]]
# name for the repo
name="myMirroredRepo"
# where it comes from
upstream="git+https://github.com/some/none"
# mark a branch by attaching a new branch with $branchname-YYYY-MM-DD-hh-mm
timestamp=true
timestamp_branch=["main"]
cadence="2h"

```

Files:

Relative paths are relative to the directory `config.toml` is in. Durations take `s`, `m`, `h` and `d`; sizes take `KiB`, `MiB` and `GiB`. Unknown keys are an error, so a typo doesn't silently do nothing. See [config.example.toml](config.example.toml).

`functl config reload` (or SIGHUP on Unix) reloads most settings. Listener addresses, TLS, `trusted_proxies`, `repos.root`, `repos.keyfile`, `hooks.user`/`group`, `hooks.workers` and `search.workers` need a restart; a reload that changes them logs a warning and keeps the old values.

Files:

* keyfile: SSH authorized_keys file that says who can push
* root: data root
* root/host_ed25519 -> SSH host key, made on first run
* root/db/ -> BadgerDB for accounting (logs, etc.)
* root/repos/... -> git repo data
* root/trash/ -> deleted repos, until `trash_retention` runs out
* root/index/ -> search index (zoekt shards); safe to delete, `functl reindex` rebuilds it
* root/cache/archives/ -> cached snapshots and bundles; safe to delete
* root/tmp/ -> hook checkouts and incoming pushes; emptied at startup
* root/autocert/ -> Let's Encrypt certificates, if `autocert_domains` is set

## Mirror repos

A mirror repo is a read-only pull of a remote; pushes are rejected. These are mirrored on a cadence, either on a per-repo or global basis. 

Setting the "timestamp" options enables adding a git branch reference to mark the HEAD of specific branches after pulling. The timestamp is derived from the HEAD of that branch's most recent commit, rather than the timestamp of retrieval.

## Usage

Any key that is in the keyfile can push to any repo; pushing to a repo that doesn't exist creates it. If the repo's default branch has a file called `.push-keys`, only keys in both the keyfile and `.push-keys` may push (admins always can). The `.push-keys` from *before* a push is the one that counts.

```sh
git remote add superfun ssh://git@my.superfund.site:2323/repo/myrepo.git
git push superfun main
```

To delete a repository by pushing, delete every other branch and tag first, then the default branch:

```sh
git push origin :old-branch :refs/tags/v1
git push --force origin :main
```

The default branch can only go last (the server tells you so if you try earlier). Deleting it moves the repository to the trash, where an admin can restore it with `functl trash restore`.

Anonymous clones go over HTTP (read-only):

```sh
git clone https://my.superfund.site/repo/myrepo.git
```

See [docs/DESIGN.md](docs/DESIGN.md) for the full design.

## functl

Everyone with a key can run `functl`; what it offers depends on the key. Anyone who can push has the everyday commands:

```
functl repo list                        # list repositories
functl repo show REPO                   # one repository's settings
functl repo create REPO [--description TEXT]
functl repo rename OLD NEW              # its event log moves too
functl repo describe REPO TEXT...       # no text clears it
functl repo set-head REPO BRANCH        # change the default branch
functl repo set REPO global-log on|off|default
functl repo hooks REPO [--enabled on|off|default] [--timeout 5m] [--max-output 4MiB] [--reset]
functl repo delete REPO                 # move to the trash
functl mirror sync NAME [--wait]        # start a sync now; --wait shows what changed
functl cache flush REPO                 # drop a repository's cached data; it is rebuilt
functl help [COMMAND]
```

They can change, rename or delete only a repository they could push to: not a locked one, not a mirror, and not one whose `.push-keys` leaves their key out.

Those on the admin ssh key list have all of the above on every repository, and the rest. To anyone else the commands and flags below don't exist: they are not in `functl help`, and running one is an "unknown command" (or "unknown flag") error.

```
functl key add ssh-ed25519....          # allow a key to push
functl key list                         # list admin and push keys
functl key del FINGERPRINT              # remove a key by fingerprint

functl repo list --all                  # also list the trash
functl repo show REPO                   # also shows its path on the server
functl repo create REPO --unlisted      # create it hidden from listings
functl repo visibility REPO public|unlisted
functl repo lock REPO                   # no pushes or functl changes, except by admins
functl repo unlock REPO

functl mirror list                      # sync status, last and next sync of each mirror
functl mirror add NAME UPSTREAM [--cadence 6h] [--timestamp] [--timestamp-branch main,dev]
                  [--token-env VAR | --token-file F | --ssh-key K --ssh-known-hosts H]
functl mirror del NAME                  # stop mirroring; the repo stays, read-only
functl mirror convert NAME              # make a mirror an ordinary, pushable repo

functl trash list
functl trash restore ID [NEWNAME]
functl trash purge ID | --expired       # delete for good

functl log [REPO] [--since 24h] [--type push] [-n 50] [--before ID] [-v]
functl status
functl config reload                    # reload config.toml and the keyfile
functl reindex [REPO]                   # rebuild the search index
functl cache flush                      # drop all cached data; it is rebuilt
```

`mirror add` and `mirror del` edit `config.toml` for you (keeping a `.bak`) and reload.

Descriptions are one line of printable text, at most 500 characters; control characters (including newlines and terminal escapes) are refused, since descriptions end up in admins' terminals.

usage:

```sh
ssh -p 2323 git@my.superfund.site functl ...
```

## Web interface

tl;dr it's a clone of cgit but with the ability to download a snapshot in zip/tar at a specific commit, head, etc. or download a bundle containing the history.

It also has code search (zoekt) across every listed repo, and per repo. Unlisted repos are served to anyone with the URL but kept out of the index page and global search.

Big files aren't shown inline: a file over 4 MiB, or with more than 20,000 lines, gets a link to the raw file instead. Files over 1 MiB are shown without syntax highlighting.
