// Package orchestrator turns queued GitHub jobs into ephemeral Proxmox LXC runners.
//
// Lifecycle of one runner:
//
//	job queued (webhook/poll) -> backlog -> provision: allocate VMID, clone template,
//	generate JIT config, configure, start -> container fetches JIT config once
//	(/jit/<hostname>) -> runs one job -> powers off -> reconciler destroys it.
//
// The reconciler also removes containers that never fetched their config, idle
// runners (e.g. their job was cancelled), containers past max lifetime and
// offline GitHub registrations that look like ours but have no container.
package orchestrator

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ephemeralrunners/pve-gh-runners/internal/config"
	"github.com/ephemeralrunners/pve-gh-runners/internal/github"
	"github.com/ephemeralrunners/pve-gh-runners/internal/proxmox"
)

type State string

const (
	StateProvisioning State = "provisioning" // cloning / configuring / starting
	StateBooting      State = "booting"      // started, waiting for the container to fetch its JIT config
	StateRunning      State = "running"      // JIT config handed out, runner is (or should be) online
	StateDraining     State = "draining"     // being destroyed
)

const (
	maxAttempts = 3
	// defaultStartGrace: /cluster/resources lags behind (pvestatd); ignore
	// "stopped" or "missing" there for this long after a start.
	defaultStartGrace = 45 * time.Second
	// defaultRefetchGrace: the same container may fetch its JIT config again for
	// this long, in case the first response got lost.
	defaultRefetchGrace = 2 * time.Minute
	// jobGoneGrace: how long a runner whose job went away (cancelled, or taken
	// by another runner) may stay idle before it is removed.
	jobGoneGrace = 2 * time.Minute
	// destroyTimeout bounds one teardown, so a Proxmox task that never ends
	// cannot block the reconciler.
	destroyTimeout = 5 * time.Minute
)

type Instance struct {
	VMID       int          `json:"vmid"`
	Node       string       `json:"node"`
	Profile    string       `json:"profile"`
	Hostname   string       `json:"-"` // contains the one-time fetch token: never expose
	RunnerName string       `json:"runner_name"`
	RunnerID   int64        `json:"runner_id"`
	JobID      int64        `json:"job_id,omitempty"` // job it was created for (it may run another)
	JobRepo    string       `json:"job_repo,omitempty"`
	Scope      github.Scope `json:"scope,omitempty"` // where the runner is registered
	State      State        `json:"state"`
	Created    time.Time    `json:"created"`
	Started    time.Time    `json:"started,omitempty"`
	Fetched    time.Time    `json:"fetched,omitempty"`
	Busy       bool         `json:"busy"`
	Adopted    bool         `json:"adopted,omitempty"`

	jit        string
	fetchIP    string // address that claimed the JIT config (re-fetch grace)
	cloned     bool   // a container with our config exists at VMID (we may touch it)
	prevState  State
	jobAttempt int
	// jobGone is when the job this runner was made for was taken by another
	// runner, finished or cancelled. Unless it is busy, it is then removed
	// after jobGoneGrace instead of idle_timeout.
	jobGone time.Time
}

// jobKey identifies a job: its repository (lowercased) and ID. Keying jobs by
// repository means a webhook signed for one account cannot touch another
// account's jobs.
type jobKey string

func keyOf(repo string, id int64) jobKey {
	return jobKey(strings.ToLower(repo) + "#" + strconv.FormatInt(id, 10))
}

func (b *backlogJob) key() jobKey { return keyOf(b.Repo, b.ID) }

// jobKey is the job this instance was created for (or now serves).
func (in *Instance) jobKey() jobKey { return keyOf(in.JobRepo, in.JobID) }

type backlogJob struct {
	ID        int64     `json:"id"`
	Repo      string    `json:"repo"`
	Profile   string    `json:"profile"`
	Added     time.Time `json:"added"`
	Attempts  int       `json:"attempts"`
	NotBefore time.Time `json:"not_before,omitempty"`
	SpawnedAt time.Time `json:"spawned_at,omitempty"`
	// Misses counts consecutive successful polls of its repo that did not
	// list this spawned job as queued.
	Misses int `json:"misses,omitempty"`
}

