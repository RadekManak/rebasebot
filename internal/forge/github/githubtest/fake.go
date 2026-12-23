// Package githubtest is an in-memory GitHub API for tests. It serves the
// REST and GraphQL calls the github forge makes, checks the bearer token
// on each, and records every request.
package githubtest

import (
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// PR is one pull request the fake holds.
type PR struct {
	Base     string // owner/name of the base repository
	Number   int
	State    string // open or closed
	Merged   bool
	Draft    bool
	Title    string
	Body     string
	Labels   []string
	HeadRepo string // owner/name
	HeadRef  string
	BaseRef  string
	// HeadSHA is the head of a closed PR, which no longer follows its
	// branch.
	HeadSHA string
}

// CheckRun is one check run posted to the fake.
type CheckRun struct {
	ID         int64
	Repo       string
	Name       string
	HeadSHA    string
	Conclusion string
	ExternalID string
	Title      string
	Summary    string
	// Status is queued or in_progress for a run still going, and
	// completed when empty. DetailsURL links the CI's own page.
	Status      string
	DetailsURL  string
	Annotations []map[string]any
}

// Status is one commit status posted to the fake.
type Status struct {
	Repo, SHA, Context, State, Description, TargetURL string
}

// Request is one call the fake served.
type Request struct {
	Method, Path, Auth string
	Body               string
}

// Server is the fake. Change its fields through Set: requests from
// another process give the race detector no ordering of their own.
type Server struct {
	*httptest.Server
	// Host is the web host PR URLs name.
	Host string
	// Tokens are the bearer tokens it accepts.
	Tokens []string
	// AppID and AppKey let a GitHub App mint InstallationToken for any
	// repository.
	AppID             string
	AppKey            *rsa.PublicKey
	InstallationToken string
	// ChecksForbidden refuses to create check runs, as GitHub does for a
	// personal token.
	ChecksForbidden bool
	// ChecksReadForbidden refuses to list check runs, as GitHub does for
	// a token without Checks read.
	ChecksReadForbidden bool
	// AllowMergeCommit is what the repository reports; nil omits it.
	AllowMergeCommit *bool
	// PerPage caps every page, to exercise pagination.
	PerPage int
	// HeadSHA returns what a branch of repo points to now.
	HeadSHA func(repo, branch string) string
	// KnownCommit reports whether repo holds sha. When set, the check
	// and status endpoints refuse an unknown commit with 422, as GitHub
	// does for a commit that was never pushed.
	KnownCommit func(repo, sha string) bool
	// Meanwhile runs before each request is answered. It can change the PRs
	// as people do while a command runs.
	Meanwhile func(r Request, prs []*PR)

	mu       sync.Mutex
	prs      []*PR
	checks   []CheckRun
	statuses []Status
	requests []Request
	minted   int
}

// New starts a fake for host. Close it when done.
func New(host string, tokens ...string) *Server {
	s := &Server{Host: host, Tokens: tokens, PerPage: 100}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	return s
}

// Set changes the fake's fields while it serves.
func (s *Server) Set(f func(*Server)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(s)
}

// PRs returns a copy of every PR.
func (s *Server) PRs() []PR {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []PR
	for _, p := range s.prs {
		c := *p
		c.Labels = slices.Clone(p.Labels)
		out = append(out, c)
	}
	return out
}

// Edit changes a PR as a person would.
func (s *Server) Edit(n int, f func(*PR)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.prs {
		if p.Number != n {
			continue
		}
		wasOpen := p.State == "open"
		f(p)
		// A closed PR keeps the head it had.
		if wasOpen && p.State != "open" && p.HeadSHA == "" && s.HeadSHA != nil {
			p.HeadSHA = s.HeadSHA(p.HeadRepo, p.HeadRef)
		}
		return
	}
}

// Checks returns every check run posted.
func (s *Server) Checks() []CheckRun {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.checks)
}

// AddCheckRun seeds a check run as an external CI system would post it,
// and returns its ID.
func (s *Server) AddCheckRun(c CheckRun) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	c.ID = int64(len(s.checks) + 1)
	s.checks = append(s.checks, c)
	return c.ID
}

// AddStatus seeds a commit status as an external CI system would post it.
func (s *Server) AddStatus(st Status) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statuses = append(s.statuses, st)
}

// Statuses returns every commit status posted.
func (s *Server) Statuses() []Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.statuses)
}

// Requests returns every request served.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

