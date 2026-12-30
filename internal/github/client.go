// Package github is a minimal GitHub REST client for self-hosted runner management.
package github

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

type Client struct {
	api   string
	org   string
	repo  string
	user  string
	isApp bool
	hc    *http.Client
	auth  tokenSource
}

// Scope is where a runner is registered: "orgs/<org>" or "repos/<owner>/<name>".
type Scope string

// RepoScope builds a repository scope. GitHub owner and repo names are
// case-insensitive, so scopes are lowercased to compare equal however a name
// was typed (config) or reported (webhooks).
func RepoScope(fullName string) Scope {
	owner, name, _ := strings.Cut(strings.ToLower(fullName), "/")
	return Scope("repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name))
}

// ScopeFor returns where a runner for a job in repo ("owner/name") is
// registered. Org and repo modes always use their fixed scope; user mode has
// no account-level runners, so the job's own repository is used.
func (c *Client) ScopeFor(repo string) Scope {
	switch {
	case c.org != "":
		return Scope("orgs/" + url.PathEscape(strings.ToLower(c.org)))
	case c.repo != "":
		return RepoScope(c.repo)
	default:
		return RepoScope(repo)
	}
}

// Covers reports whether a job in repo ("owner/name") belongs to this
// client's account: the configured repo, or any repo of the org or user.
func (c *Client) Covers(repo string) bool {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || owner == "" || name == "" {
		return false
	}
	switch {
	case c.repo != "":
		return strings.EqualFold(repo, c.repo)
	case c.org != "":
		return strings.EqualFold(owner, c.org)
	default:
		return strings.EqualFold(owner, c.user)
	}
}

// Owns reports whether runners registered in scope are managed with this
// client's credentials.
func (c *Client) Owns(scope Scope) bool {
	s := strings.ToLower(string(scope))
	if org, ok := strings.CutPrefix(s, "orgs/"); ok {
		org, err := url.PathUnescape(org)
		return err == nil && c.org != "" && strings.EqualFold(org, c.org)
	}
	if rest, ok := strings.CutPrefix(s, "repos/"); ok {
		owner, name, _ := strings.Cut(rest, "/")
		owner, err1 := url.PathUnescape(owner)
		name, err2 := url.PathUnescape(name)
		if err1 != nil || err2 != nil {
			return false
		}
		return c.Covers(owner + "/" + name)
	}
	return false
}

type Options struct {
	APIURL string
	Org    string
	Repo   string
	User   string

	Token string

	AppID          string
	InstallationID int64
	PrivateKeyFile string
}

type tokenSource interface {
	Token(ctx context.Context) (string, error)
}

type staticToken string

func (s staticToken) Token(context.Context) (string, error) { return string(s), nil }

func New(o Options) (*Client, error) {
	c := &Client{api: strings.TrimRight(o.APIURL, "/"), hc: &http.Client{Timeout: 30 * time.Second},
		org: o.Org, repo: o.Repo, user: o.User, isApp: o.Token == ""}
	if o.Token != "" {
		c.auth = staticToken(o.Token)
		return c, nil
	}
	key, err := loadRSAKey(o.PrivateKeyFile)
	if err != nil {
		return nil, err
	}
	c.auth = &appTokenSource{c: c, appID: o.AppID, installationID: o.InstallationID, key: key}
	return c, nil
}

// APIError is a non-2xx GitHub response.
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string { return fmt.Sprintf("github: HTTP %d: %s", e.Status, e.Message) }

func IsStatus(err error, code int) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == code
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	tok, err := c.auth.Token(ctx)
	if err != nil {
		return err
	}
	return c.doWith(ctx, "Bearer "+tok, method, path, in, out)
}

