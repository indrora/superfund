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

[server.http]
port=8080
host="127.0.0.1"

[server.hooks]
# Run post-push hooks?
run_hooks=true
# Where to run them?
user="nobody"
group="nobody"


[repos]
# Allowed SSH keys that are allowed to push 
keyfile="my_keys"
# Where to keep files
root="my_repos"
mirror_cadence="1d"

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

* keyfile: SSH authorized_keys file that says who can push
* root: data root
* root/db/ -> BadgerDB for accounting (logs, etc.)
* root/repos/... -> git repo data

## Mirror repos

A mirror repo is a read-only pull of a remote; pushes are rejected. These are mirrored on a cadence, either on a per-repo or global basis. 

Setting the "timestamp" options enables adding a git branch reference to mark the HEAD of specific branches after pulling. The timestamp is derived from the HEAD of that branch's most recent commit, rather than the timestamp of retrieval.

## Usage

Any key that is in the keyfile can push to any repo; pushing to a repo that doesn't exist creates it. If the repo's default branch has a file called `.push-keys`, only keys in both the keyfile and `.push-keys` may push (admins always can). The `.push-keys` from *before* a push is the one that counts.

```sh
git remote add superfun ssh://git@my.superfund.site:2323/repo/myrepo.git
git push superfun main
```

Anonymous clones go over HTTP (read-only):

```sh
git clone https://my.superfund.site/repo/myrepo.git
```

See [docs/DESIGN.md](docs/DESIGN.md) for the full design.

## functl

The tool `functl` is available to those who are on the admin ssh key list.

```
functl key add ssh-ed25519....          # allow a key to push
functl key list                         # list admin and push keys
functl key del FINGERPRINT              # remove a key by fingerprint
functl repo list [--all]                # list repositories (and the trash)
functl repo lock REPO                   # no pushes, except by admins
functl repo unlock REPO
functl repo delete REPO                 # move to the trash; `functl trash restore` undoes it
functl log [REPO]                       # who pushed what, and every admin change
functl status
functl config reload                    # reload config.toml and the keyfile
functl help                             # everything else
```

usage:

```sh
ssh -p 2323 git@my.superfund.site functl ...
```

## Web interface

tl;dr it's a clone of cgit but with the ability to download a snapshot in zip/tar at a specific commit, head, etc. or download a bundle containing the history.
