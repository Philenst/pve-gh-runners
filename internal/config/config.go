// Package config loads and validates the daemon configuration.
package config

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type Config struct {
	// WebhookListen is where GitHub webhooks are received (expose via reverse proxy / tunnel).
	WebhookListen string `yaml:"webhook_listen"`
	// RunnerListen is where runner containers fetch their JIT config. Keep this LAN-only.
	RunnerListen string `yaml:"runner_listen"`
	// StatusListen serves /status for operators. Empty string disables it.
	StatusListen *string `yaml:"status_listen"`

	Proxmox ProxmoxConfig `yaml:"proxmox"`
	GitHub  GitHubConfig  `yaml:"github"`

	// Prefix used for runner names / container hostnames. Lowercase letters, digits, '-'.
	NamePrefix string `yaml:"name_prefix"`
	// Proxmox tag put on every container we create; used to find our containers.
	Tag string `yaml:"tag"`

	// MaxRunners is a global cap on concurrently existing runner containers.
	MaxRunners int `yaml:"max_runners"`

	// BootTimeout: how long a new container may take to fetch its JIT config.
	BootTimeout time.Duration `yaml:"boot_timeout"`
	// IdleTimeout: a registered runner that has not picked up a job by then is removed.
	IdleTimeout time.Duration `yaml:"idle_timeout"`
	// MaxLifetime: hard limit on a runner container's lifetime.
	MaxLifetime time.Duration `yaml:"max_lifetime"`
	// ReconcileInterval: how often to reconcile containers/runners.
	ReconcileInterval time.Duration `yaml:"reconcile_interval"`
	// BacklogTTL: how long a queued job we could not yet serve is remembered.
	BacklogTTL time.Duration `yaml:"backlog_ttl"`

	// StateFile persists in-flight runners and queued jobs across restarts.
	// Set to "-" to disable.
	StateFile string `yaml:"state_file"`

	// VerifySourceIP makes the JIT endpoint check that the request comes from an IP
	// Proxmox reports for that container.
	VerifySourceIP *bool `yaml:"verify_source_ip"`

	Profiles []Profile `yaml:"profiles"`
}

type ProxmoxConfig struct {
	URL             string `yaml:"url"`          // e.g. https://pve.lan:8006
	TokenID         string `yaml:"token_id"`     // e.g. ghrunners@pve!orchestrator
	TokenSecret     string `yaml:"token_secret"` // or token_secret_file
	TokenSecretFile string `yaml:"token_secret_file"`
	InsecureTLS     bool   `yaml:"insecure_tls"`
	CAFile          string `yaml:"ca_file"`
	// VMIDMin/VMIDMax restrict which VMIDs we allocate. 0 = use /cluster/nextid.
	VMIDMin int `yaml:"vmid_min"`
	VMIDMax int `yaml:"vmid_max"`
}

type GitHubConfig struct {
	APIURL string `yaml:"api_url"` // default https://api.github.com
	// Exactly one of Org / Repo / User.
	Org  string `yaml:"org"`
	Repo string `yaml:"repo"` // owner/name
	// User: every repository of a personal account. GitHub has no account-level
	// runners, so each runner is registered on the repository of its job.
	User string `yaml:"user"`

	// Auth: either a token (classic/fine-grained PAT) or a GitHub App.
	Token     string `yaml:"token"`
	TokenFile string `yaml:"token_file"`

	AppID          string `yaml:"app_id"` // app id or client id
	InstallationID int64  `yaml:"installation_id"`
	PrivateKeyFile string `yaml:"private_key_file"`

	WebhookSecret     string `yaml:"webhook_secret"`
	WebhookSecretFile string `yaml:"webhook_secret_file"`

	// Optional: poll these repos ("owner/name") for queued jobs, for setups where
	// webhooks cannot reach the daemon. Also acts as a safety net for lost webhooks.
	PollRepos []string `yaml:"poll_repos"`
	// PollAllRepos polls every repository of the org/user (for a GitHub App:
	// every repository it is installed on). Costs ~2 API calls per repo per poll.
	PollAllRepos bool `yaml:"poll_all_repos"`
	// AllowPublicRepos lets jobs from public repositories use these runners
	// (anyone can open a pull request there). Off by default.
	AllowPublicRepos bool          `yaml:"allow_public_repos"`
	PollInterval     time.Duration `yaml:"poll_interval"`
}

// Polling reports whether any polling is configured.
func (g *GitHubConfig) Polling() bool { return len(g.PollRepos) > 0 || g.PollAllRepos }