type Orchestrator struct {
	cfg *config.Config
	pve *proxmox.Client
	// accounts are the configured GitHub accounts; each repository belongs to
	// exactly one of them (config validation guarantees it).
	accounts []*account
	log      *slog.Logger

	profiles map[string]*config.Profile
	hostRe   *regexp.Regexp // matches hostnames we create

	mu         sync.Mutex
	instances  map[int]*Instance          // by VMID
	byHost     map[string]*Instance       // hostname -> instance, only while its JIT config is unclaimed
	backlog    map[jobKey]*backlogJob     // jobs waiting for a runner
	spawned    map[jobKey]*backlogJob     // jobs a runner was created for, not yet seen started
	done       map[jobKey]time.Time       // jobs seen started/completed
	pending    map[*Instance]bool         // scheduled, VMID not yet allocated
	blocked    map[int]time.Time          // VMIDs that collided with someone else's guest
	registered map[runnerKey]registration // GitHub runners we registered and have not seen removed
	visibility map[string]visibility      // poll_repos visibility cache
	cloneMu    map[int]*sync.Mutex        // per template VMID
	allocMu    sync.Mutex
	saveMu     sync.Mutex
	lastSaved  []byte

	startGrace, refetchGrace, goneGrace time.Duration

	kick      chan struct{}
	reconcile chan struct{}
	wg        sync.WaitGroup
}

// account pairs a configured GitHub account with its API client.
type account struct {
	cfg *config.GitHubAccount
	gh  *github.Client
}

// New creates an orchestrator. clients[i] is the API client for
// cfg.GitHub.Accounts[i].
func New(cfg *config.Config, pve *proxmox.Client, clients []*github.Client, log *slog.Logger) *Orchestrator {
	if len(clients) != len(cfg.GitHub.Accounts) {
		panic("orchestrator: one GitHub client per account is required")
	}
	o := &Orchestrator{
		cfg: cfg, pve: pve, log: log,
		profiles:     map[string]*config.Profile{},
		instances:    map[int]*Instance{},
		byHost:       map[string]*Instance{},
		backlog:      map[jobKey]*backlogJob{},
		spawned:      map[jobKey]*backlogJob{},
		done:         map[jobKey]time.Time{},
		pending:      map[*Instance]bool{},
		blocked:      map[int]time.Time{},
		registered:   map[runnerKey]registration{},
		visibility:   map[string]visibility{},
		cloneMu:      map[int]*sync.Mutex{},
		startGrace:   defaultStartGrace,
		refetchGrace: defaultRefetchGrace,
		goneGrace:    jobGoneGrace,
		kick:         make(chan struct{}, 1),
		reconcile:    make(chan struct{}, 1),
		hostRe:       regexp.MustCompile(`^` + regexp.QuoteMeta(cfg.NamePrefix) + `-[0-9]+-[0-9a-f]{24}$`),
	}
	for i := range cfg.GitHub.Accounts {
		o.accounts = append(o.accounts, &account{cfg: &cfg.GitHub.Accounts[i], gh: clients[i]})
	}
	for i := range cfg.Profiles {
		p := &cfg.Profiles[i]
		o.profiles[p.Name] = p
		if o.cloneMu[p.Template] == nil {
			o.cloneMu[p.Template] = &sync.Mutex{}
		}
	}
	return o
}

// accountForRepo returns the account a job in repo ("owner/name") belongs to,
// or nil if no configured account covers it.
func (o *Orchestrator) accountForRepo(repo string) *account {
	for _, a := range o.accounts {
		if a.gh.Covers(repo) {
			return a
		}
	}
	return nil
}

