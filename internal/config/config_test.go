package config

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func base() string {
	if runtime.GOOS == "windows" {
		return `C:\srv\superfund`
	}
	return "/srv/superfund"
}

func TestParseDuration(t *testing.T) {
	cases := map[string]time.Duration{
		"0":     0,
		"90m":   90 * time.Minute,
		"1d":    24 * time.Hour,
		"7d12h": 7*24*time.Hour + 12*time.Hour,
		"2h":    2 * time.Hour,
	}
	for in, want := range cases {
		got, err := ParseDuration(in)
		if err != nil || got.D() != want {
			t.Errorf("ParseDuration(%q) = %v, %v; want %v", in, got.D(), err, want)
		}
	}
	for _, in := range []string{"", "d", "1x", "-1h", "1d-2h", "abc"} {
		if _, err := ParseDuration(in); err == nil {
			t.Errorf("ParseDuration(%q): want error", in)
		}
	}
	// Day counts and sums that don't fit in a time.Duration must be refused,
	// not wrapped around into some other value.
	for _, in := range []string{"9999999999d", "2000000000d", "300000d", "200000d", "106751d24h"} {
		if d, err := ParseDuration(in); err == nil || !strings.Contains(err.Error(), "too large") {
			t.Errorf("ParseDuration(%q) = %v, %v; want a too-large error", in, d.D(), err)
		}
	}
	if s := Duration(48 * time.Hour).String(); s != "2d" {
		t.Errorf("String = %q", s)
	}
}