type Profile struct {
	Name string `yaml:"name"`
	// Labels the runner registers with. A job is served by this profile when every
	// label in its runs-on is in this list (case-insensitive). Include "self-hosted".
	Labels        []string `yaml:"labels"`
	RunnerGroupID int64    `yaml:"runner_group_id"` // org scope only; default 1

	Node       string `yaml:"node"`        // node holding the template
	TargetNode string `yaml:"target_node"` // optional: clone onto another node
	Template   int    `yaml:"template"`    // VMID of the LXC template
	FullClone  bool   `yaml:"full_clone"`
	Storage    string `yaml:"storage"` // target storage (full clones only)
	Pool       string `yaml:"pool"`    // optional resource pool

	Cores    int    `yaml:"cores"`
	MemoryMB int    `yaml:"memory_mb"`
	SwapMB   *int   `yaml:"swap_mb"`
	DiskSize string `yaml:"disk_size"` // optional grow rootfs to this absolute size, e.g. "30G"
	Net0     string `yaml:"net0"`      // optional override of net0

	MaxRunners int `yaml:"max_runners"`

	// WorkFolder is where jobs check out code. Default /home/runner/work, the
	// same as GitHub-hosted runners (GITHUB_WORKSPACE=/home/runner/work/<repo>/<repo>).
	WorkFolder string `yaml:"work_folder"`
}

