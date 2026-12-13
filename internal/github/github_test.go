package github

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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
		if _, err := c.ListRunners(context.Background()); err != nil {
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
	if err := c.DeleteRunner(context.Background(), 5); err != nil {
		t.Fatal(err)
	}
}
