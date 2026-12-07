package store

// Keyspace (DESIGN.md §5.2). Keys are "/"-separated. Repo names can't contain
// "/" (names.Validate), so a repo prefix never matches another repo's keys —
// except that "foo" is a byte prefix of "foobar", which is why every prefix
// helper below ends in "/".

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

// KeyLastChange is cache/c/<name>/lastchange/<commit>/<dir>: the last commit
// to touch each entry of a directory, as seen from <commit>. Commit IDs are
// immutable, so these entries never go stale; they only go away with the
// repo's cache.
func KeyLastChange(name, commit, dir string) []byte {
	return join("cache", "c", name, "lastchange", commit, dir)
}
