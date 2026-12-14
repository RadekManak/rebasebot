// Package github is the forge on GitHub and GitHub Enterprise. It names
// repositories by host, owner and name, opens and reconciles PRs through
// the REST API, toggles drafts through GraphQL, and posts the rebasebot
// check as a check run, or as a commit status when the credentials lack
// Checks write.
//
// Credentials come only from the job: a token in GITHUB_TOKEN or
// GH_TOKEN, a GitHub App's ID and key, or the gh CLI's login. They reach
// a git process only through its environment, never a config file.
package github

import (
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// Repo is a repository on a GitHub host.
type Repo struct {
	Host, Owner, Name string
}

// FullName is owner/name, as the API names a repository.
func (r Repo) FullName() string { return r.Owner + "/" + r.Name }

// CloneURL is the repository's HTTPS URL.
func (r Repo) CloneURL() string { return "https://" + r.Host + "/" + r.FullName() + ".git" }

// PRURL is the web URL of PR n.
func (r Repo) PRURL(n int) string {
	return "https://" + r.Host + "/" + r.FullName() + "/pull/" + strconv.Itoa(n)
}

// Same reports whether r and o name one repository. GitHub compares
// owners and names without case.
func (r Repo) Same(o Repo) bool {
	return strings.EqualFold(r.Host, o.Host) && strings.EqualFold(r.Owner, o.Owner) && strings.EqualFold(r.Name, o.Name)
}

// WithFullName is a repository on r's host named owner/name.
func (r Repo) WithFullName(full string) (Repo, error) {
	owner, name, ok := strings.Cut(full, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return Repo{}, fmt.Errorf("%q is not an owner/name repository", full)
	}
	return Repo{Host: r.Host, Owner: owner, Name: name}, nil
}

// Hosts describes the hosts this build treats as GitHub, for messages.
const Hosts = "github.com, *.ghe.com, or the GitHub Enterprise host GH_HOST or GITHUB_SERVER_URL names"

// IsHost reports whether host is a GitHub host: github.com, a GitHub
// Enterprise Cloud host under ghe.com, or the host GH_HOST or
// GITHUB_SERVER_URL names.
func IsHost(host string) bool {
	host = strings.ToLower(host)
	if host == "github.com" || strings.HasSuffix(host, ".ghe.com") {
		return true
	}
	if h := strings.ToLower(os.Getenv("GH_HOST")); h != "" && h == host {
		return true
	}
	return serverHost() != "" && serverHost() == host
}

// serverHost is the host GITHUB_SERVER_URL names, as GitHub Actions sets
// it.
func serverHost() string {
	u, err := url.Parse(os.Getenv("GITHUB_SERVER_URL"))
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Host)
}

// ParseRemote reads a Git remote URL on a GitHub host:
// https://<host>/<owner>/<repo>[.git], git@<host>:<owner>/<repo>[.git]
// or ssh://git@<host>/<owner>/<repo>[.git].
func ParseRemote(raw string) (Repo, bool) {
	var host, path string
	switch {
	case strings.Contains(raw, "://"):
		u, err := url.Parse(raw)
		if err != nil || u.RawQuery != "" || u.Fragment != "" {
			return Repo{}, false
		}
		switch u.Scheme {
		case "https", "ssh", "git+ssh", "ssh+git":
		default:
			return Repo{}, false
		}
		host, path = u.Host, u.Path
		if u.Scheme != "https" {
			// ssh URLs may carry a port; GitHub's host is the name.
			host = u.Hostname()
		}
	default:
		// scp-like syntax, user@host:owner/repo.
		at := strings.LastIndex(raw, "@")
		colon := strings.Index(raw, ":")
		if at < 0 || colon < at {
			return Repo{}, false
		}
		host, path = raw[at+1:colon], raw[colon+1:]
	}
	if !IsHost(host) {
		return Repo{}, false
	}
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	owner, name, ok := strings.Cut(path, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return Repo{}, false
	}
	return Repo{Host: strings.ToLower(host), Owner: owner, Name: name}, true
}

// ParsePR reads https://<host>/<owner>/<repo>/pull/<n> on a GitHub host.
func ParsePR(raw string) (Repo, int, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || !IsHost(u.Host) {
		return Repo{}, 0, false
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) != 4 || parts[2] != "pull" || parts[0] == "" || parts[1] == "" {
		return Repo{}, 0, false
	}
	n, err := strconv.Atoi(parts[3])
	if err != nil || n <= 0 {
		return Repo{}, 0, false
	}
	return Repo{Host: strings.ToLower(u.Host), Owner: parts[0], Name: parts[1]}, n, true
}

// apiURLs are the REST and GraphQL endpoints for host.
// REBASEBOT_GITHUB_API_URL overrides both; GITHUB_API_URL does when
// GITHUB_SERVER_URL is unset or names the same host.
func apiURLs(host string) (rest, graphql string) {
	switch {
	case os.Getenv("REBASEBOT_GITHUB_API_URL") != "":
		rest = os.Getenv("REBASEBOT_GITHUB_API_URL")
	case os.Getenv("GITHUB_API_URL") != "" && (serverHost() == "" || serverHost() == strings.ToLower(host)):
		rest = os.Getenv("GITHUB_API_URL")
	case strings.EqualFold(host, "github.com"):
		rest = "https://api.github.com"
	case strings.HasSuffix(strings.ToLower(host), ".ghe.com"):
		rest = "https://api." + host
	default:
		rest = "https://" + host + "/api/v3"
	}
	rest = strings.TrimRight(rest, "/")
	if base, ok := strings.CutSuffix(rest, "/api/v3"); ok {
		return rest, base + "/api/graphql"
	}
	return rest, rest + "/graphql"
}
