package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func load(t *testing.T, y string) (*Config, error) {
	p := filepath.Join(t.TempDir(), "c.yaml")
	os.WriteFile(p, []byte(y), 0o600)
	return Load(p)
}

const base = `
proxmox: {url: "https://pve:8006/", token_id: "a@pve!b", token_secret: s}
github: {org: acme, token: t, webhook_secret: w}
profiles:
  - {name: default, labels: [linux, X64], node: pve1, template: 9000}
`

func TestDefaultsAndMatching(t *testing.T) {
	c, err := load(t, base)
	if err != nil {
		t.Fatal(err)
	}
	p := c.Profiles[0]
	if p.Labels[0] != "self-hosted" || p.RunnerGroupID != 1 || p.MaxRunners != 4 || c.Proxmox.URL != "https://pve:8006" {
		t.Fatalf("defaults: %+v", p)
	}
	if !p.Matches([]string{"Self-Hosted", "x64"}) || p.Matches([]string{"self-hosted", "gpu"}) || p.Matches(nil) || p.Matches([]string{"ubuntu-latest"}) {
		t.Fatal("matching wrong")
	}
}

func TestValidation(t *testing.T) {
	bad := map[string]string{
		"unknown field":     base + "bogus: 1\n",
		"both org and repo": strings.Replace(base, "org: acme", "org: acme, repo: a/b", 1),
		"no events source":  strings.Replace(base, ", webhook_secret: w", "", 1),
		"storage w/ linked": strings.Replace(base, "template: 9000}", "template: 9000, storage: x}", 1),
		"bad range":         base + "proxmox_extra: 1\n",
	}
	for name, y := range bad {
		if _, err := load(t, y); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	if _, err := load(t, strings.Replace(base, `token_secret: s}`, `token_secret: s, vmid_min: 9100, vmid_max: 9000}`, 1)); err == nil {
		t.Error("inverted vmid range accepted")
	}
}

func TestUserMode(t *testing.T) {
	y := strings.Replace(base, "org: acme", "user: alice, poll_all_repos: true", 1)
	c, err := load(t, y)
	if err != nil {
		t.Fatal(err)
	}
	if c.Profiles[0].RunnerGroupID != 0 || !c.GitHub.Polling() {
		t.Fatalf("user mode: %+v", c.GitHub)
	}
	if _, err := load(t, strings.Replace(y, "template: 9000}", "template: 9000, runner_group_id: 2}", 1)); err == nil {
		t.Error("runner_group_id accepted in user mode")
	}
	if _, err := load(t, strings.Replace(base, "org: acme", "org: acme, user: alice", 1)); err == nil {
		t.Error("org and user together accepted")
	}
}

const multi = `
proxmox: {url: "https://pve:8006/", token_id: "a@pve!b", token_secret: s}
github:
  webhook_secret: shared
  accounts:
    - {org: acme, token: t1}
    - {user: alice, token: t2, poll_all_repos: true, webhook_secret: own}
profiles:
  - {name: default, labels: [linux], node: pve1, template: 9000, runner_group_id: 3}
`

func TestMultiAccount(t *testing.T) {
	c, err := load(t, multi)
	if err != nil {
		t.Fatal(err)
	}
	a := c.GitHub.Accounts
	if len(a) != 2 || a[0].Org != "acme" || a[1].User != "alice" {
		t.Fatalf("accounts: %+v", a)
	}
	if a[0].WebhookSecret != "shared" || a[1].WebhookSecret != "own" {
		t.Fatalf("webhook secrets: %q %q", a[0].WebhookSecret, a[1].WebhookSecret)
	}
	if a[0].APIURL != "https://api.github.com" || a[1].APIURL != "https://api.github.com" {
		t.Fatalf("api urls: %q %q", a[0].APIURL, a[1].APIURL)
	}
	if !c.GitHub.Polling() || a[0].Polling() || c.Profiles[0].RunnerGroupID != 3 {
		t.Fatal("polling or runner group wrong")
	}
	if c.GitHub.Org != "" || c.GitHub.WebhookSecret != "" {
		t.Fatal("inline account not cleared")
	}

	bad := map[string]string{
		"inline org next to accounts":   strings.Replace(multi, "webhook_secret: shared", "org: acme", 1),
		"inline token next to accounts": strings.Replace(multi, "webhook_secret: shared", "token: x", 1),
		"same org twice":                strings.Replace(multi, "{user: alice,", "{org: ACME,", 1),
		"user and org with one name":    strings.Replace(multi, "{user: alice,", "{user: acme,", 1),
		"repo inside an org account":    strings.Replace(multi, "{user: alice, token: t2, poll_all_repos: true,", "{repo: acme/app, token: t2,", 1),
		"account without credentials":   strings.Replace(multi, "{org: acme, token: t1}", "{org: acme}", 1),
		"account with two kinds":        strings.Replace(multi, "{org: acme, token: t1}", "{org: acme, user: bob, token: t1}", 1),
		"poll repo of another owner":    strings.Replace(multi, "poll_all_repos: true", "poll_repos: [bob/x]", 1),
		"no events for an account":      strings.Replace(multi, "  webhook_secret: shared\n", "", 1),
	}
	for name, y := range bad {
		if _, err := load(t, y); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	// runner_group_id needs an org account somewhere.
	if _, err := load(t, strings.Replace(multi, "{org: acme, token: t1}", "{repo: bob/x, token: t1}", 1)); err == nil {
		t.Error("runner_group_id accepted without an org account")
	}
	// Two repo accounts of one owner are fine.
	y := strings.Replace(multi, "{org: acme, token: t1}", "{repo: bob/x, token: t1}\n    - {repo: bob/y, token: t3}", 1)
	if _, err := load(t, strings.Replace(y, ", runner_group_id: 3", "", 1)); err != nil {
		t.Errorf("two repo accounts: %v", err)
	}
}

func TestSingleAccountBecomesAccountsList(t *testing.T) {
	c, err := load(t, strings.Replace(base, "org: acme,", "org: acme, poll_repos: [acme/app], api_url: 'https://ghe.example/api/v3/',", 1))
	if err != nil {
		t.Fatal(err)
	}
	a := c.GitHub.Accounts
	if len(a) != 1 || a[0].Org != "acme" || a[0].Token != "t" || a[0].WebhookSecret != "w" || a[0].APIURL != "https://ghe.example/api/v3" || len(a[0].PollRepos) != 1 {
		t.Fatalf("accounts: %+v", a)
	}
	if _, err := load(t, strings.Replace(base, "org: acme,", "org: acme, poll_repos: [other/app],", 1)); err == nil {
		t.Error("poll_repos entry of another owner accepted")
	}
}

func TestRunnerGroupPerOrgAccount(t *testing.T) {
	two := strings.Replace(multi, "{user: alice, token: t2, poll_all_repos: true, webhook_secret: own}", "{org: other, token: t2, runner_group_id: 4}", 1)
	if _, err := load(t, two); err == nil {
		t.Error("profile runner_group_id accepted with two org accounts")
	}
	c, err := load(t, strings.Replace(two, ", runner_group_id: 3}", "}", 1))
	if err != nil {
		t.Fatal(err)
	}
	if c.GitHub.Accounts[1].RunnerGroupID != 4 || c.Profiles[0].RunnerGroupID != 1 {
		t.Fatalf("groups: account %d, profile %d", c.GitHub.Accounts[1].RunnerGroupID, c.Profiles[0].RunnerGroupID)
	}
	if _, err := load(t, strings.Replace(multi, "poll_all_repos: true,", "poll_all_repos: true, runner_group_id: 2,", 1)); err == nil {
		t.Error("runner_group_id accepted on a user account")
	}
}
