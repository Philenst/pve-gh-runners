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
