package orchestrator

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"time"

	"github.com/ephemeralrunners/pve-gh-runners/internal/github"
)

func normIP(s string) string {
	if a, err := netip.ParseAddr(s); err == nil {
		return a.Unmap().WithZone("").String()
	}
	return s
}

// WebhookHandler serves GitHub webhooks. Expose only this one to GitHub.
func (o *Orchestrator) WebhookHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok\n") })
	mux.HandleFunc("POST /webhook", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 25<<20))
		if err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		if !github.VerifySignature(o.cfg.GitHub.WebhookSecret, r.Header.Get("X-Hub-Signature-256"), body) {
			o.log.Warn("webhook with bad signature", "remote", r.RemoteAddr, "delivery", r.Header.Get("X-GitHub-Delivery"))
			http.Error(w, "bad signature", http.StatusUnauthorized)
			return
		}
		switch r.Header.Get("X-GitHub-Event") {
		case "ping":
			io.WriteString(w, "pong\n")
			return
		case "workflow_job":
		default:
			w.WriteHeader(http.StatusAccepted)
			return
		}
		ev, err := github.ParseWorkflowJob(body)
		if err != nil {
			http.Error(w, "bad payload", http.StatusBadRequest)
			return
		}
		// A GitHub App's webhook carries events from all its installations: only
		// act on our own org / repo, or we would create runners that can never
		// be assigned.
		if !o.inScope(ev) {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if !ev.Repository.Private && !o.cfg.GitHub.AllowPublicRepos && ev.Action == "queued" {
			o.log.Debug("ignoring job from a public repository", "repo", ev.Repository.FullName, "job", ev.WorkflowJob.ID)
			w.WriteHeader(http.StatusAccepted)
			return
		}
		switch ev.Action {
		case "queued":
			o.JobQueued(ev.WorkflowJob, ev.Repository.FullName)
		case "in_progress":
			o.JobStarted(ev.WorkflowJob)
		case "completed":
			o.JobCompleted(ev.WorkflowJob)
		}
		w.WriteHeader(http.StatusAccepted)
	})
	return mux
}

func (o *Orchestrator) inScope(ev *github.WorkflowJobEvent) bool {
	if repo := o.cfg.GitHub.Repo; repo != "" {
		return equalFold(ev.Repository.FullName, repo)
	}
	owner := ev.Repository.Owner.Login
	if owner == "" {
		owner = ev.Organization.Login
	}
	if user := o.cfg.GitHub.User; user != "" {
		return ev.Repository.FullName != "" && equalFold(owner, user)
	}
	return equalFold(owner, o.cfg.GitHub.Org)
}

func equalFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		x, y := a[i], b[i]
		if 'A' <= x && x <= 'Z' {
			x += 'a' - 'A'
		}
		if 'A' <= y && y <= 'Z' {
			y += 'a' - 'A'
		}
		if x != y {
			return false
		}
	}
	return true
}

// StatusHandler serves /status (runners, backlog, repo names). It is meant for
// operators: by default it listens on localhost only.
func (o *Orchestrator) StatusHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok\n") })
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		enc.Encode(o.Status())
	})
	return mux
}

// RunnerHandler serves runner containers (JIT hand-out only). Untrusted job code
// can reach it, so it exposes nothing else. Keep it on the LAN.
func (o *Orchestrator) RunnerHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok\n") })
	mux.HandleFunc("GET /jit/{hostname}", func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			host = r.RemoteAddr
		}
		jit, err := o.TakeJIT(r.Context(), r.PathValue("hostname"), normIP(host))
		switch {
		case errors.Is(err, ErrUnknownHost):
			// 410 tells the bootstrap script to give up and power off.
			http.Error(w, "unknown or used", http.StatusGone)
		case errors.Is(err, ErrForbidden):
			http.Error(w, "forbidden", http.StatusForbidden)
		case err != nil:
			// Typically the container has no address yet; the client retries.
			// Never log the hostname: it is the fetch token.
			o.log.Warn("JIT fetch failed", "remote", host, "err", err)
			http.Error(w, "try again", http.StatusServiceUnavailable)
		default:
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Cache-Control", "no-store")
			io.WriteString(w, jit)
		}
	})
	return mux
}

// NewServer returns an http.Server with sane timeouts.
func NewServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}
