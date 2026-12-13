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
	scope string // "orgs/<org>" or "repos/<owner>/<repo>"
	hc    *http.Client
	auth  tokenSource
}

type Options struct {
	APIURL string
	Org    string
	Repo   string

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
	c := &Client{api: strings.TrimRight(o.APIURL, "/"), hc: &http.Client{Timeout: 30 * time.Second}}
	if o.Org != "" {
		c.scope = "orgs/" + url.PathEscape(o.Org)
	} else {
		owner, name, _ := strings.Cut(o.Repo, "/")
		c.scope = "repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name)
	}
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
func (c *Client) GenerateJITConfig(ctx context.Context, name string, labels []string, groupID int64) (*JITConfig, error) {
	in := map[string]any{"name": name, "labels": labels, "work_folder": "_work"}
	// runner_group_id is required by the API; repo-level runners use the default group 1.
	if groupID == 0 {
		groupID = 1
	}
	in["runner_group_id"] = groupID
	var out JITConfig
	if err := c.do(ctx, http.MethodPost, "/"+c.scope+"/actions/runners/generate-jitconfig", in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) GetRunner(ctx context.Context, id int64) (*Runner, error) {
	var r Runner
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/%s/actions/runners/%d", c.scope, id), nil, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// DeleteRunner removes a runner registration. A 404 is not an error.
func (c *Client) DeleteRunner(ctx context.Context, id int64) error {
	err := c.do(ctx, http.MethodDelete, fmt.Sprintf("/%s/actions/runners/%d", c.scope, id), nil, nil)
	if IsStatus(err, http.StatusNotFound) {
		return nil
	}
	return err
}

func (c *Client) ListRunners(ctx context.Context) ([]Runner, error) {
	var all []Runner
	for page := 1; page <= 50; page++ {
		var out struct {
			TotalCount int      `json:"total_count"`
			Runners    []Runner `json:"runners"`
		}
		p := fmt.Sprintf("/%s/actions/runners?per_page=100&page=%d", c.scope, page)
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
	// Runs whose jobs are waiting on runners show up as "queued" or, for
	// multi-job runs where some jobs already started, "in_progress".
	for _, st := range []string{"queued", "in_progress"} {
		var runIDs []int64
		for page := 1; page <= 10; page++ { // GitHub caps status-filtered results at 1000
			var runs struct {
				WorkflowRuns []struct {
					ID int64 `json:"id"`
				} `json:"workflow_runs"`
			}
			p := fmt.Sprintf("%s/actions/runs?per_page=100&page=%d&status=%s", base, page, st)
			if err := c.do(ctx, http.MethodGet, p, nil, &runs); err != nil {
				return nil, err
			}
			for _, r := range runs.WorkflowRuns {
				runIDs = append(runIDs, r.ID)
			}
			if len(runs.WorkflowRuns) < 100 {
				break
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
	}
	return jobs, nil
}
