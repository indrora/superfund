// Package config loads and validates Superfund's config.toml (DESIGN.md §4).
//
// Loading fails closed: unknown keys, bad values and contradictory settings are
// errors, not warnings. All relative paths are resolved to absolute paths
// during Load so the rest of the program never has to think about the working
// directory.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/indrora/superfund/internal/names"
	"github.com/pelletier/go-toml/v2"
	"golang.org/x/crypto/ssh"
)

// Config is the whole config.toml.
type Config struct {
	Server ServerConfig `toml:"server"`
	Repos  ReposConfig  `toml:"repos"`
	Log    LogConfig    `toml:"log"`
	Search SearchConfig `toml:"search"`
	Cache  CacheConfig  `toml:"cache"`

	// Path is the absolute path of the file this was loaded from.
	Path string `toml:"-"`
}

type ServerConfig struct {
	Name      string      `toml:"name"`
	AdminKeys []string    `toml:"admin_keys"`
	SSH       SSHConfig   `toml:"ssh"`
	HTTP      HTTPConfig  `toml:"http"`
	Hooks     HooksConfig `toml:"hooks"`
}

type SSHConfig struct {
	Host      string `toml:"host"`
	Port      int    `toml:"port"`
	User      string `toml:"user"`
	HostKey   string `toml:"host_key"`   // resolved against repos.root
	PublicURL string `toml:"public_url"` // shown in clone URLs
}

type HTTPConfig struct {
	Host            string   `toml:"host"`
	Port            int      `toml:"port"`
	PublicURL       string   `toml:"public_url"`
	TrustedProxies  []string `toml:"trusted_proxies"`
	TLSCert         string   `toml:"tls_cert"`
	TLSKey          string   `toml:"tls_key"`
	AutocertDomains []string `toml:"autocert_domains"`
}

type HooksConfig struct {
	RunHooks  bool     `toml:"run_hooks"`
	User      string   `toml:"user"`
	Group     string   `toml:"group"`
	Timeout   Duration `toml:"timeout"`
	MaxOutput Size     `toml:"max_output"`
	Workers   int      `toml:"workers"`
}

type ReposConfig struct {
	Keyfile        string             `toml:"keyfile"`
	Root           string             `toml:"root"`
	MirrorCadence  Duration           `toml:"mirror_cadence"`
	TrashRetention Duration           `toml:"trash_retention"`
	Mirror         []MirrorConfig     `toml:"mirror"`
	PushMirror     []PushMirrorConfig `toml:"push_mirror"` // reserved, §13
}

// MirrorConfig is one [[repos.mirror]] block. A zero Cadence means "use
// repos.mirror_cadence".
type MirrorConfig struct {
	Name            string   `toml:"name"`
	Upstream        string   `toml:"upstream"`
	Cadence         Duration `toml:"cadence"`
	Timestamp       bool     `toml:"timestamp"`
	TimestampBranch []string `toml:"timestamp_branch"`
	AuthTokenEnv    string   `toml:"auth_token_env"`
	AuthTokenFile   string   `toml:"auth_token_file"`
	SSHKey          string   `toml:"ssh_key"`
	SSHKnownHosts   string   `toml:"ssh_known_hosts"`
}

// PushMirrorConfig is reserved for chain-push (DESIGN.md §13). It is parsed
// and validated, but nothing acts on it yet.
type PushMirrorConfig struct {
	Repo          string `toml:"repo"`
	Remote        string `toml:"remote"`
	SSHKey        string `toml:"ssh_key"`
	SSHKnownHosts string `toml:"ssh_known_hosts"`
	AuthTokenEnv  string `toml:"auth_token_env"`
	AuthTokenFile string `toml:"auth_token_file"`
}

type LogConfig struct {
	Retention         Duration `toml:"retention"` // 0 = forever
	WebShowRemoteAddr bool     `toml:"web_show_remote_addr"`
}

type SearchConfig struct {
	MaxRefsPerRepo int      `toml:"max_refs_per_repo"`
	Debounce       Duration `toml:"debounce"`
	Workers        int      `toml:"workers"`
}

type CacheConfig struct {
	ArchiveMax Size `toml:"archive_max"`
}

// ZoektMaxRefs is zoekt's hard limit on refs per repo (a uint64 branch mask).
const ZoektMaxRefs = 64