// accountForScope returns the account whose credentials manage runners in
// scope, or nil (e.g. the account was removed from the config).
func (o *Orchestrator) accountForScope(scope github.Scope) *account {
	for _, a := range o.accounts {
		if a.gh.Owns(scope) {
			return a
		}
	}
	return nil
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func poke(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// Run starts the scheduler, reconciler, state saver and optional poller; it
// blocks until ctx ends. Runner containers are left alone on shutdown.
func (o *Orchestrator) Run(ctx context.Context) {
	o.loadState()
	o.reconcileOnce(ctx) // adopt / clean what exists before creating anything
	o.wg.Add(3)
	go o.schedulerLoop(ctx)
	go o.reconcileLoop(ctx)
	go o.saveLoop(ctx)
	if o.cfg.GitHub.Polling() {
		o.wg.Add(1)
		go o.pollLoop(ctx)
	}
	<-ctx.Done()
	o.wg.Wait()
	o.saveState()
}

// ---------------------------------------------------------------- job intake

func (o *Orchestrator) matchProfile(labels []string) *config.Profile {
	for i := range o.cfg.Profiles {
		if o.cfg.Profiles[i].Matches(labels) {
			return &o.cfg.Profiles[i]
		}
	}
	return nil
}

// JobQueued records a queued job; a runner will be created for it when capacity allows.
func (o *Orchestrator) JobQueued(j github.Job, repo string) {
	p := o.matchProfile(j.Labels)
	if p == nil {
		o.log.Debug("ignoring job: no profile matches its labels", "job", j.ID, "repo", repo, "labels", j.Labels)
		return
	}
	k := keyOf(repo, j.ID)
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, ok := o.done[k]; ok {
		return
	}
	if _, ok := o.backlog[k]; ok {
		return
	}
	if b, ok := o.spawned[k]; ok {
		// Still queued at GitHub. Fine while a runner made for it exists; if that
		// runner is gone (e.g. it exited without taking a job), queue it again.
		if o.hasRunnerForLocked(k) || time.Since(b.SpawnedAt) < o.startGrace {
			return
		}
		delete(o.spawned, k)
		b.SpawnedAt, b.NotBefore = time.Time{}, time.Time{}
		o.backlog[k] = b
		o.log.Info("job still queued but its runner is gone; queueing again", "job", j.ID, "repo", repo)
		poke(o.kick)
		return
	}
	o.backlog[k] = &backlogJob{ID: j.ID, Repo: repo, Profile: p.Name, Added: time.Now()}
	o.log.Info("job queued", "job", j.ID, "repo", repo, "profile", p.Name, "labels", j.Labels)
	poke(o.kick)
}

type registration struct {
	Since time.Time    `json:"since"`
	Scope github.Scope `json:"scope"`
	ID    int64        `json:"id"`
}

// runnerKey identifies a runner registration. Runner IDs are only unique
// within one GitHub host, so the scope is part of the key.
type runnerKey string

func runnerKeyOf(scope github.Scope, id int64) runnerKey {
	return runnerKey(string(scope) + "#" + strconv.FormatInt(id, 10))
}

func (o *Orchestrator) registerLocked(scope github.Scope, id int64, since time.Time) {
	o.registered[runnerKeyOf(scope, id)] = registration{Since: since, Scope: scope, ID: id}
}

func (o *Orchestrator) hasRunnerForLocked(job jobKey) bool {
	for _, in := range o.instances {
		if in.jobKey() == job && in.State != StateDraining {
			return true
		}
	}
	for in := range o.pending {
		if in.jobKey() == job {
			return true
		}
	}
	return false
}

// instanceByRunnerLocked finds our runner named name, but only if it could
// have taken a job from repo: registered on that repo, or on its org. So an
// event about one account's repository never affects another account's runners.
func (o *Orchestrator) instanceByRunnerLocked(name, repo string) *Instance {
	if name == "" {
		return nil
	}
	a := o.accountForRepo(repo)
	if a == nil {
		return nil
	}
	scope := a.gh.ScopeFor(repo)
	for _, in := range o.instances {
		if in.RunnerName == name && in.Scope == scope {
			return in
		}
	}
	return nil
}

// JobStarted keeps the backlog honest and marks our runner busy.
//
// GitHub hands a queued job to any idle runner with matching labels, so the
// runner we created for job X may start job Y instead. In that case X still
// needs a runner: it goes back to the backlog.
func (o *Orchestrator) JobStarted(j github.Job, repo string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	k := keyOf(repo, j.ID)
	o.jobTakenLocked(k)
	in := o.instanceByRunnerLocked(j.RunnerName, repo)
	if in == nil {
		return
	}
	in.Busy = true
	x, xID, xRepo := in.jobKey(), in.JobID, in.JobRepo
	if xID == 0 || x == k {
		return
	}
	in.JobID, in.JobRepo = j.ID, repo
	if _, ok := o.spawned[x]; !ok {
		return
	}
	// If another of our runners was made for j and has not started anything,
	// the two simply swapped: that runner now serves x.
	for _, other := range o.instances {
		// (A runner registered on one repo can only take that repo's jobs.)
		if other != in && other.jobKey() == k && other.Scope == in.Scope && !other.Busy && other.State != StateDraining {
			other.JobID, other.JobRepo, other.jobGone = xID, xRepo, time.Time{}
			return
		}
	}
	for other := range o.pending {
		if other.jobKey() == k && other.Scope == in.Scope {
			other.JobID, other.JobRepo, other.jobGone = xID, xRepo, time.Time{}
			return
		}
	}
	o.log.Info("runner took a different job; re-queueing the job it was created for",
		"runner", in.RunnerName, "took", j.ID, "requeued", xID)
	o.requeueLocked(&Instance{JobID: xID, Profile: in.Profile, JobRepo: xRepo}, "runner took another job", false)
}

// JobCompleted drops the job (it may have been cancelled while queued).
func (o *Orchestrator) JobCompleted(j github.Job, repo string) {
	o.mu.Lock()
	o.jobTakenLocked(keyOf(repo, j.ID))
	ours := o.instanceByRunnerLocked(j.RunnerName, repo) != nil
	o.mu.Unlock()
	if ours {
		// The container powers itself off after the job; reclaim it soon.
		time.AfterFunc(10*time.Second, func() { poke(o.reconcile) })
	}
}

// jobTakenLocked records that job k no longer needs a runner: it started,
// finished or was cancelled. Runners made for it that are not busy are
// marked, so the reconciler frees their slot soon (after checking with GitHub
// that they really are idle).
func (o *Orchestrator) jobTakenLocked(k jobKey) {
	delete(o.backlog, k)
	delete(o.spawned, k)
	now := time.Now()
	o.done[k] = now
	for _, in := range o.instances {
		if in.jobKey() == k && !in.Busy && in.jobGone.IsZero() {
			in.jobGone = now
		}
	}
	for in := range o.pending {
		if in.jobKey() == k && in.jobGone.IsZero() {
			in.jobGone = now
		}
	}
}

// ---------------------------------------------------------------- scheduler

func (o *Orchestrator) schedulerLoop(ctx context.Context) {
	defer o.wg.Done()
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		o.schedule(ctx)
		select {
		case <-ctx.Done():
			return
		case <-o.kick:
		case <-t.C:
		}
	}
}

func (o *Orchestrator) countsLocked() (total int, per map[string]int) {
	per = map[string]int{}
	for _, in := range o.instances {
		total++
		per[in.Profile]++
	}
	for in := range o.pending {
		total++
		per[in.Profile]++
	}
	return
}

func (o *Orchestrator) schedule(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now()

	// Expire old bookkeeping. GitHub fails jobs that stay queued for 24h.
	for id, b := range o.backlog {
		if now.Sub(b.Added) > o.cfg.BacklogTTL {
			o.log.Warn("dropping job from backlog: too old", "job", b.ID, "repo", b.Repo)
			delete(o.backlog, id)
		}
	}
	for id, b := range o.spawned {
		if now.Sub(b.SpawnedAt) > o.cfg.BacklogTTL {
			delete(o.spawned, id)
		}
	}
	for id, t := range o.done {
		if now.Sub(t) > o.cfg.BacklogTTL {
			delete(o.done, id)
		}
	}
	for id, t := range o.blocked {
		if now.Sub(t) > time.Hour {
			delete(o.blocked, id)
		}
	}

	jobs := make([]*backlogJob, 0, len(o.backlog))
	for _, b := range o.backlog {
		jobs = append(jobs, b)
	}
	sort.Slice(jobs, func(i, k int) bool { return jobs[i].Added.Before(jobs[k].Added) })

	total, per := o.countsLocked()
	for _, b := range jobs {
		if total >= o.cfg.MaxRunners {
			return
		}
		p := o.profiles[b.Profile]
		if p == nil {
			delete(o.backlog, b.key()) // profile removed from config
			continue
		}
		acct := o.accountForRepo(b.Repo)
		if acct == nil {
			o.log.Warn("dropping job: no configured GitHub account covers its repository", "job", b.ID, "repo", b.Repo)
			delete(o.backlog, b.key()) // e.g. its account was removed from the config
			continue
		}
		if per[p.Name] >= p.MaxRunners || now.Before(b.NotBefore) {
			continue
		}
		delete(o.backlog, b.key())
		b.SpawnedAt = now
		o.spawned[b.key()] = b
		in := &Instance{Profile: p.Name, JobID: b.ID, JobRepo: b.Repo, Scope: acct.gh.ScopeFor(b.Repo), State: StateProvisioning, Created: now, jobAttempt: b.Attempts}
		o.pending[in] = true
		total++
		per[p.Name]++
		o.wg.Add(1)
		go func() {
			defer o.wg.Done()
			o.provision(ctx, p, in)
		}()
	}
}

// requeueLocked puts the job an instance was created for back in the backlog,
// unless it has been seen starting. failure=true counts an attempt and backs off.
// Non-failures still wait briefly so that a late in_progress webhook (or, when
// polling, the next poll) can tell us the job is no longer queued.
func (o *Orchestrator) requeueLocked(in *Instance, why string, failure bool) {
	id, k := in.JobID, in.jobKey()
	if id == 0 {
		return
	}
	if _, taken := o.done[k]; taken {
		return
	}
	if _, waiting := o.backlog[k]; waiting {
		return
	}
	b := o.spawned[k]
	if b == nil {
		b = &backlogJob{ID: id, Repo: in.JobRepo, Profile: in.Profile, Added: in.Created, Attempts: in.jobAttempt}
	}
	delete(o.spawned, k)
	delay := 20 * time.Second
	if o.cfg.GitHub.Polling() && o.cfg.GitHub.PollInterval+15*time.Second > delay {
		delay = o.cfg.GitHub.PollInterval + 15*time.Second
	}
	if failure {
		b.Attempts++
		if b.Attempts >= maxAttempts {
			o.log.Error("giving up on job after repeated runner failures", "job", id, "repo", b.Repo, "reason", why)
			o.done[k] = time.Now()
			return
		}
		delay = time.Duration(b.Attempts*b.Attempts) * 30 * time.Second
	}
	b.SpawnedAt = time.Time{}
	b.NotBefore = time.Now().Add(delay)
	if b.Added.IsZero() {
		b.Added = time.Now()
	}
	if _, ok := o.profiles[b.Profile]; ok {
		o.backlog[k] = b
		poke(o.kick)
	}
}

// ---------------------------------------------------------------- provisioning

func (o *Orchestrator) inRange(vmid int) bool {
	pc := o.cfg.Proxmox
	return pc.VMIDMin == 0 || (vmid >= pc.VMIDMin && vmid <= pc.VMIDMax)
}

// allocVMID picks a free VMID and registers the instance under it.
func (o *Orchestrator) allocVMID(ctx context.Context, in *Instance) error {
	o.allocMu.Lock()
	defer o.allocMu.Unlock()

	guests, err := o.pve.ClusterGuests(ctx)
	if err != nil {
		return err
	}
	taken := map[int]bool{}
	for _, g := range guests {
		taken[g.VMID] = true
	}
	o.mu.Lock()
	for id := range o.instances {
		taken[id] = true
	}
	for id := range o.blocked {
		taken[id] = true
	}
	o.mu.Unlock()

	pc := o.cfg.Proxmox
	id := 0
	if pc.VMIDMin != 0 {
		for c := pc.VMIDMin; c <= pc.VMIDMax; c++ {
			if !taken[c] {
				id = c
				break
			}
		}
		if id == 0 {
			return fmt.Errorf("no free VMID in %d-%d", pc.VMIDMin, pc.VMIDMax)
		}
	} else {
		// nextid reserves nothing and ignores IDs we hold but have not created yet.
		n, err := o.pve.NextID(ctx)
		if err != nil {
			return err
		}
		for taken[n] {
			n++
		}
		id = n
	}
	o.mu.Lock()
	in.VMID = id
	delete(o.pending, in)
	o.instances[id] = in
	o.mu.Unlock()
	return nil
}

// releaseVMID undoes allocVMID after a clone collided with an existing guest.
func (o *Orchestrator) releaseVMID(in *Instance) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.instances[in.VMID] == in {
		delete(o.instances, in.VMID)
	}
	delete(o.byHost, in.Hostname)
	o.blocked[in.VMID] = time.Now()
	o.pending[in] = true
	in.VMID, in.Hostname, in.RunnerName = 0, "", ""
}

