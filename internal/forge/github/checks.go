package github

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/forge"
)

// maxCheckSummary bounds the summary kept for each CI check.
const maxCheckSummary = 200

// Checks lists the CI on head: the latest check run of each name, then
// each commit status context, except the rebasebot check. A token
// without Checks read still gets the commit statuses.
func (f *Forge) Checks(head string) ([]forge.CICheck, error) {
	var out []forge.CICheck
	q := url.Values{"filter": {"latest"}, "per_page": {"100"}}
	runs := f.path("/commits/" + head + "/check-runs?" + q.Encode())
	err := f.c.list(runs, func(raw []byte) error {
		var page struct {
			CheckRuns []struct {
				Name       string  `json:"name"`
				Status     string  `json:"status"`
				Conclusion *string `json:"conclusion"`
				DetailsURL string  `json:"details_url"`
				HTMLURL    string  `json:"html_url"`
				Output     struct {
					Title   string `json:"title"`
					Summary string `json:"summary"`
				} `json:"output"`
			} `json:"check_runs"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return fmt.Errorf("GitHub GET %s: unexpected response: %w", runs, err)
		}
		for _, r := range page.CheckRuns {
			if r.Name == forge.CheckName {
				continue
			}
			c := forge.CICheck{Name: r.Name, Status: r.Status, URL: r.DetailsURL, Summary: summary(r.Output.Title, r.Output.Summary)}
			if c.URL == "" {
				c.URL = r.HTMLURL
			}
			if r.Conclusion != nil {
				c.Conclusion = *r.Conclusion
			}
			out = append(out, c)
		}
		return nil
	})
	if err != nil && status(err) != 403 {
		return nil, err
	}
	statuses := f.path("/commits/" + head + "/status?" + url.Values{"per_page": {"100"}}.Encode())
	err = f.c.list(statuses, func(raw []byte) error {
		var page struct {
			Statuses []struct {
				Context     string `json:"context"`
				State       string `json:"state"`
				Description string `json:"description"`
				TargetURL   string `json:"target_url"`
			} `json:"statuses"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return fmt.Errorf("GitHub GET %s: unexpected response: %w", statuses, err)
		}
		for _, s := range page.Statuses {
			if s.Context == forge.CheckName {
				continue
			}
			c := forge.CICheck{Name: s.Context, Status: forge.Completed, Conclusion: s.State, Summary: summary(s.Description, ""), URL: s.TargetURL}
			if s.State == "pending" {
				c.Status, c.Conclusion = "pending", ""
			}
			out = append(out, c)
		}
		return nil
	})
	return out, err
}

// summary is a check's title, or the first line of its summary, cut short.
func summary(title, body string) string {
	s := strings.TrimSpace(title)
	if s == "" {
		s, _, _ = strings.Cut(strings.TrimSpace(body), "\n")
	}
	return cut(s, maxCheckSummary)
}