// Writes counts the requests that changed something.
func (s *Server) Writes() int {
	n := 0
	for _, r := range s.Requests() {
		query := r.Path == "/graphql" && !strings.Contains(r.Body, `"query":"mutation`)
		if r.Method != "GET" && !query && !strings.Contains(r.Path, "/access_tokens") {
			n++
		}
	}
	return n
}

// Minted counts installation tokens minted.
func (s *Server) Minted() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.minted
}

var (
	reRepo     = regexp.MustCompile(`^/repos/([^/]+/[^/]+)$`)
	rePulls    = regexp.MustCompile(`^/repos/([^/]+/[^/]+)/pulls$`)
	rePull     = regexp.MustCompile(`^/repos/([^/]+/[^/]+)/pulls/(\d+)$`)
	reLabels   = regexp.MustCompile(`^/repos/([^/]+/[^/]+)/issues/(\d+)/labels$`)
	reLabel    = regexp.MustCompile(`^/repos/([^/]+/[^/]+)/issues/(\d+)/labels/(.+)$`)
	reRuns     = regexp.MustCompile(`^/repos/([^/]+/[^/]+)/commits/([^/]+)/check-runs$`)
	rePostRun  = regexp.MustCompile(`^/repos/([^/]+/[^/]+)/check-runs$`)
	reCombined = regexp.MustCompile(`^/repos/([^/]+/[^/]+)/commits/([^/]+)/status$`)
	reStatus   = regexp.MustCompile(`^/repos/([^/]+/[^/]+)/statuses/([^/]+)$`)
	reInst     = regexp.MustCompile(`^/repos/([^/]+/[^/]+)/installation$`)
	reMint     = regexp.MustCompile(`^/app/installations/(\d+)/access_tokens$`)
)

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, Request{Method: r.Method, Path: r.URL.RequestURI(), Auth: r.Header.Get("Authorization"), Body: string(body)})
	if s.Meanwhile != nil {
		s.Meanwhile(s.requests[len(s.requests)-1], s.prs)
	}
	auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	p := r.URL.Path
	if reInst.MatchString(p) || reMint.MatchString(p) {
		if err := s.verifyJWT(auth); err != nil {
			fail(w, 401, err.Error())
			return
		}
		if m := reInst.FindStringSubmatch(p); m != nil {
			reply(w, 200, map[string]any{"id": 7})
			return
		}
		s.minted++
		reply(w, 201, map[string]any{"token": s.InstallationToken, "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
		return
	}
	if !slices.Contains(s.Tokens, auth) && (s.InstallationToken == "" || auth != s.InstallationToken) {
		fail(w, 401, "Bad credentials")
		return
	}
	var in map[string]any
	json.Unmarshal(body, &in)
	if repo, sha := s.commitOf(r.Method, p, in); sha != "" && s.KnownCommit != nil && !s.KnownCommit(repo, sha) {
		fail(w, 422, "No commit found for SHA: "+sha)
		return
	}
	switch m := match(r.Method, p); {
	case m("GET", reRepo) != nil:
		out := map[string]any{"full_name": m("GET", reRepo)[1]}
		if s.AllowMergeCommit != nil {
			out["allow_merge_commit"] = *s.AllowMergeCommit
		}
		reply(w, 200, out)
	case m("GET", rePulls) != nil:
		s.listPulls(w, r, m("GET", rePulls)[1])
	case m("POST", rePulls) != nil:
		base := m("POST", rePulls)[1]
		head, _ := in["head"].(string)
		headRepo, ref := base, head
		if owner, b, ok := strings.Cut(head, ":"); ok {
			_, name, _ := strings.Cut(base, "/")
			headRepo, ref = owner+"/"+name, b
		}
		if full := str(in["head_repo"]); full != "" {
			headRepo = full
		}
		if s.HeadSHA != nil && s.HeadSHA(headRepo, ref) == "" {
			fail(w, 422, "Validation Failed: head is invalid")
			return
		}
		for _, x := range s.prs {
			if x.Base == base && x.HeadRepo == headRepo && x.HeadRef == ref && x.State == "open" {
				fail(w, 422, "Validation Failed: A pull request already exists")
				return
			}
		}
		n := 1
		for _, x := range s.prs {
			if x.Base == base {
				n = max(n, x.Number+1)
			}
		}
		pr := &PR{Base: base, Number: n, State: "open", Title: str(in["title"]), Body: str(in["body"]), HeadRepo: headRepo, HeadRef: ref, BaseRef: str(in["base"]), Labels: []string{}}
		pr.Draft, _ = in["draft"].(bool)
		s.prs = append(s.prs, pr)
		reply(w, 201, s.json(pr))
	case m("GET", rePull) != nil:
		if pr := s.find(m("GET", rePull)); pr != nil {
			reply(w, 200, s.json(pr))
		} else {
			fail(w, 404, "Not Found")
		}
	case m("PATCH", rePull) != nil:
		pr := s.find(m("PATCH", rePull))
		if pr == nil {
			fail(w, 404, "Not Found")
			return
		}
		if v, ok := in["title"]; ok {
			pr.Title = str(v)
		}
		if v, ok := in["body"]; ok {
			pr.Body = str(v)
		}
		reply(w, 200, s.json(pr))
	case m("POST", reLabels) != nil:
		pr := s.find(m("POST", reLabels))
		if pr == nil {
			fail(w, 404, "Not Found")
			return
		}
		raw, _ := in["labels"].([]any)
		for _, l := range raw {
			if !slices.Contains(pr.Labels, str(l)) {
				pr.Labels = append(pr.Labels, str(l))
			}
		}
		reply(w, 200, labels(pr.Labels))
	case m("DELETE", reLabel) != nil:
		mm := m("DELETE", reLabel)
		pr := s.find(mm)
		if pr == nil || !slices.Contains(pr.Labels, mm[3]) {
			fail(w, 404, "Label does not exist")
			return
		}
		pr.Labels = slices.DeleteFunc(pr.Labels, func(l string) bool { return l == mm[3] })
		reply(w, 200, labels(pr.Labels))
	case m("GET", reRuns) != nil:
		if s.ChecksReadForbidden {
			fail(w, 403, "Resource not accessible by integration")
			return
		}
		mm := m("GET", reRuns)
		name := r.URL.Query().Get("check_name")
		runs := []map[string]any{}
		for _, c := range s.checks {
			if c.Repo == mm[1] && c.HeadSHA == mm[2] && (name == "" || c.Name == name) {
				status, conclusion := c.Status, any(c.Conclusion)
				if status == "" {
					status = "completed"
				}
				if status != "completed" {
					conclusion = nil
				}
				runs = append(runs, map[string]any{"id": c.ID, "name": c.Name, "head_sha": c.HeadSHA, "status": status, "conclusion": conclusion,
					"external_id": c.ExternalID, "details_url": c.DetailsURL, "output": map[string]any{"title": c.Title, "summary": c.Summary}})
			}
		}
		lo, hi := s.page(w, r, len(runs))
		reply(w, 200, map[string]any{"total_count": len(runs), "check_runs": runs[lo:hi]})
	case m("POST", rePostRun) != nil:
		if s.ChecksForbidden {
			fail(w, 403, "Resource not accessible by personal access token")
			return
		}
		out, _ := in["output"].(map[string]any)
		c := CheckRun{ID: int64(len(s.checks) + 1), Repo: m("POST", rePostRun)[1], Name: str(in["name"]), HeadSHA: str(in["head_sha"]),
			Conclusion: str(in["conclusion"]), ExternalID: str(in["external_id"]), DetailsURL: str(in["details_url"]), Title: str(out["title"]), Summary: str(out["summary"])}
		if anns, ok := out["annotations"].([]any); ok {
			if len(anns) > 50 {
				fail(w, 422, "too many annotations")
				return
			}
			for _, a := range anns {
				am, _ := a.(map[string]any)
				c.Annotations = append(c.Annotations, am)
			}
		}
		s.checks = append(s.checks, c)
		reply(w, 201, map[string]any{"id": c.ID})
	case m("GET", reCombined) != nil:
		mm := m("GET", reCombined)
		latest := map[string]Status{}
		var order []string
		for _, st := range s.statuses {
			if st.Repo == mm[1] && st.SHA == mm[2] {
				if _, ok := latest[st.Context]; !ok {
					order = append(order, st.Context)
				}
				latest[st.Context] = st
			}
		}
		out := []map[string]any{}
		for _, c := range order {
			st := latest[c]
			out = append(out, map[string]any{"context": st.Context, "state": st.State, "description": st.Description, "target_url": st.TargetURL})
		}
		lo, hi := s.page(w, r, len(out))
		reply(w, 200, map[string]any{"sha": mm[2], "statuses": out[lo:hi]})
	case m("POST", reStatus) != nil:
		mm := m("POST", reStatus)
		desc := str(in["description"])
		if len([]rune(desc)) > 140 {
			fail(w, 422, "description is too long (maximum is 140 characters)")
			return
		}
		s.statuses = append(s.statuses, Status{Repo: mm[1], SHA: mm[2], Context: str(in["context"]), State: str(in["state"]), Description: desc, TargetURL: str(in["target_url"])})
		reply(w, 201, map[string]any{})
	case r.Method == "POST" && p == "/graphql":
		s.graphql(w, in)
	default:
		fail(w, 404, "Not Found")
	}
}

// commitOf names the repository and commit a check or status request
// is about, or returns an empty sha for any other request.
func (s *Server) commitOf(method, path string, in map[string]any) (repo, sha string) {
	m := match(method, path)
	switch {
	case m("GET", reRuns) != nil:
		mm := m("GET", reRuns)
		return mm[1], mm[2]
	case m("GET", reCombined) != nil:
		mm := m("GET", reCombined)
		return mm[1], mm[2]
	case m("POST", reStatus) != nil:
		mm := m("POST", reStatus)
		return mm[1], mm[2]
	case m("POST", rePostRun) != nil:
		return m("POST", rePostRun)[1], str(in["head_sha"])
	}
	return "", ""
}

func (s *Server) listPulls(w http.ResponseWriter, r *http.Request, base string) {
	q := r.URL.Query()
	var all []*PR
	for _, pr := range s.prs {
		if pr.Base != base {
			continue
		}
		if h := q.Get("head"); h != "" {
			// The base repository's owner stands for that repository, so
			// GitHub leaves out the owner's other forks.
			owner, ref, _ := strings.Cut(h, ":")
			ho, _, _ := strings.Cut(pr.HeadRepo, "/")
			bo, _, _ := strings.Cut(base, "/")
			if !strings.EqualFold(ho, owner) || pr.HeadRef != ref || strings.EqualFold(owner, bo) && pr.HeadRepo != base {
				continue
			}
		}
		if st := q.Get("state"); st != "all" && st != "" && pr.State != st {
			continue
		}
		all = append(all, pr)
	}
	// GitHub lists newest first.
	slices.Reverse(all)
	lo, hi := s.page(w, r, len(all))
	out := []map[string]any{}
	for _, pr := range all[lo:hi] {
		out = append(out, s.json(pr))
	}
	reply(w, 200, out)
}

// page returns the bounds of the requested page of n items, capped at
// PerPage, and links the next page when there is one.
func (s *Server) page(w http.ResponseWriter, r *http.Request, n int) (int, int) {
	q := r.URL.Query()
	per, _ := strconv.Atoi(q.Get("per_page"))
	if per <= 0 || per > s.PerPage {
		per = s.PerPage
	}
	page, _ := strconv.Atoi(q.Get("page"))
	page = max(page, 1)
	lo, hi := min((page-1)*per, n), min(page*per, n)
	if hi < n {
		next := *r.URL
		nq := next.Query()
		nq.Set("page", strconv.Itoa(page+1))
		next.RawQuery = nq.Encode()
		w.Header().Set("Link", fmt.Sprintf(`<%s%s>; rel="next"`, s.URL, next.RequestURI()))
	}
	return lo, hi
}

func (s *Server) graphql(w http.ResponseWriter, in map[string]any) {
	q := str(in["query"])
	vars, _ := in["variables"].(map[string]any)
	if strings.Contains(q, "pullRequests(headRefName: $branch") {
		s.branchPulls(w, vars)
		return
	}
	id := str(vars["id"])
	for _, pr := range s.prs {
		if nodeID(pr) != id {
			continue
		}
		if pr.State != "open" {
			reply(w, 200, map[string]any{"errors": []any{map[string]any{"message": "pull request is closed"}}})
			return
		}
		switch {
		case strings.Contains(q, "markPullRequestReadyForReview"):
			pr.Draft = false
		case strings.Contains(q, "convertPullRequestToDraft"):
			pr.Draft = true
		default:
			reply(w, 200, map[string]any{"errors": []any{map[string]any{"message": "unknown mutation"}}})
			return
		}
		reply(w, 200, map[string]any{"data": map[string]any{"pullRequest": map[string]any{"isDraft": pr.Draft}}})
		return
	}
	reply(w, 200, map[string]any{"errors": []any{map[string]any{"message": "no node " + id}}})
}

// branchPulls answers a query for the PRs whose head branch has a name, in
// any repository. The cursor is the number of PRs already served.
func (s *Server) branchPulls(w http.ResponseWriter, vars map[string]any) {
	nodes := []map[string]any{}
	for _, pr := range s.prs {
		if pr.Base != str(vars["owner"])+"/"+str(vars["name"]) || pr.HeadRef != str(vars["branch"]) {
			continue
		}
		rest := s.json(pr)
		state := strings.ToUpper(pr.State)
		if pr.Merged {
			state = "MERGED"
		}
		nodes = append(nodes, map[string]any{"number": pr.Number, "url": rest["html_url"], "state": state, "isDraft": pr.Draft, "title": pr.Title, "body": pr.Body,
			"headRefName": pr.HeadRef, "headRefOid": rest["head"].(map[string]any)["sha"], "baseRefName": pr.BaseRef,
			"headRepository": map[string]any{"nameWithOwner": pr.HeadRepo}, "labels": map[string]any{"nodes": rest["labels"]}})
	}
	lo, _ := strconv.Atoi(str(vars["after"]))
	hi := min(lo+min(s.PerPage, 100), len(nodes))
	reply(w, 200, map[string]any{"data": map[string]any{"repository": map[string]any{"pullRequests": map[string]any{
		"pageInfo": map[string]any{"hasNextPage": hi < len(nodes), "endCursor": strconv.Itoa(hi)}, "nodes": nodes[lo:hi]}}}})
}

func (s *Server) find(m []string) *PR {
	n, _ := strconv.Atoi(m[2])
	for _, pr := range s.prs {
		if pr.Base == m[1] && pr.Number == n {
			return pr
		}
	}
	return nil
}

func nodeID(pr *PR) string {
	return fmt.Sprintf("PR_%s_%d", strings.ReplaceAll(pr.Base, "/", "_"), pr.Number)
}

func (s *Server) json(pr *PR) map[string]any {
	head := pr.HeadSHA
	if pr.State == "open" && s.HeadSHA != nil {
		head = s.HeadSHA(pr.HeadRepo, pr.HeadRef)
	}
	out := map[string]any{"number": pr.Number, "html_url": fmt.Sprintf("https://%s/%s/pull/%d", s.Host, pr.Base, pr.Number), "node_id": nodeID(pr),
		"state": pr.State, "draft": pr.Draft, "title": pr.Title, "body": pr.Body, "merged_at": nil, "labels": labels(pr.Labels),
		"head": map[string]any{"ref": pr.HeadRef, "sha": head, "repo": map[string]any{"full_name": pr.HeadRepo}},
		"base": map[string]any{"ref": pr.BaseRef, "repo": map[string]any{"full_name": pr.Base}}}
	if pr.Merged {
		out["merged_at"] = "2026-01-01T00:00:00Z"
	}
	return out
}

func labels(ls []string) []map[string]any {
	out := []map[string]any{}
	for _, l := range ls {
		out = append(out, map[string]any{"name": l})
	}
	return out
}

// verifyJWT checks an App JWT's RS256 signature, issuer and lifetime.
func (s *Server) verifyJWT(tok string) error {
	if s.AppKey == nil {
		return fmt.Errorf("no App configured")
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return fmt.Errorf("not a JWT")
	}
	enc := base64.RawURLEncoding
	sig, err := enc.DecodeString(parts[2])
	if err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(s.AppKey, crypto.SHA256, sum[:], sig); err != nil {
		return fmt.Errorf("bad JWT signature")
	}
	var h struct{ Alg string }
	hb, _ := enc.DecodeString(parts[0])
	json.Unmarshal(hb, &h)
	var c struct {
		Iss      string
		Iat, Exp int64
	}
	cb, _ := enc.DecodeString(parts[1])
	json.Unmarshal(cb, &c)
	now := time.Now().Unix()
	if h.Alg != "RS256" || c.Iss != s.AppID || c.Iat > now || c.Exp <= now || c.Exp-c.Iat > 600 {
		return fmt.Errorf("bad JWT claims")
	}
	return nil
}

func match(method, path string) func(string, *regexp.Regexp) []string {
	return func(want string, re *regexp.Regexp) []string {
		if method != want {
			return nil
		}
		return re.FindStringSubmatch(path)
	}
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, msg string) {
	reply(w, code, map[string]any{"message": msg})
}
