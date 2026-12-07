package config

// Text-level edits of config.toml for functl (DESIGN.md §4.1). There's no
// mainstream TOML writer that keeps comments, so mirrors are added by
// appending a block and removed by cutting their block's lines. Every edit
// is checked by re-parsing the result and comparing it with what was
// intended; anything surprising is refused, and the admin is told to edit
// by hand.

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"strings"
	"sync"

	"github.com/indrora/superfund/internal/fsutil"
	"github.com/pelletier/go-toml/v2"
)

// ErrEditByHand means an automatic edit wasn't safe.
var ErrEditByHand = errors.New("can't edit config.toml safely; please edit it by hand")

var (
	editMu         sync.Mutex // serializes functl edits within this process
	mirrorHeaderRe = regexp.MustCompile(`^\s*\[\[\s*repos\s*\.\s*mirror\s*\]\]\s*(#.*)?$`)
)

// startsWith reports whether line's first non-blank text is prefix: "[" for a
// table header, "#" for a comment.
func startsWith(line, prefix string) bool {
	return strings.HasPrefix(strings.TrimSpace(line), prefix)
}

// EditFile applies edit to the config file at path. The result must parse
// and validate, and check(old, new) must accept it. The file is written
// atomically with a .bak of the previous version, and only if nobody changed
// it on disk in the meantime.
func EditFile(path string, edit func([]byte) ([]byte, error), check func(old, new *Config) error) error {
	editMu.Lock()
	defer editMu.Unlock()

	return fsutil.EditFile(path, 0o600, func(data []byte) ([]byte, error) {
		if data == nil {
			// A missing config is never created by an edit.
			return nil, fmt.Errorf("%s: %w", path, os.ErrNotExist)
		}
		oldCfg, err := Parse(data, path)
		if err != nil {
			return nil, fmt.Errorf("the current config doesn't load, so it won't be edited: %w", err)
		}
		newData, err := edit(data)
		if err != nil {
			return nil, err
		}
		newCfg, err := Parse(newData, path)
		if err != nil {
			return nil, fmt.Errorf("%w (the edit would make it invalid: %v)", ErrEditByHand, err)
		}
		if check != nil {
			if err := check(oldCfg, newCfg); err != nil {
				return nil, fmt.Errorf("%w (%v)", ErrEditByHand, err)
			}
		}
		return newData, nil
	})
}

// mirrorBlock is the line span [start, end) of one [[repos.mirror]] table,
// including comment lines directly above its header.
type mirrorBlock struct {
	start, end int
	name       string
}

func splitLines(data []byte) []string {
	s := strings.ReplaceAll(string(data), "\r\n", "\n")
	return strings.Split(s, "\n")
}

// mirrorBlocks finds every [[repos.mirror]] block and its name line.
func mirrorBlocks(lines []string) []mirrorBlock {
	var out []mirrorBlock
	for i := range lines {
		if !mirrorHeaderRe.MatchString(lines[i]) {
			continue
		}
		b := mirrorBlock{start: i, end: len(lines)}
		// Comments right above the header describe it.
		for b.start > 0 && startsWith(lines[b.start-1], "#") {
			b.start--
		}
		for j := i + 1; j < len(lines); j++ {
			if startsWith(lines[j], "[") {
				b.end = j
				break
			}
		}
		// ...and comments right above the next header belong to it.
		for b.end > i+1 && b.end < len(lines) && startsWith(lines[b.end-1], "#") {
			b.end--
		}
		// Let the TOML parser read the name, quoting and all. A body that
		// doesn't parse on its own (a duplicate name, say) leaves the name
		// empty, so the block is never matched and never cut.
		var body struct {
			Name string `toml:"name"`
		}
		if toml.Unmarshal([]byte(strings.Join(lines[i+1:b.end], "\n")), &body) == nil {
			b.name = body.Name
		}
		out = append(out, b)
	}
	return out
}

