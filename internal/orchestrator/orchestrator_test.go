package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ephemeralrunners/pve-gh-runners/internal/config"
	"github.com/ephemeralrunners/pve-gh-runners/internal/github"
	"github.com/ephemeralrunners/pve-gh-runners/internal/proxmox"
)

// ---- fake Proxmox ----

type fakeGuest struct {
	VMID     int
	Node     string
	Name     string
	Status   string
	Template int
	Config   map[string]string
}

type fakePVE struct {
	mu        sync.Mutex
	guests    map[int]*fakeGuest
	clones    int
	failClone bool
	collide   map[int]bool   // clone into these VMIDs races with a foreign guest
	stale     map[int]string // /cluster/resources reports this status instead of the live one
	ip        string
}

func newFakePVE() *fakePVE {
	return &fakePVE{guests: map[int]*fakeGuest{
		9000: {VMID: 9000, Node: "pve1", Name: "ghr-template", Status: "stopped", Template: 1, Config: map[string]string{}},
	}, ip: "127.0.0.1", collide: map[int]bool{}, stale: map[int]string{}}
}

func (f *fakePVE) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_ = r.ParseForm()
	p := strings.TrimPrefix(r.URL.Path, "/api2/json")
	parts := strings.Split(strings.Trim(p, "/"), "/")
	ok := func(v any) { json.NewEncoder(w).Encode(map[string]any{"data": v}) }
	fail := func(code int, msg string) {
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(map[string]any{"data": nil, "message": msg})
	}
	if !strings.HasPrefix(r.Header.Get("Authorization"), "PVEAPIToken=") {
		fail(401, "no auth")
		return
	}
	switch {
	case p == "/cluster/resources":
		var out []map[string]any
		for _, g := range f.guests {
			st := g.Status
			if s, ok := f.stale[g.VMID]; ok {
				st = s
			}
			out = append(out, map[string]any{"vmid": g.VMID, "name": g.Name, "node": g.Node, "type": "lxc",
				"status": st, "template": g.Template, "tags": g.Config["tags"], "uptime": 5})
		}
		ok(out)
	case p == "/cluster/nextid":
		id := 100
		for f.guests[id] != nil {
			id++
		}
		ok(strconv.Itoa(id))
	case strings.HasPrefix(p, "/nodes/") && len(parts) >= 3 && parts[2] == "tasks":
		ok(map[string]any{"status": "stopped", "exitstatus": "OK"})
	case strings.HasPrefix(p, "/nodes/") && len(parts) >= 4 && parts[2] == "lxc":
		node := parts[1]
		vmid, _ := strconv.Atoi(parts[3])
		g := f.guests[vmid]
		rest := strings.Join(parts[4:], "/")
		upid := fmt.Sprintf("UPID:%s:0000:0000:0000:task:%d:root@pam:", node, vmid)
		if g == nil {
			fail(500, fmt.Sprintf("Configuration file 'nodes/%s/lxc/%d.conf' does not exist", node, vmid))
			return
		}
		switch {
		case rest == "clone" && r.Method == "POST":
			if f.failClone {
				fail(500, "clone failed")
				return
			}
			newid, _ := strconv.Atoi(r.Form.Get("newid"))
			if f.collide[newid] {
				delete(f.collide, newid)
				f.guests[newid] = &fakeGuest{VMID: newid, Node: node, Name: "someones-db", Status: "running", Config: map[string]string{}}
			}
			if f.guests[newid] != nil {
				fail(500, fmt.Sprintf("CT %d already exists", newid))
				return
			}
			f.clones++
			f.guests[newid] = &fakeGuest{VMID: newid, Node: node, Name: r.Form.Get("hostname"), Status: "stopped",
				Config: map[string]string{"description": r.Form.Get("description")}}
			ok(upid)
		case rest == "config" && r.Method == "PUT":
			for k := range r.Form {
				g.Config[k] = r.Form.Get(k)
			}
			ok(nil)
		case rest == "config" && r.Method == "GET":
			ok(g.Config)
		case rest == "status/start":
			g.Status = "running"
			ok(upid)
		case rest == "status/stop":
			g.Status = "stopped"
			ok(upid)
		case rest == "status/current":
			ok(map[string]any{"status": g.Status, "name": g.Name, "template": g.Template})
		case rest == "interfaces":
			ok([]map[string]any{{"name": "lo", "inet": "127.0.0.1/8"}, {"name": "eth0", "inet": f.ip + "/24"}})
		case rest == "" && r.Method == "DELETE":
			if g.Status != "stopped" {
				fail(500, "CT is running")
				return
			}
			delete(f.guests, vmid)
			ok(upid)
		default:
			fail(501, "not implemented: "+r.Method+" "+p)
		}
	default:
		fail(501, "not implemented: "+r.Method+" "+p)
	}
}

func (f *fakePVE) setStatus(vmid int, s string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.guests[vmid].Status = s
}

func (f *fakePVE) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.guests) - 1
}

// ---- fake GitHub ----

type fakeGH struct {
	mu      sync.Mutex
	runners map[int64]*github.Runner
	nextID  int64
	public  map[string]bool // repos reported as public by GET /repos/{o}/{r}
	labels  [][]string
	paths   []string          // "METHOD path" of every runner-related request
	tokens  map[string]string // "METHOD path" -> bearer token of the last such request
	groups  []int64           // runner_group_id of each generate-jitconfig request
}

func (f *fakeGH) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := r.URL.Path
	if strings.Contains(p, "/actions/") {
		f.paths = append(f.paths, r.Method+" "+p)
		if f.tokens == nil {
			f.tokens = map[string]string{}
		}
		f.tokens[r.Method+" "+p] = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	}
	switch {
	case r.Method == "GET" && strings.Count(p, "/") == 3 && strings.HasPrefix(p, "/repos/"):
		json.NewEncoder(w).Encode(map[string]any{"private": !f.public[strings.TrimPrefix(p, "/repos/")]})
	case r.Method == "POST" && strings.HasSuffix(p, "/actions/runners/generate-jitconfig"):
		var in struct {
			Name   string   `json:"name"`
			Labels []string `json:"labels"`
			Group  int64    `json:"runner_group_id"`
		}
		body, _ := io.ReadAll(r.Body)
		json.Unmarshal(body, &in)
		f.nextID++
		f.labels = append(f.labels, in.Labels)
		f.groups = append(f.groups, in.Group)
		rn := &github.Runner{ID: f.nextID, Name: in.Name, Status: "offline"}
		f.runners[rn.ID] = rn
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(map[string]any{"runner": rn, "encoded_jit_config": "JIT-" + in.Name})
	case r.Method == "GET" && strings.HasSuffix(p, "/actions/runs"):
		json.NewEncoder(w).Encode(map[string]any{"total_count": 0, "workflow_runs": []any{}})
	case r.Method == "GET" && strings.HasSuffix(p, "/actions/runners"):
		var list []*github.Runner
		for _, rn := range f.runners {
			list = append(list, rn)
		}
		json.NewEncoder(w).Encode(map[string]any{"total_count": len(list), "runners": list})
	case strings.Contains(p, "/actions/runners/"):
		id, _ := strconv.ParseInt(p[strings.LastIndex(p, "/")+1:], 10, 64)
		rn := f.runners[id]
		if rn == nil {
			w.WriteHeader(404)
			io.WriteString(w, `{"message":"Not Found"}`)
			return
		}
		if r.Method == "DELETE" {
			if rn.Busy {
				w.WriteHeader(422)
				io.WriteString(w, `{"message":"busy"}`)
				return
			}
			delete(f.runners, id)
			w.WriteHeader(204)
			return
		}
		json.NewEncoder(w).Encode(rn)
	default:
		w.WriteHeader(404)
		io.WriteString(w, `{"message":"Not Found"}`)
	}
}