func (o *Orchestrator) description(in *Instance) string {
	return strings.Join([]string{
		"managed-by=pve-gh-runners",
		"profile=" + in.Profile,
		"runner_name=" + in.RunnerName,
		"runner_id=" + strconv.FormatInt(in.RunnerID, 10),
		"job_id=" + strconv.FormatInt(in.JobID, 10),
		"job_repo=" + in.JobRepo,
		"runner_scope=" + string(in.Scope),
		"created=" + in.Created.UTC().Format(time.RFC3339),
	}, "\n")
}

func (o *Orchestrator) provision(ctx context.Context, p *config.Profile, in *Instance) {
	log := o.log.With("profile", p.Name, "job", in.JobID)
	err := o.doProvision(ctx, p, in, log)
	if err == nil {
		return
	}
	log.Error("provisioning runner failed", "vmid", in.VMID, "err", err)
	// Clean up with a fresh context so a shutdown does not leave half-made runners.
	cctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	o.mu.Lock()
	o.requeueLocked(in, err.Error(), ctx.Err() == nil) // a shutdown is not the job's fault
	o.mu.Unlock()
	o.destroy(cctx, in, "provisioning failed")
	poke(o.kick)
}

func isCollision(err error) bool {
	return err != nil && strings.Contains(err.Error(), "already exists")
}