// RemoveMirrorText cuts the [[repos.mirror]] block named name.
func RemoveMirrorText(data []byte, name string) ([]byte, error) {
	if name == "" {
		// Unreadable blocks have an empty name; never match those.
		return nil, fmt.Errorf("%w (empty mirror name)", ErrEditByHand)
	}
	lines := splitLines(data)
	var found []mirrorBlock
	for _, b := range mirrorBlocks(lines) {
		if b.name == name {
			found = append(found, b)
		}
	}
	switch len(found) {
	case 0:
		return nil, fmt.Errorf("%w (no [[repos.mirror]] block with name = %q found)", ErrEditByHand, name)
	case 1:
	default:
		return nil, fmt.Errorf("%w (%d blocks are named %q)", ErrEditByHand, len(found), name)
	}
	b := found[0]
	out := append(append([]string{}, lines[:b.start]...), lines[b.end:]...)
	text := strings.Join(out, "\n")
	// Don't leave a growing gap of blank lines behind.
	for strings.Contains(text, "\n\n\n\n") {
		text = strings.ReplaceAll(text, "\n\n\n\n", "\n\n\n")
	}
	return []byte(text), nil
}

// AppendMirrorText appends a [[repos.mirror]] block for m at the end of the
// file. Only fields that differ from their zero value are written.
func AppendMirrorText(data []byte, m MirrorConfig) []byte {
	var b bytes.Buffer
	b.Write(bytes.TrimRight(data, "\r\n\t "))
	b.WriteString("\n\n# Added by functl mirror add.\n[[repos.mirror]]\n")
	kv := func(k, v string) { fmt.Fprintf(&b, "%s = %s\n", k, v) }
	kv("name", tomlString(m.Name))
	kv("upstream", tomlString(m.Upstream))
	if m.Cadence > 0 {
		kv("cadence", tomlString(m.Cadence.String()))
	}
	if m.Timestamp {
		kv("timestamp", "true")
	}
	if len(m.TimestampBranch) > 0 {
		q := make([]string, len(m.TimestampBranch))
		for i, s := range m.TimestampBranch {
			q[i] = tomlString(s)
		}
		kv("timestamp_branch", "["+strings.Join(q, ", ")+"]")
	}
	for _, f := range []struct{ k, v string }{
		{"auth_token_env", m.AuthTokenEnv}, {"auth_token_file", m.AuthTokenFile},
		{"ssh_key", m.SSHKey}, {"ssh_known_hosts", m.SSHKnownHosts},
	} {
		if f.v != "" {
			kv(f.k, tomlString(f.v))
		}
	}
	return b.Bytes()
}

// tomlString quotes s as a TOML basic string.
func tomlString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\u%04X`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// FindMirror returns the named mirror's config.
func (c *Config) FindMirror(name string) (MirrorConfig, bool) {
	for _, m := range c.Repos.Mirror {
		if m.Name == name {
			return m, true
		}
	}
	return MirrorConfig{}, false
}

// CheckMirrorAdded verifies new = old plus exactly one mirror, named name.
func CheckMirrorAdded(name string) func(old, new *Config) error {
	return func(old, new *Config) error {
		if len(new.Repos.Mirror) != len(old.Repos.Mirror)+1 {
			return fmt.Errorf("expected one more mirror, found %d → %d", len(old.Repos.Mirror), len(new.Repos.Mirror))
		}
		if _, ok := new.FindMirror(name); !ok {
			return fmt.Errorf("mirror %q didn't appear", name)
		}
		return sameOtherMirrors(old, new, name)
	}
}

// CheckMirrorRemoved verifies new = old minus exactly the mirror name.
func CheckMirrorRemoved(name string) func(old, new *Config) error {
	return func(old, new *Config) error {
		if _, ok := new.FindMirror(name); ok {
			return fmt.Errorf("mirror %q is still there", name)
		}
		if len(new.Repos.Mirror) != len(old.Repos.Mirror)-1 {
			return fmt.Errorf("expected one mirror fewer, found %d → %d", len(old.Repos.Mirror), len(new.Repos.Mirror))
		}
		return sameOtherMirrors(old, new, name)
	}
}

// sameOtherMirrors checks that every mirror but name is unchanged, and that
// nothing outside [[repos.mirror]] changed either.
func sameOtherMirrors(old, new *Config, name string) error {
	strip := func(c *Config) ([]MirrorConfig, Config) {
		var ms []MirrorConfig
		for _, m := range c.Repos.Mirror {
			if m.Name != name {
				ms = append(ms, m)
			}
		}
		rest := *c
		rest.Repos.Mirror = nil
		return ms, rest
	}
	om, orest := strip(old)
	nm, nrest := strip(new)
	if !reflect.DeepEqual(om, nm) {
		return errors.New("other mirrors would change")
	}
	if !reflect.DeepEqual(orest, nrest) {
		return errors.New("settings outside [[repos.mirror]] would change")
	}
	return nil
}
