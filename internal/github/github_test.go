package github

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestVerifySignatureOfficialVector(t *testing.T) {
	// From GitHub's "Validating webhook deliveries" docs.
	sig := "sha256=757107ea0eb2509fc211221cce984b8a37570b6d7586c22c46f4379c8b043e17"
	if !VerifySignature("It's a Secret to Everybody", sig, []byte("Hello, World!")) {
		t.Fatal("official test vector rejected")
	}
	if VerifySignature("It's a Secret to Everybody", sig, []byte("Hello, World?")) {
		t.Fatal("tampered body accepted")
	}
	if VerifySignature("", sig, []byte("Hello, World!")) {
		t.Fatal("empty secret must never verify")
	}
}

func TestAppTokenFlow(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	dir := t.TempDir()
	pemPath := filepath.Join(dir, "k.pem")
	os.WriteFile(pemPath, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0o600)

	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/app/installations/42/access_tokens":
			calls++
			jwt := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			parts := strings.Split(jwt, ".")
			if len(parts) != 3 {
				t.Errorf("bad jwt %q", jwt)
			}
			raw, _ := base64.RawURLEncoding.DecodeString(parts[1])
			var c map[string]any
			json.Unmarshal(raw, &c)
			if c["iss"] != "Iv1.abc" || c["exp"].(float64)-c["iat"].(float64) > 600 {
				t.Errorf("bad claims %v", c)
			}
			w.WriteHeader(201)
			json.NewEncoder(w).Encode(map[string]any{"token": "ghs_x", "expires_at": time.Now().Add(time.Hour)})
		case strings.HasSuffix(r.URL.Path, "/actions/runners"):
			if r.Header.Get("Authorization") != "Bearer ghs_x" {
				t.Errorf("installation token not used: %q", r.Header.Get("Authorization"))
			}
			json.NewEncoder(w).Encode(map[string]any{"total_count": 0, "runners": []any{}})
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	c, err := New(Options{APIURL: srv.URL, Org: "acme", AppID: "Iv1.abc", InstallationID: 42, PrivateKeyFile: pemPath})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := c.ListRunners(context.Background(), c.ScopeFor("")); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Fatalf("installation token not cached: %d calls", calls)
	}
}

func TestDeleteRunner404IsSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
		w.Write([]byte(`{"message":"Not Found"}`))
	}))
	defer srv.Close()
	c, _ := New(Options{APIURL: srv.URL, Repo: "a/b", Token: "t"})
	if err := c.DeleteRunner(context.Background(), c.ScopeFor(""), 5); err != nil {
		t.Fatal(err)
	}
}

func TestListReposUserToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user/repos" || r.URL.Query().Get("affiliation") != "owner" {
			t.Errorf("unexpected %s", r.URL)
		}
		json.NewEncoder(w).Encode([]map[string]any{
			{"full_name": "alice/a", "private": true, "owner": map[string]any{"login": "alice"}},
			{"full_name": "alice/old", "private": true, "archived": true, "owner": map[string]any{"login": "alice"}},
			{"full_name": "org/x", "owner": map[string]any{"login": "org"}},
		})
	}))
	defer srv.Close()
	c, _ := New(Options{APIURL: srv.URL, User: "Alice", Token: "t"})
	repos, err := c.ListRepos(context.Background(), false)
	if err != nil || len(repos) != 1 || repos[0] != "alice/a" {
		t.Fatalf("%v %v", repos, err)
	}
	if c.ScopeFor("alice/a") != "repos/alice/a" {
		t.Fatal(c.ScopeFor("alice/a"))
	}
}

func TestListReposSkipsPublicByDefault(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode([]map[string]any{
			{"full_name": "alice/pub", "owner": map[string]any{"login": "alice"}},
			{"full_name": "alice/priv", "private": true, "owner": map[string]any{"login": "alice"}},
		})
	}))
	defer srv.Close()
	c, _ := New(Options{APIURL: srv.URL, User: "alice", Token: "t"})
	if r, _ := c.ListRepos(context.Background(), false); len(r) != 1 || r[0] != "alice/priv" {
		t.Fatalf("default: %v", r)
	}
	if r, _ := c.ListRepos(context.Background(), true); len(r) != 2 {
		t.Fatalf("allow public: %v", r)
	}
}

func TestCoversAndOwns(t *testing.T) {
	org, _ := New(Options{Org: "Acme", Token: "x"})
	user, _ := New(Options{User: "alice", Token: "x"})
	repo, _ := New(Options{Repo: "bob/x", Token: "x"})
	cases := []struct {
		c    *Client
		repo string
		want bool
	}{
		{org, "acme/app", true}, {org, "ACME/App", true}, {org, "alice/app", false}, {org, "acme", false},
		{user, "Alice/dots", true}, {user, "acme/app", false},
		{repo, "Bob/X", true}, {repo, "bob/y", false},
	}
	for _, tc := range cases {
		if got := tc.c.Covers(tc.repo); got != tc.want {
			t.Errorf("%s Covers(%q) = %v", tc.c.ScopeFor(""), tc.repo, got)
		}
	}
	if !org.Owns("orgs/acme") || org.Owns("orgs/other") || !org.Owns("repos/acme/app") {
		t.Error("org Owns wrong")
	}
	if !user.Owns(user.ScopeFor("Alice/Dots")) || user.Owns("orgs/alice") || user.Owns("repos/bob/x") {
		t.Error("user Owns wrong")
	}
	if !repo.Owns("repos/bob/x") || repo.Owns("repos/bob/y") || repo.Owns("bogus") {
		t.Error("repo Owns wrong")
	}
}

// A queued job inside a "pending" run (seen in the field after cancelling a
// run) must be found, and every run is inspected only once.
func TestQueuedJobsIncludesPendingRuns(t *testing.T) {
	var mu sync.Mutex
	jobCalls := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.URL.Path == "/repos/o/r/actions/runs":
			runs := []map[string]any{}
			switch r.URL.Query().Get("status") {
			case "": // newest runs, any status
				runs = append(runs,
					map[string]any{"id": 1, "status": "pending"},
					map[string]any{"id": 2, "status": "queued"},
					map[string]any{"id": 3, "status": "completed"})
			case "queued":
				runs = append(runs, map[string]any{"id": 2, "status": "queued"})
			}
			json.NewEncoder(w).Encode(map[string]any{"workflow_runs": runs})
		case strings.HasPrefix(r.URL.Path, "/repos/o/r/actions/runs/") && strings.HasSuffix(r.URL.Path, "/jobs"):
			id := strings.Split(r.URL.Path, "/")[6]
			jobCalls[id]++
			jobs := map[string][]map[string]any{
				"1": {{"id": 10, "status": "queued", "labels": []string{"self-hosted"}}},
				"2": {{"id": 20, "status": "queued"}, {"id": 21, "status": "in_progress"}},
			}[id]
			json.NewEncoder(w).Encode(map[string]any{"jobs": jobs})
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	c, _ := New(Options{APIURL: srv.URL, Repo: "o/r", Token: "x"})
	jobs, err := c.QueuedJobs(context.Background(), "o/r")
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for _, j := range jobs {
		ids = append(ids, j.ID)
	}
	if fmt.Sprint(ids) != "[10 20]" {
		t.Fatalf("queued jobs %v, want [10 20]", ids)
	}
	if jobCalls["1"] != 1 || jobCalls["2"] != 1 || jobCalls["3"] != 0 {
		t.Fatalf("jobs listed per run: %v", jobCalls)
	}
}