func (o *Orchestrator) doProvision(ctx context.Context, p *config.Profile, in *Instance, log *slog.Logger) error {
	// 1. VMID + clone. Retry with another VMID if someone else took ours.
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if err = o.allocVMID(ctx, in); err != nil {
			return fmt.Errorf("allocate vmid: %w", err)
		}
		o.mu.Lock()
		in.Node = p.CloneNode()
		in.Hostname = fmt.Sprintf("%s-%d-%s", o.cfg.NamePrefix, in.VMID, randHex(12))
		in.RunnerName = fmt.Sprintf("%s-%d-%s", o.cfg.NamePrefix, in.VMID, randHex(3))
		o.mu.Unlock()

		cp := url.Values{"hostname": {in.Hostname}, "description": {o.description(in)}}
		if p.FullClone {
			cp.Set("full", "1")
			if p.Storage != "" {
				cp.Set("storage", p.Storage)
			}
		} else {
			cp.Set("full", "0")
		}
		if p.Pool != "" {
			cp.Set("pool", p.Pool)
		}
		if p.TargetNode != "" && p.TargetNode != p.Node {
			cp.Set("target", p.TargetNode)
		}
		err = o.clone(ctx, p, in, cp)
		if !isCollision(err) {
			break
		}
		log.Warn("VMID taken by another guest, retrying with another", "vmid", in.VMID)
		o.releaseVMID(in)
	}
	if err != nil {
		return fmt.Errorf("clone template %d: %w", p.Template, err)
	}
	log = log.With("vmid", in.VMID, "runner", in.RunnerName)
	log.Info("cloned template", "template", p.Template, "node", in.Node)

	// 2. Register the JIT runner.
	acct := o.accountForScope(in.Scope)
	if acct == nil {
		return fmt.Errorf("no configured GitHub account manages %s", in.Scope)
	}
	// Runner groups exist only for org runners; repo runners use the default group.
	group := int64(0)
	if strings.HasPrefix(string(in.Scope), "orgs/") {
		group = p.RunnerGroupID
		if acct.cfg.RunnerGroupID != 0 {
			group = acct.cfg.RunnerGroupID
		}
	}
	jit, err := acct.gh.GenerateJITConfig(ctx, in.Scope, in.RunnerName, p.Labels, group, p.WorkFolder)
	if err != nil {
		return fmt.Errorf("generate JIT config: %w", err)
	}
	o.mu.Lock()
	in.RunnerID = jit.Runner.ID
	in.jit = jit.EncodedJITConfig
	o.registerLocked(in.Scope, jit.Runner.ID, time.Now())
	o.mu.Unlock()

	// 3. Configure.
	cfg := url.Values{
		"tags":        {o.cfg.Tag + ";ghr-" + p.Name},
		"onboot":      {"0"},
		"protection":  {"0"},
		"description": {o.description(in)},
	}
	if p.Cores > 0 {
		cfg.Set("cores", strconv.Itoa(p.Cores))
	}
	if p.MemoryMB > 0 {
		cfg.Set("memory", strconv.Itoa(p.MemoryMB))
	}
	if p.SwapMB != nil {
		cfg.Set("swap", strconv.Itoa(*p.SwapMB))
	}
	if p.Net0 != "" {
		cfg.Set("net0", p.Net0)
	}
	if err := o.pve.SetLXCConfig(ctx, in.Node, in.VMID, cfg); err != nil {
		return fmt.Errorf("configure: %w", err)
	}
	if p.DiskSize != "" {
		if err := o.growRootfs(ctx, in, p.DiskSize); err != nil {
			return fmt.Errorf("resize rootfs: %w", err)
		}
	}

	// 4. Start. The container may fetch its config before StartLXC returns.
	o.mu.Lock()
	o.byHost[in.Hostname] = in
	o.mu.Unlock()
	upid, err := o.pve.StartLXC(ctx, in.Node, in.VMID)
	if err == nil {
		err = o.pve.WaitTask(ctx, upid)
	}
	if err != nil {
		return fmt.Errorf("start: %w", err)
	}
	o.mu.Lock()
	in.Started = time.Now()
	if in.State == StateProvisioning { // it may already have fetched its config
		in.State = StateBooting
	}
	o.mu.Unlock()
	log.Info("runner container started")
	return nil
}

