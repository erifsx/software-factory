// Package ghhost resolves which GitHub instance the factory talks to:
// github.com, a GitHub Enterprise Cloud data-residency host (*.ghe.com) or a
// GitHub Enterprise Server host.
package ghhost

import (
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// DefaultWeb is the host used when nothing else names one.
const DefaultWeb = "github.com"

// Host is a GitHub instance.
type Host struct {
	// Web is the web host, possibly with a port: "github.com",
	// "foo.ghe.com", "ghes.corp.example:8443".
	Web string
	// APIBase is the REST API base URL, with a trailing slash:
	// "https://api.github.com/", "https://ghes.corp.example/api/v3/".
	APIBase string
}

var hostRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*(:[0-9]{1,5})?$`)

// cloud reports whether name (no port) is github.com or a *.ghe.com host.
func cloud(name string) bool {
	return name == DefaultWeb || strings.HasSuffix(name, ".ghe.com")
}

// ParseHost validates and lowercases a bare host name. A port is allowed only
// for GitHub Enterprise Server hosts; schemes, paths, user info, queries and
// IP literals in brackets are rejected.
func ParseHost(s string) (string, error) {
	h := strings.ToLower(strings.TrimSpace(s))
	bad := fmt.Errorf("invalid GitHub host %q: want a host name such as github.com or ghes.example.com[:port]", s)
	if !hostRE.MatchString(h) {
		return "", bad
	}
	if name, port, ok := strings.Cut(h, ":"); ok {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 || cloud(name) {
			return "", bad
		}
	}
	return h, nil
}

// ForHost returns the instance for a host already validated by ParseHost.
func ForHost(host string) Host {
	name, _, _ := strings.Cut(host, ":")
	switch {
	case name == DefaultWeb:
		return Host{Web: host, APIBase: "https://api.github.com/"}
	case strings.HasSuffix(name, ".ghe.com"):
		return Host{Web: host, APIBase: "https://api." + host + "/"}
	}
	return Host{Web: host, APIBase: "https://" + host + "/api/v3/"}
}

// IsServer reports whether h is a GitHub Enterprise Server instance (neither
// github.com nor *.ghe.com).
func (h Host) IsServer() bool {
	name, _, _ := strings.Cut(h.Web, ":")
	return !cloud(name)
}

// WebURL returns "https://<Web>/" followed by the formatted path.
func (h Host) WebURL(format string, args ...any) string {
	return "https://" + h.Web + "/" + fmt.Sprintf(format, args...)
}

// Resolve picks the instance from, in order: flag (--host), $GH_HOST,
// $GITHUB_SERVER_URL, the host of remoteURL (the origin remote; ignored when
// it is empty or not a recognizable remote URL), else github.com. When the host
// comes from $GITHUB_SERVER_URL (GitHub Actions), $GITHUB_API_URL, if set, is
// the API base.
func Resolve(flag string, env func(string) string, remoteURL string) (Host, error) {
	parse := func(src, v string) (Host, error) {
		h, err := ParseHost(v)
		if err != nil {
			return Host{}, fmt.Errorf("%s: %w", src, err)
		}
		return ForHost(h), nil
	}
	if flag != "" {
		return parse("--host", flag)
	}
	if v := env("GH_HOST"); v != "" {
		return parse("GH_HOST", v)
	}
	if v := env("GITHUB_SERVER_URL"); v != "" {
		rest, ok := strings.CutPrefix(v, "https://")
		if !ok {
			rest, ok = strings.CutPrefix(v, "http://")
		}
		if !ok {
			return Host{}, fmt.Errorf("GITHUB_SERVER_URL: %q is not an http(s) URL", v)
		}
		h, err := parse("GITHUB_SERVER_URL", strings.TrimSuffix(rest, "/"))
		if err != nil {
			return Host{}, err
		}
		if api := env("GITHUB_API_URL"); api != "" {
			if h.APIBase, err = normalizeAPIURL(api); err != nil {
				return Host{}, err
			}
		}
		return h, nil
	}
	if remoteURL != "" {
		if h, _, err := SplitRemote(remoteURL); err == nil {
			return ForHost(h), nil
		}
	}
	return ForHost(DefaultWeb), nil
}

// normalizeAPIURL validates an https API base URL and gives it a trailing slash.
func normalizeAPIURL(s string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(s))
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", fmt.Errorf("GITHUB_API_URL: %q is not an https URL without query or fragment", s)
	}
	if u.Host, err = ParseHost(u.Host); err != nil {
		return "", fmt.Errorf("GITHUB_API_URL: %w", err)
	}
	if !strings.HasSuffix(u.Path, "/") {
		u.Path += "/"
	}
	return u.String(), nil
}

// SplitRemote splits a git remote URL into its GitHub host and the raw
// repository path (as written, without the leading slash). It accepts
// https://HOST/PATH, ssh://[user@]HOST[:port]/PATH and scp-like
// user@HOST:PATH. SSH ports are not part of the web host and are dropped.
func SplitRemote(remote string) (host, path string, err error) {
	remote = strings.TrimSpace(remote)
	bad := fmt.Errorf("remote %q is not a GitHub repository URL", remote)
	var raw string
	if strings.Contains(remote, "://") {
		u, perr := url.Parse(remote)
		if perr != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
			return "", "", bad
		}
		switch u.Scheme {
		case "https", "http":
			raw = u.Host
		case "ssh", "git+ssh":
			raw = u.Hostname()
		default:
			return "", "", bad
		}
		path = strings.TrimPrefix(u.Path, "/")
	} else {
		user, rest, ok := strings.Cut(remote, "@")
		if !ok || user == "" || strings.ContainsAny(user, "/:") {
			return "", "", bad
		}
		if raw, path, ok = strings.Cut(rest, ":"); !ok {
			return "", "", bad
		}
	}
	if host, err = ParseHost(raw); err != nil || path == "" {
		return "", "", bad
	}
	return host, path, nil
}
