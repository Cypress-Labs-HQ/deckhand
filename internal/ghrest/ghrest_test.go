package ghrest

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v4"
)

// fakeGitHub is an in-memory slice of the GitHub REST API: self-hosted runner
// CRUD, JIT config, registration tokens and App installation tokens.
type fakeGitHub struct {
	t        *testing.T
	mu       sync.Mutex
	token    string // bearer the runner endpoints require
	scope    string // "/repos/me/repo" or "/orgs/acme"
	runners  map[int64]Runner
	nextID   int64
	lastJIT  map[string]any
	deleted  []int64
	appKey   *rsa.PublicKey
	appMints int
	failJIT  int // status to return from generate-jitconfig (0 = ok)
}

func newFakeGitHub(t *testing.T, scope string) (*fakeGitHub, *httptest.Server) {
	f := &fakeGitHub{t: t, token: "tok", scope: scope, runners: map[int64]Runner{}, nextID: 100}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeGitHub) add(name, status string, busy bool) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	f.runners[f.nextID] = Runner{ID: f.nextID, Name: name, Status: status, Busy: busy}
	return f.nextID
}

func (f *fakeGitHub) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Accept") != "application/vnd.github+json" || r.Header.Get("X-GitHub-Api-Version") == "" {
		http.Error(w, "missing api headers", http.StatusBadRequest)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/app/installations/") {
		f.serveAppToken(w, r)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+f.token {
		http.Error(w, `{"message":"Bad credentials"}`, http.StatusUnauthorized)
		return
	}
	base := f.scope + "/actions/runners"
	switch {
	case r.Method == http.MethodPost && r.URL.Path == base+"/generate-jitconfig":
		if f.failJIT != 0 {
			http.Error(w, `{"message":"nope"}`, f.failJIT)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.lastJIT = body
		f.nextID++
		name, _ := body["name"].(string)
		f.runners[f.nextID] = Runner{ID: f.nextID, Name: name, Status: "offline"}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"runner":             map[string]any{"id": f.nextID, "name": name},
			"encoded_jit_config": "ENC-" + name,
		})
	case r.Method == http.MethodPost && r.URL.Path == base+"/registration-token":
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprint(w, `{"token":"REG","expires_at":"2030-01-01T00:00:00Z"}`)
	case r.Method == http.MethodGet && r.URL.Path == base:
		per, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if per == 0 {
			per = 30
		}
		if page == 0 {
			page = 1
		}
		var all []Runner
		for id := int64(0); id <= f.nextID; id++ {
			if rr, ok := f.runners[id]; ok {
				if n := r.URL.Query().Get("name"); n != "" && n != rr.Name {
					continue
				}
				all = append(all, rr)
			}
		}
		lo, hi := (page-1)*per, page*per
		if lo > len(all) {
			lo = len(all)
		}
		if hi > len(all) {
			hi = len(all)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(all), "runners": all[lo:hi]})
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, base+"/"):
		id, err := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, base+"/"), 10, 64)
		if err != nil {
			http.Error(w, "bad id", http.StatusBadRequest)
			return
		}
		if _, ok := f.runners[id]; !ok {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
			return
		}
		delete(f.runners, id)
		f.deleted = append(f.deleted, id)
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
	}
}

func (f *fakeGitHub) serveAppToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/app/installations/77/access_tokens" {
		http.Error(w, "bad app path", http.StatusNotFound)
		return
	}
	raw := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	claims := &jwt.RegisteredClaims{}
	if _, err := jwt.ParseWithClaims(raw, claims, func(*jwt.Token) (any, error) { return f.appKey, nil }); err != nil {
		http.Error(w, "bad jwt: "+err.Error(), http.StatusUnauthorized)
		return
	}
	if claims.Issuer != "Iv1.client" {
		http.Error(w, "bad issuer", http.StatusUnauthorized)
		return
	}
	f.appMints++
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{"token": f.token, "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
}