func TestParseSize(t *testing.T) {
	cases := map[string]int64{"0": 0, "512": 512, "1KiB": 1024, "1 MiB": 1 << 20, "2gib": 2 << 30, "3B": 3}
	for in, want := range cases {
		got, err := ParseSize(in)
		if err != nil || int64(got) != want {
			t.Errorf("ParseSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "1MB", "1.5MiB", "-1", "MiB", "99999999999TiB"} {
		if _, err := ParseSize(in); err == nil {
			t.Errorf("ParseSize(%q): want error", in)
		}
	}
	if s := Size(2 << 30).String(); s != "2GiB" {
		t.Errorf("String = %q", s)
	}
}

func TestExampleConfigLoads(t *testing.T) {
	c, err := Load(filepath.Join("..", "..", "config.example.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Server.SSH.Port != 2323 || c.Repos.MirrorCadence.D() != 24*time.Hour {
		t.Errorf("unexpected values: %+v", c)
	}
	if !filepath.IsAbs(c.Repos.Root) || !filepath.IsAbs(c.Server.SSH.HostKey) {
		t.Errorf("paths not absolute: root=%q host_key=%q", c.Repos.Root, c.Server.SSH.HostKey)
	}
	if filepath.Dir(c.Server.SSH.HostKey) != c.Repos.Root {
		t.Errorf("host_key %q not under root %q", c.Server.SSH.HostKey, c.Repos.Root)
	}
}

func TestDefaultsAndPaths(t *testing.T) {
	p := filepath.Join(base(), "config.toml")
	c, err := Parse([]byte(`
[repos]
keyfile = "my_keys"
root = "my_repos"
`), p)
	if err != nil {
		t.Fatal(err)
	}
	if c.Repos.Root != filepath.Join(base(), "my_repos") {
		t.Errorf("root = %q", c.Repos.Root)
	}
	if c.Repos.Keyfile != filepath.Join(base(), "my_keys") {
		t.Errorf("keyfile = %q", c.Repos.Keyfile)
	}
	if c.Server.SSH.HostKey != filepath.Join(base(), "my_repos", "host_ed25519") {
		t.Errorf("host_key = %q", c.Server.SSH.HostKey)
	}
	if !c.Log.WebShowRemoteAddr || c.Search.MaxRefsPerRepo != 64 || c.Server.Hooks.RunHooks {
		t.Errorf("defaults not applied: %+v", c)
	}
}

func TestMirrorConfig(t *testing.T) {
	c, err := Parse([]byte(`
[repos]
mirror_cadence = "1d"

[[repos.mirror]]
name = "upstreamthing"
upstream = "git+https://github.com/some/none"
cadence = "2h"
timestamp = true
timestamp_branch = ["main"]

[[repos.mirror]]
name = "other"
upstream = "https://example.com/x.git"
`), filepath.Join(base(), "c.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if got := c.MirrorCadence(&c.Repos.Mirror[0]); got.D() != 2*time.Hour {
		t.Errorf("cadence[0] = %v", got)
	}
	if got := c.MirrorCadence(&c.Repos.Mirror[1]); got.D() != 24*time.Hour {
		t.Errorf("cadence[1] = %v", got)
	}
	if !c.IsMirror("other") || c.IsMirror("nope") {
		t.Error("IsMirror wrong")
	}
	if u, _ := UpstreamURL(c.Repos.Mirror[0].Upstream); u != "https://github.com/some/none" {
		t.Errorf("UpstreamURL = %q", u)
	}
}

func TestValidationErrors(t *testing.T) {
	// Each case names the error it must fail with, so a fixture broken in
	// some other way (a typo'd key, say) can't pass by failing for the
	// wrong reason.
	cases := map[string]struct{ src, want string }{
		"unknown key":           {"[server]\nnope = 1\n", "unknown field"},
		"inline token":          {"[[repos.mirror]]\nname=\"a\"\nupstream=\"https://h/x\"\ntoken=\"secret\"\n", "unknown field"},
		"bad admin key":         {"[server]\nadmin_keys=[\"ssh-ed25519 garbage\"]\n", "server.admin_keys[0]"},
		"port range":            {"[server.ssh]\nport = 70000\n", "server.ssh.port 70000 out of range"},
		"tls half":              {"[server.http]\ntls_cert = \"c.pem\"\n", "tls_cert and tls_key must be set together"},
		"tls and autocert":      {"[server.http]\ntls_cert=\"c\"\ntls_key=\"k\"\nautocert_domains=[\"x\"]\n", "not both"},
		"bad proxy":             {"[server.http]\ntrusted_proxies=[\"nope\"]\n", "trusted_proxies[0]"},
		"mirror name case":      {"[[repos.mirror]]\nname=\"MyMirror\"\nupstream=\"https://h/x\"\n", `canonical form "mymirror"`},
		"mirror dup":            {"[[repos.mirror]]\nname=\"a\"\nupstream=\"https://h/x\"\n[[repos.mirror]]\nname=\"a\"\nupstream=\"https://h/y\"\n", "defined more than once"},
		"mirror file scheme":    {"[[repos.mirror]]\nname=\"a\"\nupstream=\"file:///etc\"\n", `"file:///etc": scheme must be`},
		"mirror local path":     {"[[repos.mirror]]\nname=\"a\"\nupstream=\"/etc/x\"\n", `"/etc/x": scheme must be`},
		"mirror url password":   {"[[repos.mirror]]\nname=\"a\"\nupstream=\"https://u:p@h/x\"\n", "not the URL"},
		"mirror two auths":      {"[[repos.mirror]]\nname=\"a\"\nupstream=\"https://h/x\"\nauth_token_env=\"A\"\nauth_token_file=\"f\"\n", "set only one of"},
		"token over http":       {"[[repos.mirror]]\nname=\"a\"\nupstream=\"http://example.com/x\"\nauth_token_env=\"A\"\n", "sent in clear over http"},
		"push token over http":  {"[[repos.push_mirror]]\nrepo=\"a\"\nremote=\"http://example.com/x\"\nauth_token_file=\"f\"\n", "sent in clear over http"},
		"ssh key no known":      {"[[repos.mirror]]\nname=\"a\"\nupstream=\"ssh://h/x\"\nssh_key=\"k\"\n", "ssh_key requires ssh_known_hosts"},
		"ts branch no ts":       {"[[repos.mirror]]\nname=\"a\"\nupstream=\"https://h/x\"\ntimestamp_branch=[\"main\"]\n", "timestamp = false"},
		"ts branch full ref":    {"[[repos.mirror]]\nname=\"a\"\nupstream=\"https://h/x\"\ntimestamp=true\ntimestamp_branch=[\"refs/heads/main\"]\n", "want a plain branch name"},
		"max refs":              {"[search]\nmax_refs_per_repo = 65\n", "max_refs_per_repo must be between"},
		"zero workers":          {"[server.hooks]\nworkers = 0\n", "workers must be at least 1"},
		"bad duration":          {"[repos]\nmirror_cadence = \"soon\"\n", `duration "soon"`},
		"zero cadence":          {"[repos]\nmirror_cadence = \"0\"\n", "mirror_cadence must be greater than 0"},
		"bad size":              {"[cache]\narchive_max = \"2GB\"\n", `unknown unit "GB"`},
		"invalid toml (README)": {"[server.ssh]\nhost=127.0.0.1\n", "expected newline"},
	}
	for name, c := range cases {
		_, err := Parse([]byte(c.src), filepath.Join(base(), "c.toml"))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want one containing %q", name, err, c.want)
		}
	}
}

// A token over plain http is refused only when it would leave the machine:
// loopback upstreams (a local test server, an ssh tunnel) are allowed, and an
// http upstream with no token is fine.
func TestTokenOverHTTPLoopback(t *testing.T) {
	for _, src := range []string{
		"[[repos.mirror]]\nname=\"a\"\nupstream=\"http://127.0.0.1:8080/x\"\nauth_token_env=\"A\"\n",
		"[[repos.mirror]]\nname=\"a\"\nupstream=\"http://localhost/x\"\nauth_token_file=\"f\"\n",
		"[[repos.mirror]]\nname=\"a\"\nupstream=\"http://[::1]/x\"\nauth_token_env=\"A\"\n",
		"[[repos.mirror]]\nname=\"a\"\nupstream=\"http://example.com/x\"\n",
		"[[repos.mirror]]\nname=\"a\"\nupstream=\"https://example.com/x\"\nauth_token_env=\"A\"\n",
	} {
		if _, err := Parse([]byte(src), filepath.Join(base(), "c.toml")); err != nil {
			t.Errorf("%q: %v", src, err)
		}
	}
}

func TestRestartRequired(t *testing.T) {
	a, b := Default(), Default()
	if got := b.RestartRequired(a); len(got) != 0 {
		t.Errorf("identical configs: %v", got)
	}
	b.Server.SSH.Port = 2222
	b.Server.HTTP.TLSCert = "x"
	got := strings.Join(b.RestartRequired(a), ";")
	if got != "server.ssh.host/port;server.http TLS settings" {
		t.Errorf("got %q", got)
	}

	// Settings read only when a service starts must be reported too, or a
	// reload that changes them silently does nothing.
	c := Default()
	c.Server.HTTP.TrustedProxies = []string{"10.0.0.0/8"}
	c.Server.Hooks.Group = "staff"
	c.Server.Hooks.Workers = 8
	c.Search.Workers = 4
	got = strings.Join(c.RestartRequired(a), ";")
	want := "server.http.trusted_proxies;server.hooks.user/group;server.hooks.workers;search.workers"
	if got != want {
		t.Errorf("startup-only settings: got %q, want %q", got, want)
	}

	// Settings that do reload hot are not listed.
	d := Default()
	d.Server.Hooks.RunHooks = true
	d.Server.Hooks.Timeout = Duration(5e9)
	d.Search.Debounce = Duration(1e9)
	d.Search.MaxRefsPerRepo = 3
	d.Log.Retention = 0
	d.Cache.ArchiveMax = 1
	if got := d.RestartRequired(a); len(got) != 0 {
		t.Errorf("hot settings: got %v, want none", got)
	}
}