// Default returns a Config with every default filled in. Load decodes the file
// on top of this, so keys missing from the file keep these values.
func Default() *Config {
	return &Config{
		Server: ServerConfig{
			Name: "Superfund",
			SSH: SSHConfig{
				Host:    "127.0.0.1",
				Port:    2323,
				User:    "git",
				HostKey: "host_ed25519",
			},
			HTTP: HTTPConfig{
				Host:           "127.0.0.1",
				Port:           8080,
				TrustedProxies: []string{"127.0.0.1/32", "::1/128"},
			},
			Hooks: HooksConfig{
				RunHooks:  false,
				User:      "nobody",
				Group:     "nobody",
				Timeout:   Duration(60e9),
				MaxOutput: 1 << 20,
				Workers:   2,
			},
		},
		Repos: ReposConfig{
			Keyfile:        "keys",
			Root:           "data",
			MirrorCadence:  Duration(24 * 3600e9),
			TrashRetention: Duration(7 * 24 * 3600e9),
		},
		Log: LogConfig{
			Retention:         Duration(90 * 24 * 3600e9),
			WebShowRemoteAddr: true,
		},
		Search: SearchConfig{
			MaxRefsPerRepo: ZoektMaxRefs,
			Debounce:       Duration(30e9),
			Workers:        1,
		},
		Cache: CacheConfig{
			ArchiveMax: 2 << 30,
		},
	}
}

// Load reads, decodes, resolves and validates the config at path.
func Load(path string) (*Config, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	return Parse(data, abs)
}