func (o *Orchestrator) growRootfs(ctx context.Context, in *Instance, size string) error {
	want, _ := proxmox.ParseSize(size)
	cur, err := o.pve.LXCConfig(ctx, in.Node, in.VMID)
	if err != nil {
		return err
	}
	rootfs, _ := cur["rootfs"].(string)
	if have, ok := proxmox.DiskSize(rootfs); ok && have >= want {
		return nil
	}
	upid, err := o.pve.ResizeLXC(ctx, in.Node, in.VMID, "rootfs", size)
	if err == nil {
		err = o.pve.WaitTask(ctx, upid)
	}
	return err
}

// clone serializes clones per template: PVE puts a "disk" lock on the source
// for the whole clone, so a concurrent clone fails with "CT is locked (disk)".
func (o *Orchestrator) clone(ctx context.Context, p *config.Profile, in *Instance, params url.Values) error {
	m := o.cloneMu[p.Template]
	m.Lock()
	defer m.Unlock()
	var err error
	for attempt := 0; attempt < 6; attempt++ {
		var upid string
		upid, err = o.pve.CloneLXC(ctx, p.Node, p.Template, in.VMID, params)
		if err == nil {
			// From here on a container with our hostname exists at VMID.
			o.mu.Lock()
			in.cloned = true
			o.mu.Unlock()
			return o.pve.WaitTask(ctx, upid)
		}
		if !strings.Contains(err.Error(), "is locked") && !strings.Contains(err.Error(), "can't lock file") {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt+1) * 2 * time.Second):
		}
	}
	return err
}

