package github

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

var httpClient = &http.Client{Timeout: 60 * time.Second}

// APIError is a request GitHub refused.
type APIError struct {
	Method, Path string
	Status       int
	Message      string
}

func (e *APIError) Error() string {
	msg := e.Message
	if msg == "" {
		msg = http.StatusText(e.Status)
	}
	return fmt.Sprintf("GitHub %s %s: %d %s", e.Method, e.Path, e.Status, msg)
}

func status(err error) int {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Status
	}
	return 0
}

// send makes one request with auth as the Authorization header, encodes
// body as JSON and decodes the response into out. Errors name the
// method, path and GitHub's message, never the header.
func send(method, rawURL, auth string, body, out any) (http.Header, error) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, rawURL, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "rebasebot")
	req.Header.Set("Authorization", auth)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	path := req.URL.Path
	resp, err := httpClient.Do(req)
	if err != nil {
		// Leave out the URL, which holds no secret today but could hold a query.
		return nil, fmt.Errorf("GitHub %s %s: %w", method, path, err.(*url.Error).Err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, fmt.Errorf("GitHub %s %s: %w", method, path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var e struct {
			Message string `json:"message"`
			Errors  []struct {
				Message string `json:"message"`
				Code    string `json:"code"`
			} `json:"errors"`
		}
		json.Unmarshal(data, &e)
		msg := e.Message
		for _, x := range e.Errors {
			if x.Message != "" {
				msg += "; " + x.Message
			} else if x.Code != "" {
				msg += "; " + x.Code
			}
		}
		return nil, &APIError{Method: method, Path: path, Status: resp.StatusCode, Message: msg}
	}
	if out != nil && len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return nil, fmt.Errorf("GitHub %s %s: unexpected response: %w", method, path, err)
		}
	}
	return resp.Header, nil
}

// client calls one GitHub host's API with a token for one repository.
type client struct {
	rest, graphql string
	repo          Repo
	creds         Credentials
}

func (c *client) auth() (string, error) {
	t, err := Token(c.repo, c.creds)
	if err != nil {
		return "", err
	}
	return "Bearer " + t, nil
}

// do calls path under the REST endpoint.
func (c *client) do(method, path string, body, out any) error {
	auth, err := c.auth()
	if err != nil {
		return err
	}
	_, err = send(method, c.rest+path, auth, body, out)
	return err
}

var nextLink = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)

// list GETs every page of path, decodes each and passes it to page. An
// empty body is an error, so that it never reads as an empty list. It
// follows Link headers only within the REST endpoint.
func list[T any](c *client, path string, page func(T)) error {
	auth, err := c.auth()
	if err != nil {
		return err
	}
	next := c.rest + path
	for n := 0; next != ""; n++ {
		if n >= 100 {
			return fmt.Errorf("GitHub GET %s: more than 100 pages", path)
		}
		var raw json.RawMessage
		h, err := send("GET", next, auth, nil, &raw)
		if err != nil {
			return err
		}
		var v T
		if err := json.Unmarshal(raw, &v); err != nil {
			name, _, _ := strings.Cut(path, "?")
			return fmt.Errorf("GitHub GET %s: unexpected response: %w", name, err)
		}
		page(v)
		next = ""
		if m := nextLink.FindStringSubmatch(h.Get("Link")); m != nil {
			if !strings.HasPrefix(m[1], c.rest+"/") {
				return fmt.Errorf("GitHub GET %s: the next page is outside %s", path, c.rest)
			}
			next = m[1]
		}
	}
	return nil
}

// query runs a GraphQL request and fails on any error it reports.
func (c *client) query(q string, vars map[string]any, out any) error {
	auth, err := c.auth()
	if err != nil {
		return err
	}
	var resp struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if _, err := send("POST", c.graphql, auth, map[string]any{"query": q, "variables": vars}, &resp); err != nil {
		return err
	}
	if len(resp.Errors) > 0 {
		var ms []string
		for _, e := range resp.Errors {
			ms = append(ms, e.Message)
		}
		return fmt.Errorf("GitHub GraphQL: %s", strings.Join(ms, "; "))
	}
	if out != nil {
		return json.Unmarshal(resp.Data, out)
	}
	return nil
}