// Parse decodes data as if it had been read from path (path is used to
// resolve relative paths and for error messages).
func Parse(data []byte, path string) (*Config, error) {
	c := Default()
	dec := toml.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(c); err != nil {
		if sm, ok := errors.AsType[*toml.StrictMissingError](err); ok {
			return nil, fmt.Errorf("config %s: unknown keys:\n%s", path, sm.String())
		}
		if de, ok := errors.AsType[*toml.DecodeError](err); ok {
			row, col := de.Position()
			return nil, fmt.Errorf("config %s:%d:%d: %s", path, row, col, de.Error())
		}
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	c.Path = path
	c.resolvePaths(filepath.Dir(path))
	if err := c.Validate(); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	return c, nil
}

// resolvePaths makes every path absolute. Most paths are relative to the
// config file's directory; host_key is relative to repos.root (§4).
func (c *Config) resolvePaths(base string) {
	abs := func(p string) string {
		if p == "" || filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(base, p)
	}
	c.Repos.Root = abs(c.Repos.Root)
	c.Repos.Keyfile = abs(c.Repos.Keyfile)
	if c.Server.SSH.HostKey != "" && !filepath.IsAbs(c.Server.SSH.HostKey) {
		c.Server.SSH.HostKey = filepath.Join(c.Repos.Root, c.Server.SSH.HostKey)
	}
	c.Server.HTTP.TLSCert = abs(c.Server.HTTP.TLSCert)
	c.Server.HTTP.TLSKey = abs(c.Server.HTTP.TLSKey)
	for i := range c.Repos.Mirror {
		m := &c.Repos.Mirror[i]
		m.AuthTokenFile = abs(m.AuthTokenFile)
		m.SSHKey = abs(m.SSHKey)
		m.SSHKnownHosts = abs(m.SSHKnownHosts)
	}
	for i := range c.Repos.PushMirror {
		m := &c.Repos.PushMirror[i]
		m.AuthTokenFile = abs(m.AuthTokenFile)
		m.SSHKey = abs(m.SSHKey)
		m.SSHKnownHosts = abs(m.SSHKnownHosts)
	}
}

// Validate checks the whole config and returns every problem found, joined.
func (c *Config) Validate() error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	// [server]
	for i, k := range c.Server.AdminKeys {
		if _, _, _, _, err := ssh.ParseAuthorizedKey([]byte(k)); err != nil {
			add("server.admin_keys[%d]: %v", i, err)
		}
	}
	checkListen := func(section, host string, port int) {
		if port < 1 || port > 65535 {
			add("%s.port %d out of range 1-65535", section, port)
		}
		if host != "" && net.ParseIP(host) == nil {
			// Hostnames are allowed (e.g. "localhost"), but not junk.
			if strings.ContainsAny(host, " /:") {
				add("%s.host %q is not an IP address or hostname", section, host)
			}
		}
	}
	checkListen("server.ssh", c.Server.SSH.Host, c.Server.SSH.Port)
	checkListen("server.http", c.Server.HTTP.Host, c.Server.HTTP.Port)
	if c.Server.SSH.User == "" {
		add("server.ssh.user is empty")
	}
	if c.Server.SSH.HostKey == "" {
		add("server.ssh.host_key is empty")
	}
	if u := c.Server.SSH.PublicURL; u != "" {
		if pu, err := url.Parse(u); err != nil || pu.Scheme != "ssh" || pu.Host == "" {
			add("server.ssh.public_url %q: want ssh://user@host[:port]", u)
		}
	}
	if u := c.Server.HTTP.PublicURL; u != "" {
		if pu, err := url.Parse(u); err != nil || (pu.Scheme != "http" && pu.Scheme != "https") || pu.Host == "" {
			add("server.http.public_url %q: want http(s)://host[:port][/path]", u)
		}
	}
	for i, p := range c.Server.HTTP.TrustedProxies {
		if _, err := ParsePrefix(p); err != nil {
			add("server.http.trusted_proxies[%d]: %v", i, err)
		}
	}
	h := c.Server.HTTP
	if (h.TLSCert == "") != (h.TLSKey == "") {
		add("server.http: tls_cert and tls_key must be set together")
	}
	if h.TLSCert != "" && len(h.AutocertDomains) > 0 {
		add("server.http: use tls_cert/tls_key or autocert_domains, not both")
	}

	// [server.hooks]
	if c.Server.Hooks.Workers < 1 {
		add("server.hooks.workers must be at least 1")
	}
	if c.Server.Hooks.Timeout <= 0 {
		add("server.hooks.timeout must be greater than 0")
	}
	if c.Server.Hooks.MaxOutput <= 0 {
		add("server.hooks.max_output must be greater than 0")
	}

	// [repos]
	if c.Repos.Root == "" {
		add("repos.root is empty")
	}
	if c.Repos.Keyfile == "" {
		add("repos.keyfile is empty")
	}
	if c.Repos.MirrorCadence <= 0 {
		add("repos.mirror_cadence must be greater than 0")
	}
	seen := map[string]bool{}
	for i := range c.Repos.Mirror {
		m := &c.Repos.Mirror[i]
		where := fmt.Sprintf("repos.mirror[%d]", i)
		n, err := names.Normalize(m.Name)
		if err != nil {
			add("%s.name: %v", where, err)
		} else if n != m.Name {
			add("%s.name %q: write it in canonical form %q", where, m.Name, n)
		} else if seen[n] {
			add("%s.name %q is defined more than once", where, n)
		}
		seen[n] = true
		if _, err := UpstreamURL(m.Upstream); err != nil {
			add("%s.upstream: %v", where, err)
		}
		if err := checkAuth(m.Upstream, m.AuthTokenEnv, m.AuthTokenFile, m.SSHKey, m.SSHKnownHosts); err != nil {
			add("%s: %v", where, err)
		}
		if !m.Timestamp && len(m.TimestampBranch) > 0 {
			add("%s: timestamp_branch is set but timestamp = false", where)
		}
		for j, b := range m.TimestampBranch {
			if b == "" || strings.HasPrefix(b, "refs/") || strings.ContainsAny(b, " ~^:?*[\\") {
				add("%s.timestamp_branch[%d] %q: want a plain branch name like \"main\"", where, j, b)
			}
		}
	}
	for i := range c.Repos.PushMirror {
		m := &c.Repos.PushMirror[i]
		where := fmt.Sprintf("repos.push_mirror[%d]", i)
		if _, err := names.Normalize(m.Repo); err != nil {
			add("%s.repo: %v", where, err)
		}
		if _, err := UpstreamURL(m.Remote); err != nil {
			add("%s.remote: %v", where, err)
		}
		if err := checkAuth(m.Remote, m.AuthTokenEnv, m.AuthTokenFile, m.SSHKey, m.SSHKnownHosts); err != nil {
			add("%s: %v", where, err)
		}
	}

	// [search]
	if c.Search.MaxRefsPerRepo < 1 || c.Search.MaxRefsPerRepo > ZoektMaxRefs {
		add("search.max_refs_per_repo must be between 1 and %d", ZoektMaxRefs)
	}
	if c.Search.Workers < 1 {
		add("search.workers must be at least 1")
	}

	// [cache]
	if c.Cache.ArchiveMax < 0 {
		add("cache.archive_max is negative")
	}

	return errors.Join(errs...)
}

// checkAuth allows at most one credential source: a token (env or file) or an
// SSH key. known_hosts goes with an SSH key and nothing else. A token is
// refused over plain http, which would send it in clear, except to a
// loopback host (a local test server).
func checkAuth(upstream, tokenEnv, tokenFile, sshKey, knownHosts string) error {
	n := 0
	for _, s := range []string{tokenEnv, tokenFile, sshKey} {
		if s != "" {
			n++
		}
	}
	if n > 1 {
		return errors.New("set only one of auth_token_env, auth_token_file, ssh_key")
	}
	if knownHosts != "" && sshKey == "" {
		return errors.New("ssh_known_hosts is set without ssh_key")
	}
	if sshKey != "" && knownHosts == "" {
		// No trust-on-first-use (§11.2): an SSH upstream must be pinned.
		return errors.New("ssh_key requires ssh_known_hosts")
	}
	if tokenEnv != "" || tokenFile != "" {
		if u, err := url.Parse(strings.TrimPrefix(strings.TrimSpace(upstream), "git+")); err == nil &&
			u.Scheme == "http" && !isLoopback(u.Hostname()) {
			return errors.New("a token would be sent in clear over http; use an https upstream")
		}
	}
	return nil
}