// ---------------------------------------------------------------- JIT hand-out

var (
	ErrUnknownHost = errors.New("unknown or already used hostname")
	ErrForbidden   = errors.New("request does not come from that container")
)

func (o *Orchestrator) fetchable(in *Instance, remoteIP string) bool {
	if in.jit == "" {
		return false
	}
	if in.State == StateBooting || in.State == StateProvisioning {
		return true
	}
	// Already claimed: only by the same address, shortly afterwards.
	return in.State == StateRunning && in.fetchIP == remoteIP && time.Since(in.Fetched) < o.refetchGrace
}

// TakeJIT returns the JIT config for a container exactly once.
func (o *Orchestrator) TakeJIT(ctx context.Context, hostname, remoteIP string) (string, error) {
	o.mu.Lock()
	in := o.byHost[hostname]
	if in == nil || !o.fetchable(in, remoteIP) {
		o.mu.Unlock()
		return "", ErrUnknownHost
	}
	node, vmid := in.Node, in.VMID
	o.mu.Unlock()

	if *o.cfg.VerifySourceIP {
		addrs, err := o.pve.LXCAddresses(ctx, node, vmid)
		if err != nil {
			return "", fmt.Errorf("look up container addresses: %w", err)
		}
		ok := false
		for _, a := range addrs {
			if normIP(a) == remoteIP {
				ok = true
			}
		}
		if !ok {
			o.log.Warn("JIT fetch from unexpected address", "vmid", vmid, "remote", remoteIP, "container_addrs", addrs)
			return "", ErrForbidden
		}
	}

	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.fetchable(in, remoteIP) || o.byHost[hostname] != in {
		return "", ErrUnknownHost
	}
	if in.State != StateRunning {
		// Stays claimable by this address for refetchGrace in case the response
		// is lost; expireJITLocked drops it afterwards.
		in.State = StateRunning
		in.Fetched = time.Now()
		in.fetchIP = remoteIP
		o.log.Info("runner fetched its JIT config", "vmid", vmid, "runner", in.RunnerName)
	} else {
		o.log.Warn("runner fetched its JIT config again", "vmid", vmid, "runner", in.RunnerName)
	}
	return in.jit, nil
}

// expireJITLocked forgets claimed JIT configs once the re-fetch grace is over.
func (o *Orchestrator) expireJITLocked() {
	for host, in := range o.byHost {
		if in.State == StateRunning && time.Since(in.Fetched) >= o.refetchGrace {
			in.jit = ""
			delete(o.byHost, host)
		}
	}
}

