package store

// Keyspace (DESIGN.md §5.2). Keys are "/"-separated. Repo names can't contain
// "/" (names.Validate), so a repo prefix never matches another repo's keys —
// except that "foo" is a byte prefix of "foobar", which is why every prefix
// helper below ends in "/".

import "strconv"

var (
	KeySchemaVersion = []byte("schema/version")

	PrefixRepoMeta    = []byte("meta/repo/")
	PrefixGlobalEvent = []byte("ev/g/")
	PrefixTrash       = []byte("trash/")
	PrefixCache       = []byte("cache/")
)

func join(parts ...string) []byte {
	n := len(parts) - 1
	for _, p := range parts {
		n += len(p)
	}
	b := make([]byte, 0, n)
	for i, p := range parts {
		if i > 0 {
			b = append(b, '/')
		}
		b = append(b, p...)
	}
	return b
}

// KeyRepoMeta is meta/repo/<name>.
func KeyRepoMeta(name string) []byte { return join("meta", "repo", name) }

// PrefixRepoEvents is ev/r/<name>/.
func PrefixRepoEvents(name string) []byte { return join("ev", "r", name, "") }

// KeyRepoEvent is ev/r/<name>/<id>.
func KeyRepoEvent(name, id string) []byte { return join("ev", "r", name, id) }

// KeyGlobalEvent is ev/g/<id>.
func KeyGlobalEvent(id string) []byte { return join("ev", "g", id) }

// KeyRefGen is refgen/<name>, bumped on every ref change (§5.2 cache rule).
func KeyRefGen(name string) []byte { return join("refgen", name) }

// KeyTrash is trash/<id>.
func KeyTrash(id string) []byte { return join("trash", id) }

// PrefixRepoCache returns both cache prefixes for one repo, so they can be
// dropped together.
func PrefixRepoCache(name string) [][]byte {
	return [][]byte{join("cache", "c", name, ""), join("cache", "r", name, "")}
}

// KeyMirrorState is mirror/<name>/state.
func KeyMirrorState(name string) []byte { return join("mirror", name, "state") }

// KeyIndexState is index/<name>/state.
func KeyIndexState(name string) []byte { return join("index", name, "state") }

// KeyLastChange is cache/c/<name>/lastchanges/<commit>/<dir>: the last
// commit to touch each entry of a directory, as seen from <commit>, and
// where the walk that finds them has got to. Commit IDs are immutable, so
// these entries never go stale; they only go away with the repo's cache.
// (Entries under "lastchange", without the s, are an older format that
// could not record an unfinished walk; nothing reads them any more.)
func KeyLastChange(name, commit, dir string) []byte {
	return join("cache", "c", name, "lastchanges", commit, dir)
}

// PrefixGraphMeta is cache/c/<name>/graphmeta/: one entry per cached
// commit-graph view of the repo (internal/web), so a push can find the
// views it affects without reading their rows.
func PrefixGraphMeta(name string) []byte { return join("cache", "c", name, "graphmeta", "") }

// KeyGraphMeta is cache/c/<name>/graphmeta/<view>. <view> is an opaque ID
// the caller derives from the view (it must not contain "/").
func KeyGraphMeta(name, view string) []byte { return join("cache", "c", name, "graphmeta", view) }

// KeyGraphChunk is cache/c/<name>/graph/<view>/<gen>/<chunk>: one chunk of
// a commit-graph view's rows. A rebuild writes a new <gen> before pointing
// the meta entry at it, so readers never mix two builds.
func KeyGraphChunk(name, view, gen string, chunk int) []byte {
	return join("cache", "c", name, "graph", view, gen, strconv.Itoa(chunk))
}
