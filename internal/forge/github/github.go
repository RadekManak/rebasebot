package github

import (
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/openshift-eng/rebasebot/internal/forge"
)

// Forge holds the PRs and checks of one base repository.
type Forge struct {
	Repo Repo
	c    *client
	// statuses is set once GitHub refuses to create a check run, as it
	// does for a token without Checks write. Checks become commit
	// statuses for the rest of the run.
	statuses bool
}

// Open returns the forge for base. It fails at once when no credentials
// are available.
func Open(base Repo, creds Credentials) (*Forge, error) {
	rest, gql := apiURLs(base.Host)
	f := &Forge{Repo: base, c: &client{rest: rest, graphql: gql, repo: base, creds: creds}}
	if _, err := f.c.auth(); err != nil {
		return nil, err
	}
	return f, nil
}

func (f *Forge) path(rest string) string { return "/repos/" + f.Repo.FullName() + rest }

type ghPR struct {
	Number   int     `json:"number"`
	HTMLURL  string  `json:"html_url"`
	NodeID   string  `json:"node_id"`
	State    string  `json:"state"`
	Draft    bool    `json:"draft"`
	Title    string  `json:"title"`
	Body     string  `json:"body"`
	MergedAt *string `json:"merged_at"`
	Labels   []struct {
		Name string `json:"name"`
	} `json:"labels"`
	Head struct {
		Ref  string `json:"ref"`
		SHA  string `json:"sha"`
		Repo *struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

func (p ghPR) pr() forge.PR {
	out := forge.PR{URL: p.HTMLURL, Number: p.Number, HeadBranch: p.Head.Ref, BaseBranch: p.Base.Ref, HeadSHA: p.Head.SHA,
		Draft: p.Draft, Title: p.Title, Body: p.Body, Labels: []string{}}
	if p.Head.Repo != nil {
		out.HeadRepo = p.Head.Repo.FullName
	}
	switch {
	case p.MergedAt != nil:
		out.State = forge.Merged
	case p.State == "open":
		out.State = forge.Open
	default:
		out.State = forge.Closed
	}
	for _, l := range p.Labels {
		out.Labels = append(out.Labels, l.Name)
	}
	return out
}

// PRs lists the PRs into the base repository whose head is branch in
// repo, an owner/name that may be a fork, oldest first.
func (f *Forge) PRs(repo, branch string) ([]forge.PR, error) {
	owner, _, _ := strings.Cut(repo, "/")
	if strings.EqualFold(owner, f.Repo.Owner) && !strings.EqualFold(repo, f.Repo.FullName()) {
		return f.siblingPRs(repo, branch)
	}
	q := url.Values{"state": {"all"}, "head": {owner + ":" + branch}, "per_page": {"100"}}
	var out []forge.PR
	err := f.c.list(f.path("/pulls?"+q.Encode()), func(raw []byte) error {
		var page []ghPR
		if err := json.Unmarshal(raw, &page); err != nil {
			return fmt.Errorf("GitHub GET %s: unexpected response: %w", f.path("/pulls"), err)
		}
		for _, p := range page {
			pr := p.pr()
			if pr.HeadBranch == branch && strings.EqualFold(pr.HeadRepo, repo) {
				out = append(out, pr)
			}
		}
		return nil
	})
	slices.SortFunc(out, func(a, b forge.PR) int { return a.Number - b.Number })
	return out, err
}

const branchPRs = `query($owner: String!, $name: String!, $branch: String!, $after: String) {
  repository(owner: $owner, name: $name) {
    pullRequests(headRefName: $branch, first: 100, after: $after) {
      pageInfo { hasNextPage endCursor }
      nodes {
        number url state isDraft title body headRefName headRefOid baseRefName
        headRepository { nameWithOwner }
        labels(first: 100) { nodes { name } }
      }
    }
  }
}`

// siblingPRs is PRs for another repository of the base's owner. The REST
// list takes the head as owner:branch and reads that owner as the base
// repository, so it never lists these. GraphQL finds them by branch name.
func (f *Forge) siblingPRs(repo, branch string) ([]forge.PR, error) {
	var out []forge.PR
	vars := map[string]any{"owner": f.Repo.Owner, "name": f.Repo.Name, "branch": branch}
	for {
		var resp struct {
			Repository struct {
				PullRequests struct {
					PageInfo struct {
						HasNextPage bool
						EndCursor   string
					}
					Nodes []struct {
						Number                                                        int
						URL, State, Title, Body, HeadRefName, HeadRefOid, BaseRefName string
						IsDraft                                                       bool
						HeadRepository                                                *struct{ NameWithOwner string }
						Labels                                                        struct{ Nodes []struct{ Name string } }
					}
				}
			}
		}
		if err := f.c.query(branchPRs, vars, &resp); err != nil {
			return nil, err
		}
		page := resp.Repository.PullRequests
		for _, n := range page.Nodes {
			if n.HeadRepository == nil || !strings.EqualFold(n.HeadRepository.NameWithOwner, repo) || n.HeadRefName != branch {
				continue
			}
			pr := forge.PR{URL: n.URL, Number: n.Number, HeadRepo: n.HeadRepository.NameWithOwner, HeadBranch: n.HeadRefName, BaseBranch: n.BaseRefName, HeadSHA: n.HeadRefOid,
				State: forge.State(strings.ToLower(n.State)), Draft: n.IsDraft, Title: n.Title, Body: n.Body, Labels: []string{}}
			for _, l := range n.Labels.Nodes {
				pr.Labels = append(pr.Labels, l.Name)
			}
			out = append(out, pr)
		}
		if !page.PageInfo.HasNextPage {
			slices.SortFunc(out, func(a, b forge.PR) int { return a.Number - b.Number })
			return out, nil
		}
		vars["after"] = page.PageInfo.EndCursor
	}
}

func (f *Forge) get(n int) (*ghPR, error) {
	var p ghPR
	if err := f.c.do("GET", f.path("/pulls/"+strconv.Itoa(n)), nil, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

// Get returns the PR a URL names, which must be in the base repository.
func (f *Forge) Get(u string) (*forge.PR, error) {
	repo, n, ok := ParsePR(u)
	if !ok {
		return nil, fmt.Errorf("%q is not a GitHub PR URL such as https://%s/<owner>/<repo>/pull/<n>", u, f.Repo.Host)
	}
	if !repo.Same(f.Repo) {
		return nil, fmt.Errorf("%s belongs to %s, not %s", u, repo.FullName(), f.Repo.FullName())
	}
	p, err := f.get(n)
	if err != nil {
		return nil, err
	}
	pr := p.pr()
	return &pr, nil
}

// Create opens a PR, as a draft when pr.Draft, and adds its labels.
func (f *Forge) Create(pr forge.PR) (*forge.PR, error) {
	body := map[string]any{"title": pr.Title, "body": pr.Body, "head": pr.HeadBranch, "base": pr.BaseBranch, "draft": pr.Draft}
	if !strings.EqualFold(pr.HeadRepo, f.Repo.FullName()) {
		// The owner alone does not tell two repositories of one owner
		// apart, so name the repository too.
		owner, _, _ := strings.Cut(pr.HeadRepo, "/")
		body["head"], body["head_repo"] = owner+":"+pr.HeadBranch, pr.HeadRepo
	}
	var made ghPR
	if err := f.c.do("POST", f.path("/pulls"), body, &made); err != nil {
		return nil, err
	}
	if len(pr.Labels) > 0 {
		if err := f.c.do("POST", f.path("/issues/"+strconv.Itoa(made.Number)+"/labels"), map[string]any{"labels": pr.Labels}, nil); err != nil {
			return nil, fmt.Errorf("opened %s but could not label it: %w", made.HTMLURL, err)
		}
	}
	p, err := f.get(made.Number)
	if err != nil {
		return nil, err
	}
	out := p.pr()
	return &out, nil
}

// Update changes an open PR from was to want, and sends only what differs. It
// refuses a closed or merged PR.
func (f *Forge) Update(was, want forge.PR) (*forge.PR, error) {
	p, err := f.get(want.Number)
	if err != nil {
		return nil, err
	}
	cur := p.pr()
	if cur.State != forge.Open {
		return nil, fmt.Errorf("PR #%d is %s; rebasebot never reopens it", want.Number, cur.State)
	}
	n := strconv.Itoa(want.Number)
	draft := func(m string) error {
		q := "mutation($id: ID!) { " + m + "(input: {pullRequestId: $id}) { pullRequest { isDraft } } }"
		if err := f.c.query(q, map[string]any{"id": p.NodeID}, nil); err != nil {
			return fmt.Errorf("PR #%d: %w", want.Number, err)
		}
		return nil
	}
	// The record in the body says which marks are rebasebot's. They go before
	// it and come after it, so when this stops halfway, none is left that looks
	// like a person's. Labels go one by one, because a list would take off
	// those that someone set in the meantime.
	if was.Draft && !want.Draft && cur.Draft {
		if err := draft("markPullRequestReadyForReview"); err != nil {
			return nil, err
		}
	}
	for _, l := range forge.Added(want.Labels, was.Labels) {
		if err := f.c.do("DELETE", f.path("/issues/"+n+"/labels/"+url.PathEscape(l)), nil, nil); err != nil && status(err) != 404 {
			return nil, err
		}
	}
	text := map[string]any{}
	if want.Title != was.Title {
		text["title"] = want.Title
	}
	if want.Body != was.Body {
		text["body"] = want.Body
	}
	if len(text) > 0 {
		if err := f.c.do("PATCH", f.path("/pulls/"+n), text, nil); err != nil {
			return nil, err
		}
	}
	if add := forge.Added(was.Labels, want.Labels); len(add) > 0 {
		if err := f.c.do("POST", f.path("/issues/"+n+"/labels"), map[string]any{"labels": add}, nil); err != nil {
			return nil, err
		}
	}
	if !was.Draft && want.Draft && !cur.Draft {
		if err := draft("convertPullRequestToDraft"); err != nil {
			return nil, err
		}
	}
	if p, err = f.get(want.Number); err != nil {
		return nil, err
	}
	out := p.pr()
	return &out, nil
}

type ghCheckRun struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	ExternalID string `json:"external_id"`
	DetailsURL string `json:"details_url"`
	HTMLURL    string `json:"html_url"`
	Output     struct {
		Title   string `json:"title"`
		Summary string `json:"summary"`
	} `json:"output"`
}

type ghCheckRuns struct {
	CheckRuns []ghCheckRun `json:"check_runs"`
}

type ghStatuses struct {
	Statuses []struct {
		Context     string `json:"context"`
		State       string `json:"state"`
		Description string `json:"description"`
		TargetURL   string `json:"target_url"`
	} `json:"statuses"`
}

// statusAnchor ends a commit status's target URL with the digest of the
// check it stands for.
const statusAnchor = "#rebasebot-"

// Check returns the named check on head: the newest check run with that
// name, else the commit status with that context. Either carries the
// digest of what rebasebot posted.
func (f *Forge) Check(head, name string) (*forge.CheckRun, error) {
	if !f.statuses {
		var runs ghCheckRuns
		q := url.Values{"check_name": {name}, "filter": {"latest"}}
		err := f.c.do("GET", f.path("/commits/"+head+"/check-runs?"+q.Encode()), nil, &runs)
		if err != nil && status(err) != 403 {
			return nil, err
		}
		var newest *ghCheckRun
		for i, r := range runs.CheckRuns {
			if r.Name == name && (newest == nil || r.ID > newest.ID) {
				newest = &runs.CheckRuns[i]
			}
		}
		if newest != nil {
			c := &forge.CheckRun{Name: name, HeadSHA: head, Conclusion: forge.Fail, Summary: newest.Output.Summary, Annotations: []forge.Annotation{}, Digest: newest.ExternalID}
			if newest.Conclusion == "success" {
				c.Conclusion = forge.Pass
			}
			return c, nil
		}
	}
	var combined ghStatuses
	if err := f.c.do("GET", f.path("/commits/"+head+"/status"), nil, &combined); err != nil {
		return nil, err
	}
	for _, s := range combined.Statuses {
		if s.Context != name {
			continue
		}
		c := &forge.CheckRun{Name: name, HeadSHA: head, Conclusion: forge.Fail, Summary: s.Description, Annotations: []forge.Annotation{}}
		if s.State == "success" {
			c.Conclusion = forge.Pass
		}
		if _, d, ok := strings.Cut(s.TargetURL, statusAnchor); ok {
			c.Digest = d
		}
		return c, nil
	}
	return nil, nil
}

// Limits GitHub sets on a check run's output.
const (
	maxSummary    = 65535
	maxMessage    = 64 << 10
	maxDescriptor = 140
)

// PostCheck creates a completed check run with the check's summary and
// annotations. Without Checks write it posts a commit status instead,
// with the summary's first paragraph cut to GitHub's 140 characters.
func (f *Forge) PostCheck(c forge.CheckRun) error {
	digest := forge.Digest(c)
	conclusion, state := "failure", "failure"
	if c.Conclusion == forge.Pass {
		conclusion, state = "success", "success"
	}
	if !f.statuses {
		summary := c.Summary
		if c.Omitted > 0 {
			summary += fmt.Sprintf("\n\n%d more annotations are not shown.", c.Omitted)
		}
		anns := []map[string]any{}
		for _, a := range c.Annotations {
			line := max(a.Line, 1)
			level := a.Level
			if level != "failure" && level != "warning" {
				level = "notice"
			}
			anns = append(anns, map[string]any{"path": a.Path, "start_line": line, "end_line": line, "annotation_level": level, "message": cut(a.Message, maxMessage)})
		}
		body := map[string]any{"name": c.Name, "head_sha": c.HeadSHA, "status": "completed", "conclusion": conclusion, "external_id": digest,
			"output": map[string]any{"title": "rebasebot: " + string(c.Conclusion), "summary": cutLines(summary, maxSummary), "annotations": anns}}
		if c.DetailsURL != "" {
			body["details_url"] = c.DetailsURL
		}
		err := f.c.do("POST", f.path("/check-runs"), body, nil)
		if status(err) != 403 {
			return err
		}
		f.statuses = true
	}
	target := "https://" + f.Repo.Host + "/" + f.Repo.FullName() + "/commit/" + c.HeadSHA + statusAnchor + digest
	first, _, _ := strings.Cut(c.Summary, "\n\n")
	body := map[string]any{"state": state, "context": c.Name, "description": cut(first, maxDescriptor), "target_url": target}
	return f.c.do("POST", f.path("/statuses/"+c.HeadSHA), body, nil)
}

// AllowsMergeCommits reports whether the base repository lets a PR land
// as a merge commit. A token that cannot see the setting counts as yes.
func (f *Forge) AllowsMergeCommits() (bool, error) {
	var r struct {
		AllowMergeCommit *bool `json:"allow_merge_commit"`
	}
	if err := f.c.do("GET", f.path(""), nil, &r); err != nil {
		return false, err
	}
	return r.AllowMergeCommit == nil || *r.AllowMergeCommit, nil
}

// cut shortens s to at most n characters, ending with an ellipsis.
func cut(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n-1]) + "…"
}

// cutLines is cut at the end of a line, so the cut leaves no code span
// open for the text inside it to become Markdown.
func cutLines(s string, n int) string {
	c := cut(s, n)
	if i := strings.LastIndexByte(c, '\n'); c != s && i >= 0 {
		return c[:i+1] + "…"
	}
	return c
}