var (
	nameRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,19}$`)
	tagRe  = regexp.MustCompile(`^[a-z0-9_][a-z0-9_+.-]*$`)
	repoRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	sizeRe = regexp.MustCompile(`^[0-9]+[KMGT]$`)
)

func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	c := &Config{}
	dec := yaml.NewDecoder(strings.NewReader(os.ExpandEnv(string(raw))))
	dec.KnownFields(true)
	if err := dec.Decode(c); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if err := c.finish(); err != nil {
		return nil, err
	}
	return c, nil
}

func readSecret(val, file, what string) (string, error) {
	if val != "" && file != "" {
		return "", fmt.Errorf("%s: set only one of the value and the _file variant", what)
	}
	if file != "" {
		b, err := os.ReadFile(file)
		if err != nil {
			return "", fmt.Errorf("%s: %w", what, err)
		}
		return strings.TrimSpace(string(b)), nil
	}
	return val, nil
}

func (c *Config) finish() error {
	var errs []error
	bad := func(f string, a ...any) { errs = append(errs, fmt.Errorf(f, a...)) }

	def := func(d *time.Duration, v time.Duration) {
		if *d == 0 {
			*d = v
		}
	}
	if c.WebhookListen == "" {
		c.WebhookListen = ":8080"
	}
	if c.RunnerListen == "" {
		c.RunnerListen = ":8081"
	}
	if c.StatusListen == nil {
		s := "127.0.0.1:8082"
		c.StatusListen = &s
	}
	if c.NamePrefix == "" {
		c.NamePrefix = "ghr"
	}
	if c.Tag == "" {
		c.Tag = "gh-runner"
	}
	if c.MaxRunners == 0 {
		c.MaxRunners = 4
	}
	def(&c.BootTimeout, 5*time.Minute)
	def(&c.IdleTimeout, 15*time.Minute)
	def(&c.MaxLifetime, 6*time.Hour)
	def(&c.ReconcileInterval, 30*time.Second)
	def(&c.BacklogTTL, 24*time.Hour)
	def(&c.GitHub.PollInterval, 60*time.Second)
	switch c.StateFile {
	case "":
		c.StateFile = "/var/lib/pve-gh-runners/state.json"
	case "-":
		c.StateFile = ""
	}
	if c.VerifySourceIP == nil {
		t := true
		c.VerifySourceIP = &t
	}
	if c.GitHub.APIURL == "" {
		c.GitHub.APIURL = "https://api.github.com"
	}
	c.GitHub.APIURL = strings.TrimRight(c.GitHub.APIURL, "/")
	c.Proxmox.URL = strings.TrimRight(c.Proxmox.URL, "/")

	if !nameRe.MatchString(c.NamePrefix) {
		bad("name_prefix %q must match %s", c.NamePrefix, nameRe)
	}
	if !tagRe.MatchString(c.Tag) {
		bad("tag %q must match %s", c.Tag, tagRe)
	}
	if c.MaxRunners < 1 {
		bad("max_runners must be >= 1")
	}

	var err error
	if c.Proxmox.TokenSecret, err = readSecret(c.Proxmox.TokenSecret, c.Proxmox.TokenSecretFile, "proxmox.token_secret"); err != nil {
		errs = append(errs, err)
	}
	if c.GitHub.Token, err = readSecret(c.GitHub.Token, c.GitHub.TokenFile, "github.token"); err != nil {
		errs = append(errs, err)
	}
	if c.GitHub.WebhookSecret, err = readSecret(c.GitHub.WebhookSecret, c.GitHub.WebhookSecretFile, "github.webhook_secret"); err != nil {
		errs = append(errs, err)
	}

	if c.Proxmox.URL == "" || c.Proxmox.TokenID == "" || c.Proxmox.TokenSecret == "" {
		bad("proxmox.url, proxmox.token_id and proxmox.token_secret are required")
	}
	if !strings.Contains(c.Proxmox.TokenID, "!") {
		bad("proxmox.token_id must look like user@realm!tokenname")
	}
	if (c.Proxmox.VMIDMin == 0) != (c.Proxmox.VMIDMax == 0) || c.Proxmox.VMIDMin > c.Proxmox.VMIDMax || (c.Proxmox.VMIDMin != 0 && c.Proxmox.VMIDMin < 100) {
		bad("proxmox.vmid_min/vmid_max: set both, with 100 <= min <= max")
	}

	g := &c.GitHub
	n := 0
	for _, v := range []string{g.Org, g.Repo, g.User} {
		if v != "" {
			n++
		}
	}
	if n != 1 {
		bad("set exactly one of github.org, github.repo or github.user")
	}
	if g.PollAllRepos && g.Repo != "" {
		bad("github.poll_all_repos is for org or user mode; with repo mode use poll_repos")
	}
	if g.Repo != "" && !repoRe.MatchString(g.Repo) {
		bad("github.repo must be owner/name")
	}
	appAuth := g.AppID != "" || g.InstallationID != 0 || g.PrivateKeyFile != ""
	if appAuth && g.Token != "" {
		bad("github: use either token or app auth, not both")
	}
	if appAuth && (g.AppID == "" || g.InstallationID == 0 || g.PrivateKeyFile == "") {
		bad("github app auth needs app_id, installation_id and private_key_file")
	}
	if !appAuth && g.Token == "" {
		bad("github: token or app credentials are required")
	}
	if g.WebhookSecret == "" && !g.Polling() {
		bad("github: configure webhook_secret and/or poll_repos / poll_all_repos, otherwise no jobs will be seen")
	}
	for _, r := range g.PollRepos {
		if !repoRe.MatchString(r) {
			bad("github.poll_repos entry %q must be owner/name", r)
		}
	}

	if len(c.Profiles) == 0 {
		bad("at least one profile is required")
	}
	seen := map[string]bool{}
	for i := range c.Profiles {
		p := &c.Profiles[i]
		if !nameRe.MatchString(p.Name) {
			bad("profile %d: name %q must match %s", i, p.Name, nameRe)
		}
		if seen[p.Name] {
			bad("profile %q defined twice", p.Name)
		}
		seen[p.Name] = true
		if len(p.Labels) == 0 {
			bad("profile %q: labels required", p.Name)
		}
		hasSelfHosted := false
		for _, l := range p.Labels {
			if strings.EqualFold(l, "self-hosted") {
				hasSelfHosted = true
			}
		}
		if !hasSelfHosted {
			p.Labels = append([]string{"self-hosted"}, p.Labels...)
		}
		if p.Node == "" || p.Template < 100 {
			bad("profile %q: node and template (VMID) are required", p.Name)
		}
		if p.Storage != "" && !p.FullClone {
			bad("profile %q: storage is only valid with full_clone: true", p.Name)
		}
		if p.DiskSize != "" && !sizeRe.MatchString(p.DiskSize) {
			bad("profile %q: disk_size %q must look like 30G", p.Name, p.DiskSize)
		}
		if p.MaxRunners == 0 {
			p.MaxRunners = c.MaxRunners
		}
		if p.WorkFolder == "" {
			p.WorkFolder = "/home/runner/work"
		}
		if g.Org == "" && p.RunnerGroupID != 0 {
			bad("profile %q: runner_group_id is only valid with github.org", p.Name)
		}
		if g.Org != "" && p.RunnerGroupID == 0 {
			p.RunnerGroupID = 1
		}
	}
	return errors.Join(errs...)
}

// CloneNode is the node the clone ends up on.
func (p *Profile) CloneNode() string {
	if p.TargetNode != "" {
		return p.TargetNode
	}
	return p.Node
}

// Matches reports whether a job requesting jobLabels can run on this profile.
func (p *Profile) Matches(jobLabels []string) bool {
	if len(jobLabels) == 0 {
		return false
	}
	have := map[string]bool{}
	for _, l := range p.Labels {
		have[strings.ToLower(l)] = true
	}
	for _, l := range jobLabels {
		if !have[strings.ToLower(l)] {
			return false
		}
	}
	return true
}