// isLoopback reports whether host is localhost or a loopback address.
func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// UpstreamURL turns a configured upstream into a URL go-git accepts. A leading
// "git+" is stripped ("git+https://" → "https://"). Only https, http, ssh and
// git schemes are accepted; local paths and file:// are refused so a mirror
// can't be used to read the server's own filesystem.
func UpstreamURL(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", errors.New("empty URL")
	}
	s = strings.TrimPrefix(s, "git+")
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("%q: %w", s, err)
	}
	switch u.Scheme {
	case "https", "http", "ssh", "git":
	default:
		return "", fmt.Errorf("%q: scheme must be https, http, ssh or git (optionally with a git+ prefix)", s)
	}
	if u.Host == "" {
		return "", fmt.Errorf("%q: no host", s)
	}
	if u.User != nil {
		if _, hasPw := u.User.Password(); hasPw {
			return "", fmt.Errorf("%q: put credentials in auth_token_env or auth_token_file, not the URL", s)
		}
	}
	return u.String(), nil
}

// ParsePrefix parses a CIDR ("10.0.0.0/8") or a bare IP (treated as /32 or
// /128).
func ParsePrefix(s string) (netip.Prefix, error) {
	if strings.Contains(s, "/") {
		return netip.ParsePrefix(s)
	}
	a, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Prefix{}, err
	}
	return netip.PrefixFrom(a, a.BitLen()), nil
}

// MirrorCadence returns the effective cadence for m.
func (c *Config) MirrorCadence(m *MirrorConfig) Duration {
	if m != nil && m.Cadence > 0 {
		return m.Cadence
	}
	return c.Repos.MirrorCadence
}

// IsMirror reports whether name is a configured mirror.
func (c *Config) IsMirror(name string) bool {
	for i := range c.Repos.Mirror {
		if c.Repos.Mirror[i].Name == name {
			return true
		}
	}
	return false
}

// RestartRequired lists settings that differ between old and c that can't be
// applied by a reload (DESIGN.md §4: listener addresses, TLS, the data root and
// keyfile, and the settings services read only when they start). Keep it in
// step with the values App.Reload pins to their old values.
func (c *Config) RestartRequired(old *Config) []string {
	var out []string
	if old == nil {
		return nil
	}
	if old.Server.SSH.Host != c.Server.SSH.Host || old.Server.SSH.Port != c.Server.SSH.Port {
		out = append(out, "server.ssh.host/port")
	}
	if old.Server.SSH.HostKey != c.Server.SSH.HostKey {
		out = append(out, "server.ssh.host_key")
	}
	if old.Server.HTTP.Host != c.Server.HTTP.Host || old.Server.HTTP.Port != c.Server.HTTP.Port {
		out = append(out, "server.http.host/port")
	}
	if old.Server.HTTP.TLSCert != c.Server.HTTP.TLSCert || old.Server.HTTP.TLSKey != c.Server.HTTP.TLSKey ||
		strings.Join(old.Server.HTTP.AutocertDomains, ",") != strings.Join(c.Server.HTTP.AutocertDomains, ",") {
		out = append(out, "server.http TLS settings")
	}
	if strings.Join(old.Server.HTTP.TrustedProxies, ",") != strings.Join(c.Server.HTTP.TrustedProxies, ",") {
		// Handed to the HTTP router once, when it is built.
		out = append(out, "server.http.trusted_proxies")
	}
	if old.Server.Hooks.User != c.Server.Hooks.User || old.Server.Hooks.Group != c.Server.Hooks.Group {
		// The hooks user is resolved once per process (§9.5).
		out = append(out, "server.hooks.user/group")
	}
	if old.Server.Hooks.Workers != c.Server.Hooks.Workers {
		// Sizes the hook worker slots when hooks.Run starts.
		out = append(out, "server.hooks.workers")
	}
	if old.Search.Workers != c.Search.Workers {
		// Index workers are started once, in search.Run.
		out = append(out, "search.workers")
	}
	if old.Repos.Root != c.Repos.Root {
		out = append(out, "repos.root")
	}
	if old.Repos.Keyfile != c.Repos.Keyfile {
		// App.Keys is shared without locking; swapping it live would race.
		out = append(out, "repos.keyfile")
	}
	return out
}