func testClient(t *testing.T, srv *httptest.Server, url string) *Client {
	t.Helper()
	c, err := New(url, StaticToken("tok"), WithAPIBase(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestAPIBaseAndScope(t *testing.T) {
	cases := []struct{ url, base, scope string }{
		{"https://github.com/me/repo", "https://api.github.com", "/repos/me/repo"},
		{"https://github.com/me/repo.git/", "https://api.github.com", "/repos/me/repo"},
		{"https://github.com/acme", "https://api.github.com", "/orgs/acme"},
		{"https://ghe.example.com/acme/app", "https://ghe.example.com/api/v3", "/repos/acme/app"},
	}
	for _, tc := range cases {
		c, err := New(tc.url, StaticToken("x"))
		if err != nil {
			t.Fatalf("%s: %v", tc.url, err)
		}
		if c.base != tc.base || c.scope != tc.scope {
			t.Errorf("%s: base=%q scope=%q, want %q %q", tc.url, c.base, c.scope, tc.base, tc.scope)
		}
	}
	for _, bad := range []string{"https://github.com/", "https://github.com/enterprises/x", "not a url", "https://github.com/a/b/c"} {
		if _, err := New(bad, StaticToken("x")); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestGenerateJITConfig(t *testing.T) {
	f, srv := newFakeGitHub(t, "/repos/me/repo")
	c := testClient(t, srv, "https://github.com/me/repo")
	jit, err := c.GenerateJITConfig(context.Background(), JITRequest{
		Name: "ben-s0-abcd1234", Labels: []string{"bookbuilder"}, RunnerGroupID: 1, WorkFolder: "/home/runner/_work",
	})
	if err != nil {
		t.Fatal(err)
	}
	if jit.EncodedJITConfig != "ENC-ben-s0-abcd1234" || jit.RunnerID == 0 {
		t.Fatalf("jit = %+v", jit)
	}
	if f.lastJIT["runner_group_id"].(float64) != 1 || f.lastJIT["work_folder"] != "/home/runner/_work" {
		t.Fatalf("request body = %v", f.lastJIT)
	}
	if labels := f.lastJIT["labels"].([]any); len(labels) != 1 || labels[0] != "bookbuilder" {
		t.Fatalf("labels = %v", labels)
	}
}

func TestGenerateJITConfigOrgScope(t *testing.T) {
	_, srv := newFakeGitHub(t, "/orgs/acme")
	c := testClient(t, srv, "https://github.com/acme")
	if _, err := c.GenerateJITConfig(context.Background(), JITRequest{Name: "n", Labels: []string{"x"}, RunnerGroupID: 1}); err != nil {
		t.Fatal(err)
	}
}

func TestErrorsCarryStatusNotToken(t *testing.T) {
	f, srv := newFakeGitHub(t, "/repos/me/repo")
	f.failJIT = http.StatusForbidden
	c := testClient(t, srv, "https://github.com/me/repo")
	_, err := c.GenerateJITConfig(context.Background(), JITRequest{Name: "n", Labels: []string{"x"}, RunnerGroupID: 1})
	if err == nil || !strings.Contains(err.Error(), "403") || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "tok") {
		t.Fatalf("error leaks the token: %v", err)
	}
}

func TestListRunnersPaginates(t *testing.T) {
	f, srv := newFakeGitHub(t, "/repos/me/repo")
	for i := 0; i < 250; i++ {
		f.add(fmt.Sprintf("r%d", i), "online", false)
	}
	c := testClient(t, srv, "https://github.com/me/repo")
	list, err := c.ListRunners(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 250 {
		t.Fatalf("got %d runners, want 250", len(list))
	}
}

func TestRunnerByNameExactOrNil(t *testing.T) {
	f, srv := newFakeGitHub(t, "/repos/me/repo")
	id := f.add("ben-s0-aaaa1111", "online", true)
	f.add("ben-s0-aaaa11112", "online", false)
	c := testClient(t, srv, "https://github.com/me/repo")
	got, err := c.RunnerByName(context.Background(), "ben-s0-aaaa1111")
	if err != nil || got == nil || got.ID != id || !got.Busy {
		t.Fatalf("got %+v, %v", got, err)
	}
	got, err = c.RunnerByName(context.Background(), "missing")
	if err != nil || got != nil {
		t.Fatalf("missing runner: got %+v, %v; want nil, nil", got, err)
	}
}

func TestDeleteRunnerToleratesNotFound(t *testing.T) {
	f, srv := newFakeGitHub(t, "/repos/me/repo")
	id := f.add("x", "offline", false)
	c := testClient(t, srv, "https://github.com/me/repo")
	if err := c.DeleteRunner(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteRunner(context.Background(), id); err != nil {
		t.Fatalf("second delete (already gone) should be nil, got %v", err)
	}
	if len(f.deleted) != 1 || f.deleted[0] != id {
		t.Fatalf("deleted = %v", f.deleted)
	}
}

func TestRegistrationToken(t *testing.T) {
	_, srv := newFakeGitHub(t, "/repos/me/repo")
	c := testClient(t, srv, "https://github.com/me/repo")
	exp, err := c.RegistrationToken(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if exp.Year() != 2030 {
		t.Fatalf("expires = %v", exp)
	}
}

func TestBadCredentials(t *testing.T) {
	_, srv := newFakeGitHub(t, "/repos/me/repo")
	c, err := New("https://github.com/me/repo", StaticToken("wrong"), WithAPIBase(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.ListRunners(context.Background()); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("err = %v", err)
	}
}

func TestAppTokenSourceMintsAndCaches(t *testing.T) {
	f, srv := newFakeGitHub(t, "/repos/me/repo")
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f.appKey = &key.PublicKey
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})

	ts, err := NewAppTokenSource(srv.URL, "Iv1.client", 77, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	c, err := New("https://github.com/me/repo", ts, WithAPIBase(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := c.ListRunners(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if f.appMints != 1 {
		t.Fatalf("installation token minted %d times, want 1 (cached)", f.appMints)
	}
}

func TestAppTokenSourceBadKey(t *testing.T) {
	if _, err := NewAppTokenSource("http://x", "id", 1, []byte("not pem")); err == nil {
		t.Fatal("bad key accepted")
	}
}