// ---------------------------------------------------------------- teardown

// destroy removes the GitHub registration and, if we created it, the container.
// Safe to call for partially provisioned instances.
func (o *Orchestrator) destroy(ctx context.Context, in *Instance, reason string) {
	ctx, cancel := context.WithTimeout(ctx, destroyTimeout)
	defer cancel()
	o.mu.Lock()
	if in.State == StateDraining {
		o.mu.Unlock()
		return
	}
	in.prevState, in.State = in.State, StateDraining
	in.jit = ""
	delete(o.byHost, in.Hostname)
	vmid, node, runnerID, cloned, host, scope := in.VMID, in.Node, in.RunnerID, in.cloned, in.Hostname, in.Scope
	o.mu.Unlock()

	log := o.log.With("vmid", vmid, "runner", in.RunnerName, "reason", reason)
	log.Info("destroying runner")

	acct := o.accountForScope(scope)
	if runnerID != 0 && acct == nil {
		log.Warn("cannot delete GitHub runner: no configured account manages its scope", "scope", scope)
	}
	if runnerID != 0 && acct != nil {
		if err := acct.gh.DeleteRunner(ctx, scope, runnerID); err != nil {
			// Busy runners cannot be deleted; once the container is gone the runner
			// goes offline and the orphan sweep removes it.
			log.Warn("could not delete GitHub runner (the orphan sweep will retry)", "err", err)
		} else {
			o.mu.Lock()
			delete(o.registered, runnerKeyOf(scope, runnerID))
			o.mu.Unlock()
		}
	}

	ok := true
	if cloned && vmid != 0 && node != "" {
		if err := o.destroyContainer(ctx, node, vmid, host); err != nil {
			log.Error("could not destroy container, will retry", "err", err)
			ok = false
		}
	}

	o.mu.Lock()
	if ok {
		delete(o.pending, in)
		if vmid != 0 && o.instances[vmid] == in {
			delete(o.instances, vmid)
		}
	} else {
		// Hand it back to the reconciler, which retries on its next pass.
		in.State = in.prevState
		if in.State == StateProvisioning || in.State == StateBooting {
			in.State = StateRunning
		}
	}
	o.mu.Unlock()
	poke(o.kick)
}

var errNotOurs = errors.New("refusing to touch a guest that is not ours")

func (o *Orchestrator) destroyContainer(ctx context.Context, node string, vmid int, hostname string) error {
	st, err := o.pve.LXCStatusCurrent(ctx, node, vmid)
	if proxmox.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	// Safety net: only ever destroy containers that carry our hostname.
	if st.Template != 0 || !o.hostRe.MatchString(st.Name) || (hostname != "" && st.Name != hostname) || !o.inRange(vmid) {
		o.log.Error("VMID now belongs to a different guest; leaving it alone", "vmid", vmid, "name", st.Name)
		return nil
	}
	if st.Status != "stopped" {
		upid, err := o.pve.StopLXC(ctx, node, vmid)
		if err == nil {
			err = o.pve.WaitTask(ctx, upid)
		}
		if err != nil && !proxmox.IsNotFound(err) {
			return fmt.Errorf("stop: %w", err)
		}
	}
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		upid, err := o.pve.DeleteLXC(ctx, node, vmid)
		if err == nil {
			err = o.pve.WaitTask(ctx, upid)
		}
		if err == nil || proxmox.IsNotFound(err) {
			return nil
		}
		lastErr = err
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt+1) * 2 * time.Second):
		}
	}
	return fmt.Errorf("delete: %w", lastErr)
}

// ---------------------------------------------------------------- status

type Status struct {
	Instances []Instance   `json:"instances"`
	Backlog   []backlogJob `json:"backlog"`
}

func (o *Orchestrator) Status() Status {
	o.mu.Lock()
	defer o.mu.Unlock()
	s := Status{Instances: []Instance{}, Backlog: []backlogJob{}}
	for _, in := range o.instances {
		s.Instances = append(s.Instances, *in)
	}
	for _, b := range o.backlog {
		s.Backlog = append(s.Backlog, *b)
	}
	sort.Slice(s.Instances, func(i, k int) bool { return s.Instances[i].VMID < s.Instances[k].VMID })
	sort.Slice(s.Backlog, func(i, k int) bool { return s.Backlog[i].Added.Before(s.Backlog[k].Added) })
	return s
}