func (f *fakeGH) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.runners)
}

// ---- harness ----

type harness struct {
	o   *Orchestrator
	pve *fakePVE
	gh  *fakeGH
	jit *httptest.Server
	cfg *config.Config
	ghc []*github.Client
}

func newHarness(t *testing.T, mutate func(*config.Config)) *harness {
	t.Helper()
	return newHarnessGitHub(t, `{api_url: %q, org: acme, token: x, webhook_secret: hook}`, mutate)
}

// newHarnessGitHub uses ghYAML (with one %q for the fake GitHub URL) as the
// github: section.
func newHarnessGitHub(t *testing.T, ghYAML string, mutate func(*config.Config)) *harness {
	t.Helper()
	fp := newFakePVE()
	fg := &fakeGH{runners: map[int64]*github.Runner{}}
	ps := httptest.NewServer(fp)
	gs := httptest.NewServer(fg)
	t.Cleanup(ps.Close)
	t.Cleanup(gs.Close)

	dir := t.TempDir()
	yaml := fmt.Sprintf(`
proxmox: {url: %q, token_id: "u@pve!t", token_secret: s}
github: %s
max_runners: 2
boot_timeout: 2s
idle_timeout: 2s
profiles:
  - {name: default, labels: [linux, x64], node: pve1, template: 9000}
`, ps.URL, fmt.Sprintf(ghYAML, gs.URL))
	path := filepath.Join(dir, "c.yaml")
	os.WriteFile(path, []byte(yaml), 0o600)
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg.StateFile = ""
	if mutate != nil {
		mutate(cfg)
	}
	pc, _ := proxmox.New(proxmox.Options{URL: ps.URL, TokenID: "u@pve!t", TokenSecret: "s"})
	var gc []*github.Client
	for _, a := range cfg.GitHub.Accounts {
		c, _ := github.New(github.Options{APIURL: gs.URL, Org: a.Org, Repo: a.Repo, User: a.User, Token: a.Token})
		gc = append(gc, c)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if testing.Verbose() {
		log = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	o := New(cfg, pc, gc, log)
	o.startGrace = 0 // the fake PVE has no stats lag
	js := httptest.NewServer(o.RunnerHandler())
	t.Cleanup(js.Close)
	return &harness{o: o, pve: fp, gh: fg, jit: js, cfg: cfg, ghc: gc}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func (h *harness) instances() []Instance { return h.o.Status().Instances }

func (h *harness) fetch(t *testing.T, host string) (int, string) {
	resp, err := http.Get(h.jit.URL + "/jit/" + host)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// ---- tests ----

func TestFullLifecycle(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()

	h.o.JobQueued(github.Job{ID: 1, Labels: []string{"self-hosted", "Linux", "X64"}}, "acme/app")
	h.o.JobQueued(github.Job{ID: 1, Labels: []string{"self-hosted", "linux", "x64"}}, "acme/app") // duplicate
	h.o.JobQueued(github.Job{ID: 2, Labels: []string{"self-hosted", "gpu"}}, "acme/app")          // no profile
	h.o.schedule(ctx)
	eventually(t, "container booting", func() bool {
		in := h.instances()
		return len(in) == 1 && in[0].State == StateBooting
	})
	if h.pve.count() != 1 || h.gh.count() != 1 {
		t.Fatalf("want 1 container and 1 runner, got %d/%d", h.pve.count(), h.gh.count())
	}
	in := h.instances()[0]
	g := h.pve.guests[in.VMID]
	if !strings.Contains(g.Config["tags"], "gh-runner") || !strings.Contains(g.Config["description"], "runner_id=1") {
		t.Fatalf("container config not set: %v", g.Config)
	}
	if got := h.gh.labels[0]; strings.Join(got, ",") != "self-hosted,linux,x64" {
		t.Fatalf("jit labels = %v", got)
	}

	if code, _ := h.fetch(t, "ghr-1-000000000000000000000000"); code != 410 {
		t.Fatalf("unknown host: got %d", code)
	}
	code, body := h.fetch(t, in.Hostname)
	if code != 200 || body != "JIT-"+in.RunnerName {
		t.Fatalf("fetch: %d %q", code, body)
	}
	// The same address may fetch again shortly after (lost response) ...
	if code, body2 := h.fetch(t, in.Hostname); code != 200 || body2 != body {
		t.Fatalf("re-fetch within grace: %d", code)
	}
	// ... but not after the grace period.
	h.o.mu.Lock()
	h.o.refetchGrace = 0
	h.o.expireJITLocked()
	h.o.mu.Unlock()
	if code, _ := h.fetch(t, in.Hostname); code != 410 {
		t.Fatalf("fetch after grace must fail, got %d", code)
	}
	if h.instances()[0].State != StateRunning {
		t.Fatal("not running after fetch")
	}

	// Job runs, container powers off -> reconcile destroys it.
	h.o.JobStarted(github.Job{ID: 1, RunnerName: in.RunnerName}, "acme/app")
	h.pve.setStatus(in.VMID, "stopped")
	h.o.reconcileOnce(ctx)
	if h.pve.count() != 0 || len(h.instances()) != 0 {
		t.Fatalf("container not destroyed: pve=%d inst=%d", h.pve.count(), len(h.instances()))
	}
	if h.gh.count() != 0 {
		t.Fatalf("runner not deregistered")
	}
}

func TestCapacityAndBacklog(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	for i := int64(1); i <= 5; i++ {
		h.o.JobQueued(github.Job{ID: i, Labels: []string{"self-hosted"}}, "acme/app")
	}
	h.o.schedule(ctx)
	h.o.schedule(ctx) // must not over-provision while the first two are in flight
	eventually(t, "2 booting", func() bool {
		n := 0
		for _, in := range h.instances() {
			if in.State == StateBooting {
				n++
			}
		}
		return n == 2
	})
	if h.pve.count() != 2 || len(h.o.Status().Backlog) != 3 {
		t.Fatalf("want 2 containers + 3 backlog, got %d + %d", h.pve.count(), len(h.o.Status().Backlog))
	}
	// Job 3 gets picked up elsewhere -> leaves backlog.
	h.o.JobStarted(github.Job{ID: 3, RunnerName: "someone-else"}, "acme/app")
	if len(h.o.Status().Backlog) != 2 {
		t.Fatal("started job not removed from backlog")
	}
	// Free a slot: one runner fetches its config, runs a job and powers off.
	first := h.instances()[0]
	if code, _ := h.fetch(t, first.Hostname); code != 200 {
		t.Fatal("fetch failed")
	}
	h.o.JobStarted(github.Job{ID: first.JobID, RunnerName: first.RunnerName}, "acme/app")
	h.pve.setStatus(first.VMID, "stopped")
	h.o.reconcileOnce(ctx)
	h.o.schedule(ctx)
	eventually(t, "replacement", func() bool { return h.pve.count() == 2 && len(h.o.Status().Backlog) == 1 })
}

func TestBootTimeoutRequeues(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	h.o.JobQueued(github.Job{ID: 7, Labels: []string{"linux"}}, "acme/app")
	h.o.schedule(ctx)
	eventually(t, "booting", func() bool { in := h.instances(); return len(in) == 1 && in[0].State == StateBooting })
	h.o.mu.Lock()
	for _, in := range h.o.instances {
		in.Created = time.Now().Add(-time.Minute)
	}
	h.o.mu.Unlock()
	h.o.reconcileOnce(ctx)
	if h.pve.count() != 0 || h.gh.count() != 0 {
		t.Fatal("stuck container not cleaned up")
	}
	bl := h.o.Status().Backlog
	if len(bl) != 1 || bl[0].ID != 7 || bl[0].Attempts != 1 {
		t.Fatalf("job not requeued: %+v", bl)
	}
}

func TestProvisionFailureCleansUp(t *testing.T) {
	h := newHarness(t, nil)
	h.pve.failClone = true
	h.o.JobQueued(github.Job{ID: 9, Labels: []string{"linux"}}, "acme/app")
	h.o.schedule(context.Background())
	eventually(t, "cleanup", func() bool {
		return len(h.instances()) == 0 && h.gh.count() == 0 && len(h.o.Status().Backlog) == 1
	})
	h.o.mu.Lock()
	defer h.o.mu.Unlock()
	if len(h.o.pending) != 0 {
		t.Fatal("pending leaked")
	}
}

func TestIdleRunnerRemoved(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	h.o.JobQueued(github.Job{ID: 1, Labels: []string{"linux"}}, "acme/app")
	h.o.schedule(ctx)
	eventually(t, "booting", func() bool { in := h.instances(); return len(in) == 1 && in[0].State == StateBooting })
	in := h.instances()[0]
	h.fetch(t, in.Hostname)

	// Busy runners are kept.
	h.gh.mu.Lock()
	h.gh.runners[in.RunnerID].Busy = true
	h.gh.mu.Unlock()
	h.o.mu.Lock()
	h.o.instances[in.VMID].Fetched = time.Now().Add(-time.Hour)
	h.o.mu.Unlock()
	h.o.reconcileOnce(ctx)
	if h.pve.count() != 1 {
		t.Fatal("busy runner destroyed")
	}

	// Idle ones are not.
	h.gh.mu.Lock()
	h.gh.runners[in.RunnerID].Busy = false
	h.gh.mu.Unlock()
	h.o.mu.Lock()
	h.o.instances[in.VMID].Busy = false
	h.o.mu.Unlock()
	h.o.reconcileOnce(ctx)
	if h.pve.count() != 0 || h.gh.count() != 0 {
		t.Fatalf("idle runner not removed: pve=%d gh=%d", h.pve.count(), h.gh.count())
	}
}

func TestAdoptAfterRestartAndOrphanSweep(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	h.o.JobQueued(github.Job{ID: 1, Labels: []string{"linux"}}, "acme/app")
	h.o.schedule(ctx)
	eventually(t, "booting", func() bool { in := h.instances(); return len(in) == 1 && in[0].State == StateBooting })
	old := h.instances()[0]

	// An orphaned offline runner that looks like ours, and an unrelated one.
	h.gh.mu.Lock()
	h.gh.runners[100] = &github.Runner{ID: 100, Name: "ghr-555-abcdef", Status: "offline"}
	h.gh.runners[101] = &github.Runner{ID: 101, Name: "build-box", Status: "offline"}
	h.gh.runners[102] = &github.Runner{ID: 102, Name: "ghr-556-abcdef", Status: "offline"} // looks like ours, isn't
	h.gh.mu.Unlock()
	h.o.mu.Lock()
	h.o.registerLocked("orgs/acme", 100, time.Now().Add(-time.Hour))
	h.o.mu.Unlock()
	h.o.saveState() // no-op without a state file; registered IDs carried over below

	// "Restart": a fresh orchestrator against the same backends.
	pc, _ := proxmox.New(proxmox.Options{URL: h.o.cfg.Proxmox.URL, TokenID: "u@pve!t", TokenSecret: "s"})
	o2 := New(h.cfg, pc, h.ghc, h.o.log)
	o2.startGrace = 0
	o2.registerLocked("orgs/acme", 100, time.Now().Add(-time.Hour))
	o2.reconcileOnce(ctx)
	st := o2.Status()
	if len(st.Instances) != 1 || !st.Instances[0].Adopted || st.Instances[0].RunnerID != old.RunnerID || st.Instances[0].Profile != "default" {
		t.Fatalf("not adopted correctly: %+v", st.Instances)
	}
	h.gh.mu.Lock()
	_, orphan := h.gh.runners[100]
	_, other := h.gh.runners[101]
	_, mine := h.gh.runners[old.RunnerID]
	_, lookalike := h.gh.runners[102]
	h.gh.mu.Unlock()
	if orphan || !other || !mine || !lookalike {
		t.Fatalf("sweep wrong: orphan=%v other=%v mine=%v lookalike=%v", orphan, other, mine, lookalike)
	}
}

func TestSourceIPVerification(t *testing.T) {
	h := newHarness(t, nil)
	h.pve.ip = "10.9.9.9"
	h.o.JobQueued(github.Job{ID: 1, Labels: []string{"linux"}}, "acme/app")
	h.o.schedule(context.Background())
	eventually(t, "booting", func() bool { in := h.instances(); return len(in) == 1 && in[0].State == StateBooting })
	host := h.instances()[0].Hostname
	if code, _ := h.fetch(t, host); code != 403 {
		t.Fatalf("want 403 from wrong IP, got %d", code)
	}
	h.pve.mu.Lock()
	h.pve.ip = "127.0.0.1"
	h.pve.mu.Unlock()
	if code, _ := h.fetch(t, host); code != 200 {
		t.Fatalf("want 200 after 403 (not consumed), got %d", code)
	}
}

func TestWebhook(t *testing.T) {
	h := newHarness(t, nil)
	srv := httptest.NewServer(h.o.WebhookHandler())
	defer srv.Close()
	body := `{"action":"queued","workflow_job":{"id":42,"labels":["self-hosted","linux"]},"repository":{"full_name":"acme/app","private":true,"owner":{"login":"ACME"}}}`
	send := func(sig string) int {
		req, _ := http.NewRequest("POST", srv.URL+"/webhook", strings.NewReader(body))
		req.Header.Set("X-GitHub-Event", "workflow_job")
		req.Header.Set("X-Hub-Signature-256", sig)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if send("sha256=00") != 401 {
		t.Fatal("bad signature accepted")
	}
	if send(sign("hook", body)) != 202 {
		t.Fatal("good signature rejected")
	}
	if bl := h.o.Status().Backlog; len(bl) != 1 || bl[0].ID != 42 {
		t.Fatalf("backlog = %+v", bl)
	}
	// Events for other orgs (e.g. other installations of the same App) are ignored.
	body = `{"action":"queued","workflow_job":{"id":43,"labels":["self-hosted","linux"]},"repository":{"full_name":"evil/app","owner":{"login":"evil"}}}`
	if send(sign("hook", body)) != 202 || len(h.o.Status().Backlog) != 1 {
		t.Fatal("foreign org event accepted")
	}
}

func TestVMIDCollisionNeverTouchesForeignGuest(t *testing.T) {
	h := newHarness(t, nil)
	h.pve.collide[100] = true
	h.o.JobQueued(github.Job{ID: 1, Labels: []string{"linux"}}, "acme/app")
	h.o.schedule(context.Background())
	eventually(t, "booting", func() bool { in := h.instances(); return len(in) == 1 && in[0].State == StateBooting })
	in := h.instances()[0]
	if in.VMID == 100 {
		t.Fatal("used the colliding VMID")
	}
	h.pve.mu.Lock()
	foreign := h.pve.guests[100]
	h.pve.mu.Unlock()
	if foreign == nil || foreign.Name != "someones-db" || foreign.Status != "running" {
		t.Fatalf("foreign guest was touched: %+v", foreign)
	}
}

func TestDestroyRefusesRenamedGuest(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	h.o.JobQueued(github.Job{ID: 1, Labels: []string{"linux"}}, "acme/app")
	h.o.schedule(ctx)
	eventually(t, "booting", func() bool { in := h.instances(); return len(in) == 1 && in[0].State == StateBooting })
	vmid := h.instances()[0].VMID
	// Someone replaced our container with their own at the same VMID.
	h.pve.mu.Lock()
	h.pve.guests[vmid] = &fakeGuest{VMID: vmid, Node: "pve1", Name: "prod-web", Status: "running", Config: map[string]string{}}
	h.pve.mu.Unlock()
	h.o.reconcileOnce(ctx)
	h.pve.mu.Lock()
	g := h.pve.guests[vmid]
	h.pve.mu.Unlock()
	if g == nil || g.Status != "running" {
		t.Fatal("destroyed a guest that is not ours")
	}
	if len(h.instances()) != 0 {
		t.Fatal("instance not forgotten")
	}
}

func TestRunnerTakesOtherJobRequeuesOriginal(t *testing.T) {
	h := newHarness(t, func(c *config.Config) { c.MaxRunners = 1; c.Profiles[0].MaxRunners = 1 })
	ctx := context.Background()
	h.o.JobQueued(github.Job{ID: 1, Labels: []string{"linux"}}, "acme/app")
	h.o.schedule(ctx)
	eventually(t, "booting", func() bool { in := h.instances(); return len(in) == 1 && in[0].State == StateBooting })
	h.o.JobQueued(github.Job{ID: 2, Labels: []string{"linux"}}, "acme/app") // waits: capacity 1
	in := h.instances()[0]
	// GitHub gives our runner job 2 instead of job 1.
	h.o.JobStarted(github.Job{ID: 2, RunnerName: in.RunnerName}, "acme/app")
	bl := h.o.Status().Backlog
	if len(bl) != 1 || bl[0].ID != 1 {
		t.Fatalf("job 1 should be back in the backlog, got %+v", bl)
	}
}

func TestRestartFromStateFile(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	h := newHarness(t, func(c *config.Config) { c.StateFile = statePath })
	ctx := context.Background()
	h.o.JobQueued(github.Job{ID: 1, Labels: []string{"linux"}}, "acme/app")
	h.o.schedule(ctx)
	eventually(t, "booting", func() bool { in := h.instances(); return len(in) == 1 && in[0].State == StateBooting })
	h.o.JobQueued(github.Job{ID: 2, Labels: []string{"gpu"}}, "acme/app") // ignored
	h.o.mu.Lock()
	h.o.backlog[keyOf("acme/app", 3)] = &backlogJob{ID: 3, Repo: "acme/app", Profile: "default", Added: time.Now(), NotBefore: time.Now().Add(time.Hour)}
	h.o.mu.Unlock()
	host := h.instances()[0].Hostname
	h.o.saveState()
	if fi, err := os.Stat(statePath); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("state file: %v %v", fi, err)
	}

	pc, _ := proxmox.New(proxmox.Options{URL: h.cfg.Proxmox.URL, TokenID: "u@pve!t", TokenSecret: "s"})
	o2 := New(h.cfg, pc, h.ghc, h.o.log)
	o2.startGrace = 0
	o2.loadState()
	o2.reconcileOnce(ctx)
	if bl := o2.Status().Backlog; len(bl) != 1 || bl[0].ID != 3 {
		t.Fatalf("backlog not restored: %+v", bl)
	}
	js := httptest.NewServer(o2.RunnerHandler())
	defer js.Close()
	resp, err := http.Get(js.URL + "/jit/" + host)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.HasPrefix(string(b), "JIT-") {
		t.Fatalf("JIT not served after restart: %d %s", resp.StatusCode, b)
	}
}

func TestStatusDoesNotLeakHostname(t *testing.T) {
	h := newHarness(t, nil)
	h.o.JobQueued(github.Job{ID: 1, Labels: []string{"linux"}}, "acme/app")
	h.o.schedule(context.Background())
	eventually(t, "booting", func() bool { in := h.instances(); return len(in) == 1 && in[0].State == StateBooting })
	resp, err := http.Get(h.jit.URL + "/status")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(b), h.instances()[0].Hostname) || strings.Contains(string(b), "JIT-") {
		t.Fatalf("status leaks secrets: %s", b)
	}
}

func TestStoppedBeforeFetchRequeues(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	h.o.JobQueued(github.Job{ID: 5, Labels: []string{"linux"}}, "acme/app")
	h.o.schedule(ctx)
	eventually(t, "booting", func() bool { in := h.instances(); return len(in) == 1 && in[0].State == StateBooting })
	h.pve.setStatus(h.instances()[0].VMID, "stopped")
	h.o.reconcileOnce(ctx)
	if bl := h.o.Status().Backlog; len(bl) != 1 || bl[0].ID != 5 {
		t.Fatalf("want job 5 requeued, got %+v", bl)
	}
}

func bootOne(t *testing.T, h *harness, job int64) Instance {
	t.Helper()
	h.o.JobQueued(github.Job{ID: job, Labels: []string{"linux"}}, "acme/app")
	h.o.schedule(context.Background())
	var out Instance
	eventually(t, "booting", func() bool {
		for _, in := range h.instances() {
			if in.JobID == job && in.State == StateBooting {
				out = in
				return true
			}
		}
		return false
	})
	return out
}

func TestStaleClusterStatusDoesNotKill(t *testing.T) {
	h := newHarness(t, nil)
	in := bootOne(t, h, 1)
	h.pve.mu.Lock()
	h.pve.stale[in.VMID] = "stopped" // pvestatd has not caught up with the start
	h.pve.mu.Unlock()
	h.o.reconcileOnce(context.Background())
	if h.pve.count() != 1 || len(h.instances()) != 1 {
		t.Fatal("running container destroyed on stale cluster status")
	}
}

func TestRunnerExitedWithoutJobRequeues(t *testing.T) {
	h := newHarness(t, nil)
	in := bootOne(t, h, 8)
	h.fetch(t, in.Hostname)
	h.pve.setStatus(in.VMID, "stopped") // runner crashed before taking job 8
	h.o.reconcileOnce(context.Background())
	bl := h.o.Status().Backlog
	if len(bl) != 1 || bl[0].ID != 8 || bl[0].Attempts != 0 {
		t.Fatalf("job 8 should be requeued without counting an attempt: %+v", bl)
	}
}

func TestRunnersSwappingJobsDoNotRequeue(t *testing.T) {
	h := newHarness(t, nil)
	a := bootOne(t, h, 1)
	b := bootOne(t, h, 2)
	h.o.JobStarted(github.Job{ID: 2, RunnerName: a.RunnerName}, "acme/app")
	if len(h.o.Status().Backlog) != 0 {
		t.Fatal("swap caused a requeue")
	}
	h.o.JobStarted(github.Job{ID: 1, RunnerName: b.RunnerName}, "acme/app")
	if len(h.o.Status().Backlog) != 0 {
		t.Fatal("swap caused a requeue")
	}
	if total, _ := h.o.countsLocked(); total != 2 {
		t.Fatalf("extra runner provisioned: %d", total)
	}
}

func TestPollDropsJobsNoLongerQueued(t *testing.T) {
	h := newHarness(t, func(c *config.Config) { c.GitHub.Accounts[0].PollRepos = []string{"acme/app"} })
	h.o.mu.Lock()
	h.o.backlog[keyOf("acme/app", 9)] = &backlogJob{ID: 9, Repo: "acme/app", Profile: "default", Added: time.Now().Add(-time.Minute)}
	h.o.backlog[keyOf("acme/other", 10)] = &backlogJob{ID: 10, Repo: "acme/other", Profile: "default", Added: time.Now().Add(-time.Minute)}
	h.o.mu.Unlock()
	h.o.pollOnce(context.Background())
	bl := h.o.Status().Backlog
	if len(bl) != 1 || bl[0].ID != 10 {
		t.Fatalf("want only the unpolled repo's job left, got %+v", bl)
	}
}

func TestQueuedAgainAfterRunnerLost(t *testing.T) {
	h := newHarness(t, nil)
	in := bootOne(t, h, 4)
	// Container vanished (e.g. destroyed by hand) and its teardown ran.
	h.o.mu.Lock()
	inst := h.o.instances[in.VMID]
	h.o.mu.Unlock()
	h.o.destroy(context.Background(), inst, "test")
	h.o.mu.Lock()
	h.o.spawned[keyOf("acme/app", 4)] = &backlogJob{ID: 4, Repo: "acme/app", Profile: "default", Added: time.Now(), SpawnedAt: time.Now().Add(-time.Hour)}
	h.o.mu.Unlock()
	h.o.JobQueued(github.Job{ID: 4, Labels: []string{"linux"}}, "acme/app") // poll says still queued
	if bl := h.o.Status().Backlog; len(bl) != 1 || bl[0].ID != 4 {
		t.Fatalf("job not queued again: %+v", bl)
	}
}

func userMode(c *config.Config) {
	c.GitHub.Accounts[0].Org, c.GitHub.Accounts[0].User = "", "alice"
	c.Profiles[0].RunnerGroupID = 0
}

func (f *fakeGH) sawPath(want string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.paths {
		if p == want {
			return true
		}
	}
	return false
}

func TestUserModeRegistersOnEachJobsRepo(t *testing.T) {
	h := newHarness(t, userMode)
	ctx := context.Background()
	h.o.JobQueued(github.Job{ID: 1, Labels: []string{"linux"}}, "alice/api")
	h.o.JobQueued(github.Job{ID: 2, Labels: []string{"linux"}}, "alice/web")
	h.o.schedule(ctx)
	eventually(t, "2 booting", func() bool {
		in := h.instances()
		return len(in) == 2 && in[0].State == StateBooting && in[1].State == StateBooting
	})
	if !h.gh.sawPath("POST /repos/alice/api/actions/runners/generate-jitconfig") ||
		!h.gh.sawPath("POST /repos/alice/web/actions/runners/generate-jitconfig") {
		t.Fatalf("runners not registered per repo: %v", h.gh.paths)
	}
	// Teardown deregisters on the right repo.
	var api Instance
	for _, in := range h.instances() {
		if in.JobRepo == "alice/api" {
			api = in
		}
	}
	h.pve.setStatus(api.VMID, "stopped")
	h.o.reconcileOnce(ctx)
	want := fmt.Sprintf("DELETE /repos/alice/api/actions/runners/%d", api.RunnerID)
	if !h.gh.sawPath(want) {
		t.Fatalf("expected %q in %v", want, h.gh.paths)
	}
}

func TestUserModeNoSwapAcrossRepos(t *testing.T) {
	h2 := newHarness(t, userMode)
	ctx := context.Background()
	h2.o.JobQueued(github.Job{ID: 1, Labels: []string{"linux"}}, "alice/api")
	h2.o.JobQueued(github.Job{ID: 2, Labels: []string{"linux"}}, "alice/web")
	h2.o.schedule(ctx)
	eventually(t, "2 booting", func() bool { return len(h2.instances()) == 2 && h2.instances()[1].State == StateBooting })
	var api Instance
	for _, in := range h2.instances() {
		if in.JobRepo == "alice/api" {
			api = in
		}
	}
	// The api runner took another api job (3): job 1 must be requeued, and the
	// web runner (job 2) must not be re-targeted at an api job.
	h2.o.JobStarted(github.Job{ID: 3, RunnerName: api.RunnerName}, "alice/api")
	h2.o.mu.Lock()
	_, requeued := h2.o.backlog[keyOf("alice/api", 1)]
	h2.o.mu.Unlock()
	if !requeued {
		t.Fatal("job 1 should be requeued")
	}
	for _, in := range h2.instances() {
		if in.JobRepo == "alice/web" && in.JobID != 2 {
			t.Fatal("web runner was re-targeted at another repo's job")
		}
	}
}

func TestUserModeWebhookScope(t *testing.T) {
	h := newHarness(t, userMode)
	srv := httptest.NewServer(h.o.WebhookHandler())
	defer srv.Close()
	send := func(body string) {
		req, _ := http.NewRequest("POST", srv.URL+"/webhook", strings.NewReader(body))
		req.Header.Set("X-GitHub-Event", "workflow_job")
		req.Header.Set("X-Hub-Signature-256", sign("hook", body))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	send(`{"action":"queued","workflow_job":{"id":5,"labels":["linux"]},"repository":{"full_name":"Alice/dotfiles","private":true,"owner":{"login":"Alice"}}}`)
	send(`{"action":"queued","workflow_job":{"id":6,"labels":["linux"]},"repository":{"full_name":"bob/x","owner":{"login":"bob"}}}`)
	send(`{"action":"queued","workflow_job":{"id":7,"labels":["linux"]},"repository":{"full_name":"alice/public-site","private":false,"owner":{"login":"alice"}}}`)
	bl := h.o.Status().Backlog
	if len(bl) != 1 || bl[0].ID != 5 {
		t.Fatalf("want only alice's private job, got %+v", bl)
	}
}

func TestPollSkipsPublicRepos(t *testing.T) {
	h := newHarness(t, func(c *config.Config) { c.GitHub.Accounts[0].PollRepos = []string{"acme/site"} })
	h.gh.mu.Lock()
	h.gh.public = map[string]bool{"acme/site": true}
	h.gh.mu.Unlock()
	h.o.mu.Lock()
	h.o.backlog[keyOf("acme/site", 9)] = &backlogJob{ID: 9, Repo: "acme/site", Profile: "default", Added: time.Now().Add(-time.Minute)}
	h.o.mu.Unlock()
	h.o.pollOnce(context.Background())
	// Not polled at all: the old backlog entry is neither confirmed nor dropped,
	// and no runs were listed for it.
	h.o.mu.Lock()
	_, ok := h.o.visibility["acme/site"]
	h.o.mu.Unlock()
	if !ok {
		t.Fatal("visibility not checked")
	}
	if h.gh.sawPath("GET /repos/acme/site/actions/runs") {
		t.Fatal("public repo was polled")
	}
}

func TestScopeIsCaseInsensitive(t *testing.T) {
	h := newHarness(t, userMode)
	if gh := h.o.accounts[0].gh; gh.ScopeFor("Alice/API") != gh.ScopeFor("alice/api") {
		t.Fatal("scopes differ by case")
	}
}

// ---- multiple accounts ----

const multiGitHub = `
  api_url: %q
  accounts:
    - {org: acme, token: org-tok, webhook_secret: acme-hook}
    - {user: alice, token: user-tok, webhook_secret: alice-hook, poll_repos: [alice/api]}`

func (f *fakeGH) tokenFor(path string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tokens[path]
}

func TestMultiAccountRoutesEachJobToItsAccount(t *testing.T) {
	h := newHarnessGitHub(t, multiGitHub, func(c *config.Config) {
		c.MaxRunners = 3
		c.Profiles[0].MaxRunners = 3
		c.Profiles[0].RunnerGroupID = 5
	})
	ctx := context.Background()
	h.o.JobQueued(github.Job{ID: 1, Labels: []string{"linux"}}, "acme/app")
	h.o.JobQueued(github.Job{ID: 2, Labels: []string{"linux"}}, "Alice/API")
	h.o.JobQueued(github.Job{ID: 3, Labels: []string{"linux"}}, "bob/x") // no account covers bob
	h.o.schedule(ctx)
	eventually(t, "2 booting", func() bool {
		in := h.instances()
		return len(in) == 2 && in[0].State == StateBooting && in[1].State == StateBooting
	})
	if got := h.gh.tokenFor("POST /orgs/acme/actions/runners/generate-jitconfig"); got != "org-tok" {
		t.Fatalf("org runner registered with token %q", got)
	}
	if got := h.gh.tokenFor("POST /repos/alice/api/actions/runners/generate-jitconfig"); got != "user-tok" {
		t.Fatalf("user runner registered with token %q (paths %v)", got, h.gh.paths)
	}
	if bl := h.o.Status().Backlog; len(bl) != 0 {
		t.Fatalf("job outside every account should be dropped, backlog %+v", bl)
	}
	// The profile's runner group applies to org runners only.
	h.gh.mu.Lock()
	groups := map[int64]int{}
	for _, g := range h.gh.groups {
		groups[g]++
	}
	h.gh.mu.Unlock()
	if groups[5] != 1 || groups[1] != 1 {
		t.Fatalf("runner groups: %v", groups)
	}

	// Teardown deregisters each runner with its own account's credentials.
	for _, in := range h.instances() {
		h.pve.setStatus(in.VMID, "stopped")
	}
	h.o.reconcileOnce(ctx)
	for _, in := range h.instances() {
		t.Fatalf("instance left: %+v", in)
	}
	for path, want := range map[string]string{"/orgs/acme": "org-tok", "/repos/alice/api": "user-tok"} {
		found := false
		h.gh.mu.Lock()
		for p, tok := range h.gh.tokens {
			if strings.HasPrefix(p, "DELETE "+path+"/actions/runners/") {
				found = true
				if tok != want {
					t.Errorf("%s deleted with token %q", p, tok)
				}
			}
		}
		h.gh.mu.Unlock()
		if !found {
			t.Errorf("no runner deleted under %s: %v", path, h.gh.paths)
		}
	}
}

func TestMultiAccountWebhookNeedsTheAccountsSecret(t *testing.T) {
	h := newHarnessGitHub(t, multiGitHub, nil)
	srv := httptest.NewServer(h.o.WebhookHandler())
	defer srv.Close()
	send := func(secret, body string) int {
		req, _ := http.NewRequest("POST", srv.URL+"/webhook", strings.NewReader(body))
		req.Header.Set("X-GitHub-Event", "workflow_job")
		req.Header.Set("X-Hub-Signature-256", sign(secret, body))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	ev := func(id int, repo string) string {
		return fmt.Sprintf(`{"action":"queued","workflow_job":{"id":%d,"labels":["linux"]},"repository":{"full_name":%q,"private":true}}`, id, repo)
	}
	if code := send("nope", ev(1, "acme/app")); code != http.StatusUnauthorized {
		t.Fatalf("unknown secret: HTTP %d", code)
	}
	send("acme-hook", ev(2, "acme/app"))    // org job, org secret: queued
	send("alice-hook", ev(3, "alice/api"))  // user job, user secret: queued
	send("acme-hook", ev(4, "alice/dots"))  // user job signed with the org's secret: ignored
	send("alice-hook", ev(5, "acme/other")) // org job signed with the user's secret: ignored
	send("acme-hook", ev(6, "bob/x"))       // no account: ignored
	var ids []int64
	for _, b := range h.o.Status().Backlog {
		ids = append(ids, b.ID)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	if fmt.Sprint(ids) != "[2 3]" {
		t.Fatalf("backlog %v, want [2 3]", ids)
	}
}

func TestMultiAccountSharedWebhookSecret(t *testing.T) {
	h := newHarnessGitHub(t, `
  api_url: %q
  webhook_secret: shared
  accounts:
    - {org: acme, token: org-tok}
    - {user: alice, token: user-tok, allow_public_repos: true}`, nil)
	srv := httptest.NewServer(h.o.WebhookHandler())
	defer srv.Close()
	for i, repo := range []string{"acme/app", "alice/site"} {
		body := fmt.Sprintf(`{"action":"queued","workflow_job":{"id":%d,"labels":["linux"]},"repository":{"full_name":%q,"private":false}}`, i+1, repo)
		req, _ := http.NewRequest("POST", srv.URL+"/webhook", strings.NewReader(body))
		req.Header.Set("X-GitHub-Event", "workflow_job")
		req.Header.Set("X-Hub-Signature-256", sign("shared", body))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	// acme does not allow public repos, alice does.
	if bl := h.o.Status().Backlog; len(bl) != 1 || bl[0].ID != 2 {
		t.Fatalf("backlog %+v, want only alice's public job", bl)
	}
}

func TestMultiAccountPollsWithEachAccountsToken(t *testing.T) {
	h := newHarnessGitHub(t, multiGitHub, func(c *config.Config) {
		c.GitHub.Accounts[0].PollRepos = []string{"acme/app"}
	})
	h.o.pollOnce(context.Background())
	if got := h.gh.tokenFor("GET /repos/acme/app/actions/runs"); got != "org-tok" {
		t.Fatalf("acme polled with %q (paths %v)", got, h.gh.paths)
	}
	if got := h.gh.tokenFor("GET /repos/alice/api/actions/runs"); got != "user-tok" {
		t.Fatalf("alice polled with %q", got)
	}
}

func TestRunnerOfRemovedAccountIsStillDestroyed(t *testing.T) {
	h := newHarnessGitHub(t, multiGitHub, nil)
	ctx := context.Background()
	h.o.JobQueued(github.Job{ID: 1, Labels: []string{"linux"}}, "alice/api")
	h.o.schedule(ctx)
	eventually(t, "booting", func() bool { in := h.instances(); return len(in) == 1 && in[0].State == StateBooting })
	// Restart with only the org account configured.
	h.cfg.GitHub.Accounts = h.cfg.GitHub.Accounts[:1]
	pc, _ := proxmox.New(proxmox.Options{URL: h.o.cfg.Proxmox.URL, TokenID: "u@pve!t", TokenSecret: "s"})
	o2 := New(h.cfg, pc, h.ghc[:1], h.o.log)
	o2.startGrace = 0
	o2.reconcileOnce(ctx)
	in := o2.Status().Instances
	if len(in) != 1 {
		t.Fatalf("container not adopted: %+v", in)
	}
	h.pve.setStatus(in[0].VMID, "stopped")
	o2.reconcileOnce(ctx)
	if h.pve.count() != 0 || len(o2.Status().Instances) != 0 {
		t.Fatalf("container of a removed account not destroyed: %d left", h.pve.count())
	}
	o2.mu.Lock()
	n := len(o2.registered)
	o2.mu.Unlock()
	if n != 0 {
		t.Fatalf("registrations of a removed account still tracked: %d", n)
	}
}

// An event signed with one account's secret must not affect another account's
// jobs or runners, even when it names their job IDs or runner names.
func TestWebhookCannotTouchAnotherAccountsJobs(t *testing.T) {
	h := newHarnessGitHub(t, multiGitHub, nil)
	ctx := context.Background()
	h.o.JobQueued(github.Job{ID: 7, Labels: []string{"linux"}}, "alice/api")
	h.o.schedule(ctx)
	eventually(t, "booting", func() bool { in := h.instances(); return len(in) == 1 && in[0].State == StateBooting })
	runner := h.instances()[0]
	h.o.JobQueued(github.Job{ID: 8, Labels: []string{"linux"}}, "alice/api")

	srv := httptest.NewServer(h.o.WebhookHandler())
	defer srv.Close()
	send := func(secret, body string) {
		req, _ := http.NewRequest("POST", srv.URL+"/webhook", strings.NewReader(body))
		req.Header.Set("X-GitHub-Event", "workflow_job")
		req.Header.Set("X-Hub-Signature-256", sign(secret, body))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	// Signed for acme, naming acme repos but alice's job IDs and runner.
	send("acme-hook", `{"action":"completed","workflow_job":{"id":8},"repository":{"full_name":"acme/app","private":true}}`)
	send("acme-hook", `{"action":"in_progress","workflow_job":{"id":99,"runner_name":"`+runner.RunnerName+`"},"repository":{"full_name":"acme/app","private":true}}`)
	send("acme-hook", `{"action":"queued","workflow_job":{"id":9,"labels":["gpu"]},"repository":{"full_name":"acme/app","private":true}}`)
	send("acme-hook", `{"action":"queued","workflow_job":{"id":10,"labels":["linux"]},"repository":{"full_name":"acme/app","private":true}}`)
	send("alice-hook", `{"action":"queued","workflow_job":{"id":10,"labels":["linux"]},"repository":{"full_name":"alice/api","private":true}}`)

	in := h.instances()[0]
	if in.Busy || in.JobID != 7 || in.JobRepo != "alice/api" {
		t.Fatalf("alice's runner was modified: %+v", in)
	}
	got := map[string]bool{}
	for _, b := range h.o.Status().Backlog {
		got[fmt.Sprintf("%s#%d", b.Repo, b.ID)] = true
	}
	for _, want := range []string{"alice/api#8", "acme/app#10", "alice/api#10"} {
		if !got[want] {
			t.Errorf("backlog %v lacks %s", got, want)
		}
	}
}

// An org runner may take a job of another repo in the org; a swap must move
// the repository along with the job ID.
func TestOrgSwapAcrossReposKeepsRepo(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	h.o.JobQueued(github.Job{ID: 1, Labels: []string{"linux"}}, "acme/app")
	h.o.JobQueued(github.Job{ID: 2, Labels: []string{"linux"}}, "acme/web")
	h.o.schedule(ctx)
	eventually(t, "2 booting", func() bool {
		in := h.instances()
		return len(in) == 2 && in[0].State == StateBooting && in[1].State == StateBooting
	})
	var forApp Instance
	for _, in := range h.instances() {
		if in.JobID == 1 {
			forApp = in
		}
	}
	h.o.JobStarted(github.Job{ID: 2, RunnerName: forApp.RunnerName}, "acme/web")
	if bl := h.o.Status().Backlog; len(bl) != 0 {
		t.Fatalf("swap should not requeue, backlog %+v", bl)
	}
	for _, in := range h.instances() {
		switch {
		case in.RunnerName == forApp.RunnerName && (in.JobID != 2 || in.JobRepo != "acme/web"):
			t.Fatalf("runner that took job 2: %+v", in)
		case in.RunnerName != forApp.RunnerName && (in.JobID != 1 || in.JobRepo != "acme/app"):
			t.Fatalf("swapped runner should now serve acme/app#1: %+v", in)
		}
	}
}

// State files written by the previous version (2) still load.
func TestLoadVersion2State(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	os.WriteFile(statePath, []byte(`{"version":2,"instances":null,
		"backlog":[{"id":5,"repo":"acme/app","profile":"default","added":"2026-12-30T10:00:00Z","attempts":0}],
		"spawned":null,"done":{"4":"2026-12-30T10:00:00Z"},"registered":{}}`), 0o600)
	h := newHarness(t, func(c *config.Config) { c.StateFile = statePath })
	h.o.loadState()
	if bl := h.o.Status().Backlog; len(bl) != 1 || bl[0].ID != 5 || bl[0].Repo != "acme/app" {
		t.Fatalf("backlog not restored from a v2 state file: %+v", bl)
	}
	h.o.mu.Lock()
	_, ok := h.o.backlog[keyOf("ACME/App", 5)]
	h.o.mu.Unlock()
	if !ok {
		t.Fatal("restored job not keyed by repository")
	}
}

func TestAccountRunnerGroupOverridesProfile(t *testing.T) {
	h := newHarnessGitHub(t, `
  api_url: %q
  accounts:
    - {org: acme, token: t1, webhook_secret: a, runner_group_id: 7}
    - {org: other, token: t2, webhook_secret: b}`, nil)
	h.o.JobQueued(github.Job{ID: 1, Labels: []string{"linux"}}, "acme/app")
	h.o.JobQueued(github.Job{ID: 2, Labels: []string{"linux"}}, "other/app")
	h.o.schedule(context.Background())
	eventually(t, "2 registered", func() bool { return h.gh.count() == 2 })
	h.gh.mu.Lock()
	defer h.gh.mu.Unlock()
	got := map[int64]bool{}
	for _, g := range h.gh.groups {
		got[g] = true
	}
	if !got[7] || !got[1] || len(got) != 2 {
		t.Fatalf("runner groups sent: %v (want 7 for acme, 1 for other)", h.gh.groups)
	}
}

// Upgrading from a version 2 state file keeps taken jobs taken and realigns
// runners whose job was swapped by the old code.
func TestMigrateV2StateKeepsJobsTaken(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	now := time.Now().UTC().Format(time.RFC3339)
	os.WriteFile(statePath, []byte(`{"version":2,
		"instances":[
		  {"vmid":101,"node":"pve1","profile":"default","runner_name":"r1","runner_id":11,"job_id":4,"job_repo":"acme/app","scope":"orgs/acme","state":"running","busy":true,"created":"`+now+`","hostname":"ghr-101-aaaaaaaaaaaaaaaaaaaaaaaa","cloned":true},
		  {"vmid":102,"node":"pve1","profile":"default","runner_name":"r2","runner_id":12,"job_id":1,"job_repo":"acme/web","scope":"orgs/acme","state":"running","created":"`+now+`","hostname":"ghr-102-bbbbbbbbbbbbbbbbbbbbbbbb","cloned":true}],
		"backlog":null,
		"spawned":[{"id":1,"repo":"acme/app","profile":"default","added":"`+now+`","spawned_at":"`+now+`"}],
		"done":{"4":"`+now+`"},
		"registered":{"11":{"since":"`+now+`","scope":"orgs/acme"}}}`), 0o600)
	h := newHarness(t, func(c *config.Config) { c.StateFile = statePath })
	h.o.loadState()
	h.o.mu.Lock()
	defer h.o.mu.Unlock()
	busy, swapped := h.o.instances[101], h.o.instances[102]
	if busy == nil || swapped == nil {
		t.Fatalf("instances not restored: %v", h.o.instances)
	}
	// The busy runner's job finished: tearing it down must not requeue it.
	h.o.requeueLocked(busy, "container stopped", false)
	if len(h.o.backlog) != 0 {
		t.Fatalf("finished job requeued after upgrade: %v", h.o.backlog)
	}
	// The swapped runner now serves acme/app#1, which stays spawned.
	if swapped.JobRepo != "acme/app" || h.o.spawned[keyOf("acme/app", 1)] == nil {
		t.Fatalf("swapped runner not realigned: repo %q, spawned %v", swapped.JobRepo, h.o.spawned)
	}
	if r, ok := h.o.registered[runnerKeyOf("orgs/acme", 11)]; !ok || r.ID != 11 {
		t.Fatalf("registration not migrated: %v", h.o.registered)
	}
}

// Runner IDs can repeat across orgs (or GitHub hosts): registrations of one
// scope must not shadow or protect another scope's.
func TestRegistrationsAreKeyedByScope(t *testing.T) {
	h := newHarnessGitHub(t, `
  api_url: %q
  accounts:
    - {org: acme, token: t1, webhook_secret: a}
    - {org: other, token: t2, webhook_secret: b}`, nil)
	old := time.Now().Add(-time.Hour)
	h.gh.mu.Lock()
	h.gh.runners[7] = &github.Runner{ID: 7, Name: "ghr-1-x", Status: "offline"}
	h.gh.mu.Unlock()
	h.o.mu.Lock()
	h.o.registerLocked("orgs/acme", 7, old)
	h.o.registerLocked("orgs/other", 7, old)
	// acme's runner 7 is still in use by a container; other's is an orphan.
	h.o.instances[500] = &Instance{VMID: 500, Node: "pve1", RunnerID: 7, Scope: "orgs/acme", State: StateRunning, Created: time.Now()}
	n := len(h.o.registered)
	h.o.mu.Unlock()
	if n != 2 {
		t.Fatalf("registrations with the same ID in two orgs collapsed: %d", n)
	}
	h.o.sweepScope(context.Background(), "orgs/other")
	if !h.gh.sawPath("DELETE /orgs/other/actions/runners/7") {
		t.Fatalf("other's orphan not swept: %v", h.gh.paths)
	}
	h.o.mu.Lock()
	_, acmeKept := h.o.registered[runnerKeyOf("orgs/acme", 7)]
	_, otherKept := h.o.registered[runnerKeyOf("orgs/other", 7)]
	h.o.mu.Unlock()
	if !acmeKept || otherKept {
		t.Fatalf("after sweep: acme kept %v (want true), other kept %v (want false)", acmeKept, otherKept)
	}
}

// ---- cancelled jobs ----

// pollHarness polls acme/app only (no webhooks), with max_runners 1 like a
// small setup, and frees runners of vanished jobs without a grace period.
func pollHarness(t *testing.T) *harness {
	h := newHarnessGitHub(t, `{api_url: %q, repo: acme/app, token: x, poll_repos: [acme/app]}`, func(c *config.Config) {
		c.MaxRunners = 1
		c.Profiles[0].MaxRunners = 1
		c.IdleTimeout = time.Hour
	})
	h.o.goneGrace = 0
	return h
}

// A job cancelled while queued, after its runner came up (polling mode): the
// runner's slot is freed on the next reconcile, not after idle_timeout, the
// job is not requeued, and the next job gets a runner.
func TestPollCancelledJobFreesItsRunner(t *testing.T) {
	h := pollHarness(t)
	ctx := context.Background()
	in := bootOne(t, h, 1)
	if code, _ := h.fetch(t, in.Hostname); code != 200 {
		t.Fatal("fetch failed")
	}
	h.o.pollOnce(ctx)
	h.o.pollOnce(ctx) // gone from two polls in a row // job 1 no longer queued (the fake lists no queued jobs)
	h.o.JobQueued(github.Job{ID: 2, Labels: []string{"linux"}}, "acme/app")
	h.o.reconcileOnce(ctx)
	if h.pve.count() != 0 || len(h.instances()) != 0 {
		t.Fatalf("runner of the cancelled job still holds the slot: %+v", h.instances())
	}
	if !h.gh.sawPath(fmt.Sprintf("DELETE /repos/acme/app/actions/runners/%d", in.RunnerID)) {
		t.Fatal("runner not deregistered first")
	}
	bl := h.o.Status().Backlog
	if len(bl) != 1 || bl[0].ID != 2 {
		t.Fatalf("cancelled job requeued, or job 2 lost: %+v", bl)
	}
	h.o.schedule(ctx)
	eventually(t, "job 2 gets the slot", func() bool { in := h.instances(); return len(in) == 1 && in[0].JobID == 2 })
}

// The same signal when the job started on its own runner: GitHub reports the
// runner busy, so it is left alone.
func TestPollStartedJobKeepsBusyRunner(t *testing.T) {
	h := pollHarness(t)
	ctx := context.Background()
	in := bootOne(t, h, 1)
	h.fetch(t, in.Hostname)
	h.gh.mu.Lock()
	h.gh.runners[in.RunnerID].Busy = true
	h.gh.mu.Unlock()
	h.o.pollOnce(ctx)
	h.o.pollOnce(ctx) // gone from two polls in a row
	h.o.reconcileOnce(ctx)
	got := h.instances()
	if len(got) != 1 || !got[0].Busy || h.pve.count() != 1 {
		t.Fatalf("busy runner was touched: %+v", got)
	}
}

// Polling mode: a job that ran to completion is not put back in the backlog
// when its container is destroyed.
func TestPollFinishedJobNotRequeued(t *testing.T) {
	h := pollHarness(t)
	ctx := context.Background()
	in := bootOne(t, h, 1)
	h.fetch(t, in.Hostname)
	h.gh.mu.Lock()
	h.gh.runners[in.RunnerID].Busy = true
	h.gh.mu.Unlock()
	h.o.pollOnce(ctx)
	h.o.pollOnce(ctx) // gone from two polls in a row // job 1 started: no longer queued
	h.gh.mu.Lock()
	h.gh.runners[in.RunnerID].Busy = false
	h.gh.mu.Unlock()
	h.pve.setStatus(in.VMID, "stopped") // job done, container powered off
	h.o.reconcileOnce(ctx)
	if len(h.instances()) != 0 {
		t.Fatal("container not reclaimed")
	}
	if bl := h.o.Status().Backlog; len(bl) != 0 {
		t.Fatalf("finished job requeued: %+v", bl)
	}
}

// Webhook mode: "completed" without a runner name (cancelled while queued)
// frees the runner that was made for the job.
func TestWebhookCancelledJobFreesItsRunner(t *testing.T) {
	h := newHarness(t, nil)
	h.o.goneGrace = 0
	ctx := context.Background()
	in := bootOne(t, h, 1)
	h.fetch(t, in.Hostname)
	h.o.JobCompleted(github.Job{ID: 1}, "acme/app")
	h.o.reconcileOnce(ctx)
	if len(h.instances()) != 0 || h.pve.count() != 0 {
		t.Fatalf("runner of the cancelled job not freed: %+v", h.instances())
	}
	if bl := h.o.Status().Backlog; len(bl) != 0 {
		t.Fatalf("cancelled job requeued: %+v", bl)
	}
}

// A runner whose job went away is not removed during the grace period, so a
// runner that was just assigned the job has time to report busy.
func TestJobGoneGraceIsRespected(t *testing.T) {
	h := newHarness(t, nil)
	h.o.goneGrace = time.Hour
	ctx := context.Background()
	in := bootOne(t, h, 1)
	h.fetch(t, in.Hostname)
	h.o.JobCompleted(github.Job{ID: 1}, "acme/app")
	h.o.reconcileOnce(ctx)
	if len(h.instances()) != 1 {
		t.Fatal("runner removed before the grace period")
	}
}

// A swap gives the runner a job again: it must not be freed.
func TestSwapClearsJobGone(t *testing.T) {
	h := newHarness(t, nil)
	h.o.goneGrace = 0
	ctx := context.Background()
	a := bootOne(t, h, 1)
	b := bootOne(t, h, 2)
	h.fetch(t, a.Hostname)
	h.fetch(t, b.Hostname)
	h.o.JobStarted(github.Job{ID: 2, RunnerName: a.RunnerName}, "acme/app") // a took b's job: b now serves 1
	h.o.reconcileOnce(ctx)
	found := false
	for _, in := range h.instances() {
		if in.RunnerName == b.RunnerName {
			found = in.JobID == 1
		}
	}
	if !found {
		t.Fatalf("swapped runner was freed or not re-targeted: %+v", h.instances())
	}
}

// One poll that misses a spawned job is not enough to treat it as gone: if
// it is listed again, it stays spawned and its runner stays.
func TestPollSingleMissDoesNotDropSpawnedJob(t *testing.T) {
	h := pollHarness(t)
	ctx := context.Background()
	in := bootOne(t, h, 1)
	h.fetch(t, in.Hostname)
	h.o.pollOnce(ctx) // miss
	h.o.JobQueued(github.Job{ID: 1, Labels: []string{"linux"}}, "acme/app")
	h.o.mu.Lock()
	k := keyOf("acme/app", 1)
	_, done := h.o.done[k]
	h.o.mu.Unlock()
	h.o.reconcileOnce(ctx)
	if done || len(h.instances()) != 1 {
		t.Fatalf("job dropped after a single missed poll (done=%v, instances %+v)", done, h.instances())
	}
}
