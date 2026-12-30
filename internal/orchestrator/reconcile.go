package orchestrator

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/ephemeralrunners/pve-gh-runners/internal/github"
	"github.com/ephemeralrunners/pve-gh-runners/internal/proxmox"
)

func (o *Orchestrator) reconcileLoop(ctx context.Context) {
	defer o.wg.Done()
	t := time.NewTicker(o.cfg.ReconcileInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-o.reconcile:
		}
		o.reconcileOnce(ctx)
	}
}

func (o *Orchestrator) pollLoop(ctx context.Context) {
	defer o.wg.Done()
	t := time.NewTicker(o.cfg.GitHub.PollInterval)
	defer t.Stop()
	for {
		o.pollOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// pollOnce feeds queued jobs from the polled repos into the backlog, and drops
// backlog entries from those repos that are no longer queued (started elsewhere,
// cancelled), since without webhooks nothing else tells us.
func (o *Orchestrator) pollOnce(ctx context.Context) {
	start := time.Now()
	queued := map[jobKey]bool{}
	polled := map[string]bool{}
	for _, a := range o.accounts {
		if a.cfg.Polling() && ctx.Err() == nil {
			o.pollAccount(ctx, a, queued, polled)
		}
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	for id, b := range o.backlog {
		if polled[strings.ToLower(b.Repo)] && !queued[id] && b.Added.Before(start) {
			o.log.Info("job is no longer queued; dropping it", "job", b.ID, "repo", b.Repo)
			o.jobTakenLocked(id)
		}
	}
	// Jobs we made a runner for that are no longer queued started (on that
	// runner or another), finished or were cancelled. Without webhooks nothing
	// else tells us: record them, so they are never requeued, and so a runner
	// left without a job is freed soon instead of after idle_timeout. GitHub's
	// listings can briefly miss a job, so it must be missing from two polls in
	// a row: a job wrongly recorded as taken would never get another runner.
	for id, b := range o.spawned {
		if !polled[strings.ToLower(b.Repo)] || !b.SpawnedAt.Before(start) {
			continue
		}
		if queued[id] {
			b.Misses = 0
			continue
		}
		if b.Misses++; b.Misses >= 2 {
			o.log.Debug("job we made a runner for is no longer queued", "job", b.ID, "repo", b.Repo)
			o.jobTakenLocked(id)
		}
	}
}

// pollAccount polls one account's repositories, recording the queued jobs it
// saw and the repos it polled successfully.
func (o *Orchestrator) pollAccount(ctx context.Context, a *account, queued map[jobKey]bool, polled map[string]bool) {
	repos := append([]string(nil), a.cfg.PollRepos...)
	if a.cfg.PollAllRepos {
		all, err := a.gh.ListRepos(ctx, a.cfg.AllowPublicRepos)
		if err != nil {
			if ctx.Err() == nil {
				o.log.Warn("listing repositories to poll failed", "account", a.cfg.Name(), "err", err)
			}
		}
		seen := map[string]bool{}
		for _, r := range repos {
			seen[strings.ToLower(r)] = true
		}
		for _, r := range all {
			if !seen[strings.ToLower(r)] {
				repos = append(repos, r)
			}
		}
	}
	for _, repo := range repos {
		// Listed poll_repos are not filtered by ListRepos: apply the same
		// public-repository rule as the webhook path.
		if !a.cfg.AllowPublicRepos {
			private, err := o.repoPrivate(ctx, a, repo)
			if err != nil {
				if ctx.Err() == nil {
					o.log.Warn("checking repository visibility failed; not polling it", "repo", repo, "err", err)
				}
				continue
			}
			if !private {
				o.log.Debug("not polling public repository (allow_public_repos is off)", "repo", repo)
				continue
			}
		}
		jobs, err := a.gh.QueuedJobs(ctx, repo)
		if err != nil {
			if ctx.Err() == nil {
				o.log.Warn("polling queued jobs failed", "repo", repo, "err", err)
			}
			continue
		}
		polled[strings.ToLower(repo)] = true
		for _, j := range jobs {
			queued[keyOf(repo, j.ID)] = true
			o.JobQueued(j, repo)
		}
	}
}

func parseDescription(desc string) map[string]string {
	m := map[string]string{}
	for _, line := range strings.Split(desc, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			m[k] = v
		}
	}
	return m
}

type teardown struct {
	in      *Instance
	reason  string
	state   State // state when selected; the teardown is dropped if it changed
	failure bool  // counts as a failed attempt for the job
	confirm bool  // only act if a live status query agrees (stopped / missing)
}

// reconcileOnce compares what Proxmox and GitHub report with what we know and
// tears down finished, stuck, idle and orphaned runners.
func (o *Orchestrator) reconcileOnce(ctx context.Context) {
	guests, err := o.pve.ClusterGuests(ctx)
	if err != nil {
		if ctx.Err() == nil {
			o.log.Warn("reconcile: listing guests failed", "err", err)
		}
		return
	}
	now := time.Now()

	o.mu.Lock()
	o.expireJITLocked()
	known := map[string]bool{}
	for _, in := range o.instances {
		known[in.Hostname] = true
	}
	o.mu.Unlock()

	// Ours: our hostname pattern, in our VMID range, and either carrying our tag
	// or already known to us (the tag is set right after the clone).
	ours := map[int]proxmox.Resource{}
	for _, g := range guests {
		if g.Type == "lxc" && g.Template == 0 && o.hostRe.MatchString(g.Name) && o.inRange(g.VMID) &&
			(g.HasTag(o.cfg.Tag) || known[g.Name]) {
			ours[g.VMID] = g
		}
	}

	// Adopt containers we do not know about (e.g. state file lost).
	o.mu.Lock()
	var unknown []proxmox.Resource
	for id, g := range ours {
		if o.instances[id] == nil {
			unknown = append(unknown, g)
		}
	}
	o.mu.Unlock()
	for _, g := range unknown {
		in := &Instance{VMID: g.VMID, Node: g.Node, Hostname: g.Name, State: StateRunning, Adopted: true,
			Created: now.Add(-time.Duration(g.Uptime) * time.Second), cloned: true}
		if cfg, err := o.pve.LXCConfig(ctx, g.Node, g.VMID); err == nil {
			meta := parseDescription(stringOf(cfg["description"]))
			in.Profile = meta["profile"]
			in.RunnerName = meta["runner_name"]
			in.RunnerID, _ = strconv.ParseInt(meta["runner_id"], 10, 64)
			in.JobID, _ = strconv.ParseInt(meta["job_id"], 10, 64)
			in.JobRepo = meta["job_repo"]
			in.Scope = github.Scope(meta["runner_scope"])
			if t, err := time.Parse(time.RFC3339, meta["created"]); err == nil {
				in.Created = t
			}
		}
		in.Fetched = in.Created
		if a := o.accountForRepo(in.JobRepo); in.Scope == "" && a != nil {
			in.Scope = a.gh.ScopeFor(in.JobRepo)
		}
		o.mu.Lock()
		if o.instances[g.VMID] == nil {
			o.instances[g.VMID] = in
			if in.RunnerID != 0 {
				o.registerLocked(in.Scope, in.RunnerID, in.Created)
			}
			o.log.Info("adopted existing runner container", "vmid", g.VMID, "runner", in.RunnerName, "status", g.Status)
		}
		o.mu.Unlock()
	}

	var kill []teardown
	var idle []idleRunner
	o.mu.Lock()
	for id, in := range o.instances {
		if in.State == StateProvisioning || in.State == StateDraining {
			continue
		}
		g, exists := ours[id]
		if exists && g.Name == in.Hostname {
			in.cloned = true // e.g. restored from a state file written mid-clone
		}
		// /cluster/resources lags; right after a start it may still say stopped/missing.
		fresh := !in.Started.IsZero() && now.Sub(in.Started) < o.startGrace
		switch {
		case !exists && !fresh:
			kill = append(kill, teardown{in, "container disappeared", in.State, false, true})
		case exists && g.Status == "stopped" && !fresh:
			reason := "container stopped (job finished or runner exited)"
			if in.State == StateBooting {
				reason = "container stopped before fetching its JIT config"
			}
			kill = append(kill, teardown{in, reason, in.State, in.State == StateBooting, true})
		case now.Sub(in.Created) > o.cfg.MaxLifetime:
			kill = append(kill, teardown{in, "max lifetime exceeded", in.State, false, false})
		case in.State == StateBooting && now.Sub(in.Created) > o.cfg.BootTimeout:
			kill = append(kill, teardown{in, "container did not fetch its JIT config in time", in.State, true, false})
		case in.State == StateRunning && !in.Busy && now.Sub(in.Fetched) > o.cfg.IdleTimeout:
			idle = append(idle, idleRunner{in, "idle timeout"})
		case in.State == StateRunning && !in.Busy && !in.jobGone.IsZero() &&
			now.Sub(in.jobGone) > o.goneGrace && now.Sub(in.Fetched) > o.goneGrace:
			idle = append(idle, idleRunner{in, "its job was cancelled or taken by another runner"})
		}
	}
	o.mu.Unlock()

	// Idle runners: ask GitHub whether they are busy before removing them.
	for _, ir := range idle {
		in := ir.in
		if in.RunnerID == 0 {
			kill = append(kill, teardown{in, "idle and unknown runner id", StateRunning, false, false})
			continue
		}
		acct := o.accountForScope(in.Scope)
		if acct == nil {
			kill = append(kill, teardown{in, "idle, and no configured GitHub account manages its runner", StateRunning, false, false})
			continue
		}
		r, err := acct.gh.GetRunner(ctx, in.Scope, in.RunnerID)
		switch {
		case github.IsStatus(err, 404):
			kill = append(kill, teardown{in, "runner no longer registered", StateRunning, false, false})
		case err != nil:
			o.log.Warn("reconcile: get runner failed", "runner", in.RunnerName, "err", err)
		case r.Busy:
			o.mu.Lock()
			in.Busy = true
			o.mu.Unlock()
		default:
			// Deleting first means GitHub cannot assign it a job while we stop it;
			// if it just became busy the delete fails and we leave it alone.
			if err := acct.gh.DeleteRunner(ctx, in.Scope, in.RunnerID); err != nil {
				o.log.Info("idle runner could not be deregistered, leaving it", "runner", in.RunnerName, "err", err)
				continue
			}
			o.mu.Lock()
			delete(o.registered, runnerKeyOf(in.Scope, in.RunnerID))
			in.RunnerID = 0
			o.mu.Unlock()
			kill = append(kill, teardown{in, ir.reason, StateRunning, false, false})
		}
	}

	for _, k := range kill {
		if k.confirm && !o.confirmGone(ctx, k.in) {
			continue
		}
		o.mu.Lock()
		if k.in.State != k.state {
			o.mu.Unlock() // it moved on (e.g. fetched its config) since we looked
			continue
		}
		// If the job it was made for never started, it needs another runner.
		o.requeueLocked(k.in, k.reason, k.failure)
		o.mu.Unlock()
		o.destroy(ctx, k.in, k.reason)
	}

	o.sweepGitHubRunners(ctx)
}

type idleRunner struct {
	in     *Instance
	reason string
}

func stringOf(v any) string {
	s, _ := v.(string)
	return s
}

// confirmGone double-checks with a live status query that a container is
// really stopped or gone (or no longer ours), as /cluster/resources may lag.
func (o *Orchestrator) confirmGone(ctx context.Context, in *Instance) bool {
	o.mu.Lock()
	node, vmid, host := in.Node, in.VMID, in.Hostname
	o.mu.Unlock()
	if node == "" || vmid == 0 {
		return true
	}
	st, err := o.pve.LXCStatusCurrent(ctx, node, vmid)
	switch {
	case proxmox.IsNotFound(err):
		return true
	case err != nil:
		o.log.Warn("reconcile: live status check failed", "vmid", vmid, "err", err)
		return false
	case st.Name != host:
		return true // the VMID belongs to some other guest now
	default:
		return st.Status == "stopped"
	}
}

// sweepGitHubRunners removes runner registrations we created that no container
// uses any more (e.g. the container was destroyed while the runner was busy, or
// the daemon crashed after registering). Runners we did not register are never
// touched. In user mode registrations live on many repos: one listing each.
func (o *Orchestrator) sweepGitHubRunners(ctx context.Context) {
	o.mu.Lock()
	scopes := map[github.Scope]bool{}
	for _, r := range o.registered {
		scopes[r.Scope] = true
	}
	o.mu.Unlock()
	for scope := range scopes {
		if ctx.Err() != nil {
			return
		}
		o.sweepScope(ctx, scope)
	}
}

func (o *Orchestrator) sweepScope(ctx context.Context, scope github.Scope) {
	acct := o.accountForScope(scope)
	if acct == nil {
		// Its account was removed from the config: we can no longer manage
		// these registrations, so stop tracking them.
		o.mu.Lock()
		for k, reg := range o.registered {
			if reg.Scope == scope {
				delete(o.registered, k)
			}
		}
		o.mu.Unlock()
		o.log.Warn("forgetting GitHub runners in a scope no configured account manages", "scope", scope)
		return
	}
	runners, err := acct.gh.ListRunners(ctx, scope)
	if github.IsStatus(err, 404) {
		runners, err = nil, nil // repo deleted or app uninstalled: nothing left to clean
	}
	if err != nil {
		if ctx.Err() == nil {
			o.log.Warn("reconcile: listing GitHub runners failed", "scope", scope, "err", err)
		}
		return
	}
	listed := map[int64]github.Runner{}
	for _, r := range runners {
		listed[r.ID] = r
	}
	o.mu.Lock()
	inUse := map[int64]bool{} // runner IDs in this scope that a container uses
	for _, in := range o.instances {
		if in.RunnerID != 0 && in.Scope == scope {
			inUse[in.RunnerID] = true
		}
	}
	for in := range o.pending {
		if in.Scope == scope {
			inUse[in.RunnerID] = true
		}
	}
	var stale []github.Runner
	for k, reg := range o.registered {
		if reg.Scope != scope {
			continue
		}
		r, ok := listed[reg.ID]
		switch {
		case !ok:
			if time.Since(reg.Since) > time.Minute {
				delete(o.registered, k) // gone from GitHub (JIT runners remove themselves)
			}
		case !inUse[reg.ID] && r.Status == "offline" && !r.Busy && time.Since(reg.Since) > 2*time.Minute:
			stale = append(stale, r)
		}
	}
	o.mu.Unlock()
	for _, r := range stale {
		if err := acct.gh.DeleteRunner(ctx, scope, r.ID); err != nil {
			o.log.Warn("could not delete orphaned GitHub runner", "runner", r.Name, "err", err)
			continue
		}
		o.log.Info("deleted orphaned GitHub runner", "runner", r.Name, "scope", scope)
		o.mu.Lock()
		delete(o.registered, runnerKeyOf(scope, r.ID))
		o.mu.Unlock()
	}
}

// repoPrivate caches repository visibility for an hour.
func (o *Orchestrator) repoPrivate(ctx context.Context, a *account, repo string) (bool, error) {
	key := strings.ToLower(repo)
	o.mu.Lock()
	v, ok := o.visibility[key]
	o.mu.Unlock()
	if ok && time.Since(v.at) < time.Hour {
		return v.private, nil
	}
	private, err := a.gh.RepoPrivate(ctx, repo)
	if err != nil {
		return false, err
	}
	o.mu.Lock()
	o.visibility[key] = visibility{private: private, at: time.Now()}
	o.mu.Unlock()
	return private, nil
}

type visibility struct {
	private bool
	at      time.Time
}