func (c *Client) doWith(ctx context.Context, auth, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	u := path
	if !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://") {
		u = c.api + path
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", auth)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "pve-gh-runners")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		var e struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(raw, &e)
		if e.Message == "" {
			e.Message = strings.TrimSpace(string(raw))
		}
		return &APIError{Status: resp.StatusCode, Message: e.Message}
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// ---- GitHub App auth ----

type appTokenSource struct {
	c              *Client
	appID          string
	installationID int64
	key            *rsa.PrivateKey

	mu      sync.Mutex
	token   string
	expires time.Time
}

func loadRSAKey(path string) (*rsa.PrivateKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	blk, _ := pem.Decode(raw)
	if blk == nil {
		return nil, fmt.Errorf("%s: no PEM block", path)
	}
	if k, err := x509.ParsePKCS1PrivateKey(blk.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("%s: not an RSA key", path)
	}
	return rk, nil
}

func (a *appTokenSource) jwt() (string, error) {
	now := time.Now()
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, _ := json.Marshal(map[string]any{
		"iat": now.Add(-60 * time.Second).Unix(),
		"exp": now.Add(9 * time.Minute).Unix(),
		"iss": a.appID,
	})
	signing := hdr + "." + base64.RawURLEncoding.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, a.key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

func (a *appTokenSource) Token(ctx context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.token != "" && time.Until(a.expires) > 5*time.Minute {
		return a.token, nil
	}
	j, err := a.jwt()
	if err != nil {
		return "", err
	}
	var out struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	path := fmt.Sprintf("/app/installations/%d/access_tokens", a.installationID)
	if err := a.c.doWith(ctx, "Bearer "+j, http.MethodPost, path, nil, &out); err != nil {
		return "", fmt.Errorf("github app installation token: %w", err)
	}
	a.token, a.expires = out.Token, out.ExpiresAt
	return a.token, nil
}

// ---- Runners ----

type Label struct {
	Name string `json:"name"`
}

type Runner struct {
	ID     int64   `json:"id"`
	Name   string  `json:"name"`
	Status string  `json:"status"` // online | offline
	Busy   bool    `json:"busy"`
	Labels []Label `json:"labels"`
}

type JITConfig struct {
	Runner           Runner `json:"runner"`
	EncodedJITConfig string `json:"encoded_jit_config"`
}

// GenerateJITConfig registers a just-in-time runner and returns its config.
func (c *Client) GenerateJITConfig(ctx context.Context, scope Scope, name string, labels []string, groupID int64, workFolder string) (*JITConfig, error) {
	if workFolder == "" {
		workFolder = "_work"
	}
	in := map[string]any{"name": name, "labels": labels, "work_folder": workFolder}
	// runner_group_id is required by the API; repo-level runners use the default group 1.
	if groupID == 0 {
		groupID = 1
	}
	in["runner_group_id"] = groupID
	var out JITConfig
	if err := c.do(ctx, http.MethodPost, "/"+string(scope)+"/actions/runners/generate-jitconfig", in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) GetRunner(ctx context.Context, scope Scope, id int64) (*Runner, error) {
	var r Runner
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/%s/actions/runners/%d", scope, id), nil, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// DeleteRunner removes a runner registration. A 404 is not an error.
func (c *Client) DeleteRunner(ctx context.Context, scope Scope, id int64) error {
	err := c.do(ctx, http.MethodDelete, fmt.Sprintf("/%s/actions/runners/%d", scope, id), nil, nil)
	if IsStatus(err, http.StatusNotFound) {
		return nil
	}
	return err
}

func (c *Client) ListRunners(ctx context.Context, scope Scope) ([]Runner, error) {
	var all []Runner
	for page := 1; page <= 50; page++ {
		var out struct {
			TotalCount int      `json:"total_count"`
			Runners    []Runner `json:"runners"`
		}
		p := fmt.Sprintf("/%s/actions/runners?per_page=100&page=%d", scope, page)
		if err := c.do(ctx, http.MethodGet, p, nil, &out); err != nil {
			return nil, err
		}
		all = append(all, out.Runners...)
		if len(out.Runners) < 100 {
			break
		}
	}
	return all, nil
}

// RepoPrivate reports whether repo ("owner/name") is private (or internal).
func (c *Client) RepoPrivate(ctx context.Context, repo string) (bool, error) {
	var r struct {
		Private    bool   `json:"private"`
		Visibility string `json:"visibility"`
	}
	if err := c.do(ctx, http.MethodGet, "/"+string(RepoScope(repo)), nil, &r); err != nil {
		return false, err
	}
	return r.Private || r.Visibility == "internal", nil
}

// CheckAccess verifies the credentials work for the configured mode.
func (c *Client) CheckAccess(ctx context.Context) error {
	if c.user == "" {
		_, err := c.ListRunners(ctx, c.ScopeFor(""))
		return err
	}
	if c.isApp {
		return c.do(ctx, http.MethodGet, "/installation/repositories?per_page=1", nil, nil)
	}
	return c.do(ctx, http.MethodGet, "/user", nil, nil)
}

// ListRepos returns "owner/name" for every non-archived repository the
// credentials can see that belongs to the configured user or org: for a GitHub
// App, the repos it is installed on; for a token, the account's own repos.
func (c *Client) ListRepos(ctx context.Context, includePublic bool) ([]string, error) {
	owner := c.user
	if owner == "" {
		owner = c.org
	}
	type repo struct {
		FullName string `json:"full_name"`
		Archived bool   `json:"archived"`
		Private  bool   `json:"private"`
		Owner    struct {
			Login string `json:"login"`
		} `json:"owner"`
	}
	var out []string
	for page := 1; page <= 100; page++ {
		var list []repo
		if c.isApp {
			var r struct {
				Repositories []repo `json:"repositories"`
			}
			if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/installation/repositories?per_page=100&page=%d", page), nil, &r); err != nil {
				return nil, err
			}
			list = r.Repositories
		} else {
			p := fmt.Sprintf("/user/repos?affiliation=owner&per_page=100&page=%d", page)
			if c.user == "" {
				p = fmt.Sprintf("/orgs/%s/repos?per_page=100&page=%d", url.PathEscape(c.org), page)
			}
			if err := c.do(ctx, http.MethodGet, p, nil, &list); err != nil {
				return nil, err
			}
		}
		for _, r := range list {
			if !r.Archived && (r.Private || includePublic) && strings.EqualFold(r.Owner.Login, owner) {
				out = append(out, r.FullName)
			}
		}
		if len(list) < 100 {
			break
		}
	}
	return out, nil
}

// ---- Jobs (polling) ----

type Job struct {
	ID         int64    `json:"id"`
	RunID      int64    `json:"run_id"`
	Status     string   `json:"status"`
	Labels     []string `json:"labels"`
	RunnerName string   `json:"runner_name"`
	Name       string   `json:"name"`
	HTMLURL    string   `json:"html_url"`
}

// QueuedJobs lists jobs with status "queued" in the given repo ("owner/name").
func (c *Client) QueuedJobs(ctx context.Context, repo string) ([]Job, error) {
	owner, name, _ := strings.Cut(repo, "/")
	base := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name)
	var jobs []Job
	// Runs whose jobs wait for runners are usually "queued" or, once some of
	// their jobs started, "in_progress". But GitHub also leaves runs "pending"
	// (for example after a cancelled run of the same concurrency group) or
	// "waiting" while their jobs are already queued. So the newest runs are
	// checked whatever their status, plus every queued / in_progress run.
	var runIDs []int64
	seen := map[int64]bool{}
	type run struct {
		ID     int64  `json:"id"`
		Status string `json:"status"`
	}
	var newest struct {
		WorkflowRuns []run `json:"workflow_runs"`
	}
	if err := c.do(ctx, http.MethodGet, base+"/actions/runs?per_page=100", nil, &newest); err != nil {
		return nil, err
	}
	for _, r := range newest.WorkflowRuns {
		if r.Status != "completed" && !seen[r.ID] {
			seen[r.ID] = true
			runIDs = append(runIDs, r.ID)
		}
	}
	for _, st := range []string{"queued", "in_progress"} {
		for page := 1; page <= 10; page++ { // GitHub caps status-filtered results at 1000
			var runs struct {
				WorkflowRuns []run `json:"workflow_runs"`
			}
			p := fmt.Sprintf("%s/actions/runs?per_page=100&page=%d&status=%s", base, page, st)
			if err := c.do(ctx, http.MethodGet, p, nil, &runs); err != nil {
				return nil, err
			}
			for _, r := range runs.WorkflowRuns {
				if !seen[r.ID] {
					seen[r.ID] = true
					runIDs = append(runIDs, r.ID)
				}
			}
			if len(runs.WorkflowRuns) < 100 {
				break
			}
		}
	}
	for _, runID := range runIDs {
		for page := 1; page <= 10; page++ {
			var js struct {
				Jobs []Job `json:"jobs"`
			}
			p := fmt.Sprintf("%s/actions/runs/%d/jobs?filter=latest&per_page=100&page=%d", base, runID, page)
			if err := c.do(ctx, http.MethodGet, p, nil, &js); err != nil {
				return nil, err
			}
			for _, j := range js.Jobs {
				if j.Status == "queued" {
					jobs = append(jobs, j)
				}
			}
			if len(js.Jobs) < 100 {
				break
			}
		}
	}
	return jobs, nil
}
