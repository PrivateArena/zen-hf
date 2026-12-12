package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func testOptions() *options {
	return &options{
		repoID:   "openai-community/gpt2",
		revision: "main",
		endpoint: "https://huggingface.co",
	}
}

// gpt2Body is the shape the live API returns (top-level "sha", "gated", ...).
func gpt2Body(sha string) []byte {
	return []byte(fmt.Sprintf(`{"id":"openai-community/gpt2","gated":false,"private":false,"sha":%q,"siblings":[{"rfilename":"config.json"}]}`, sha))
}

func TestMetadataCacheFingerprint(t *testing.T) {
	o := testOptions()
	body := gpt2Body(shaA)
	mc := newMetadataCache(o, body, time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC))
	if mc.SHA != shaA {
		t.Errorf("envelope sha = %q, want %q", mc.SHA, shaA)
	}
	if !mc.matches(o) {
		t.Error("the envelope must match the options it was built from")
	}

	// BUG-3: every dimension of the fingerprint has to force a miss.
	other := *o
	other.revision = "v2"
	if mc.matches(&other) {
		t.Error("a different revision must not reuse main's metadata")
	}
	other = *o
	other.repoID = "other/repo"
	if mc.matches(&other) {
		t.Error("a different repo must not reuse the metadata")
	}
	other = *o
	other.endpoint = "https://mirror.example"
	if mc.matches(&other) {
		t.Error("a different endpoint must not reuse the metadata")
	}
	other = *o
	other.dataset = true
	if mc.matches(&other) {
		t.Error("a dataset run must not reuse model metadata")
	}
	other = *o
	other.token = "secret"
	if mc.matches(&other) {
		t.Error("auth state must be part of the fingerprint")
	}
}

func TestMetadataCacheRoundTrip(t *testing.T) {
	dir := t.TempDir()
	o := testOptions()
	c := newClient(o, dir)

	if err := c.saveMetadataCache(gpt2Body(shaA)); err != nil {
		t.Fatalf("saveMetadataCache: %v", err)
	}
	st, err := os.Stat(filepath.Join(dir, "repo_metadata.json"))
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Errorf("cache file mode = %o, want 600", perm)
	}

	cached, ok := c.loadMetadataCache()
	if !ok {
		t.Fatal("freshly saved cache must load for the same options")
	}
	if cached.SHA != shaA {
		t.Errorf("cached sha = %q, want %q", cached.SHA, shaA)
	}
	if time.Since(cached.FetchedAt) > time.Minute {
		t.Errorf("fetched_at not round-tripped: %v", cached.FetchedAt)
	}
	if !strings.Contains(string(cached.Raw), "config.json") {
		t.Errorf("raw body lost: %s", cached.Raw)
	}

	// A run with another revision must see a miss, not main's answer.
	other := testOptions()
	other.revision = "v2"
	if _, ok := newClient(other, dir).loadMetadataCache(); ok {
		t.Error("revision v2 reused main's cached metadata")
	}
}

func TestMetadataCacheLegacyFileIsAMiss(t *testing.T) {
	// Pre-WP2 format: the bare API body, no envelope, no fingerprint.
	dir := t.TempDir()
	c := newClient(testOptions(), dir)
	legacy := []byte(`{"id":"openai-community/gpt2","gated":false,"sha":"` + shaA + `"}`)
	if err := os.WriteFile(filepath.Join(dir, "repo_metadata.json"), legacy, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.loadMetadataCache(); ok {
		t.Error("a legacy cache file must be treated as a miss")
	}
}

func TestEnsureMetadataFetchesEveryRun(t *testing.T) {
	var hits int
	current := shaA
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		fmt.Fprintf(w, `{"id":"openai-community/gpt2","gated":false,"sha":%q}`, current)
	}))
	defer srv.Close()

	o := testOptions()
	o.endpoint = srv.URL
	dir := t.TempDir()
	c := newClient(o, dir)

	if err := c.ensureMetadata(context.Background()); err != nil {
		t.Fatalf("first ensureMetadata: %v", err)
	}
	if c.pinned() != shaA {
		t.Fatalf("pin = %q, want %q", c.pinned(), shaA)
	}
	if hits != 1 {
		t.Fatalf("expected 1 metadata request, got %d", hits)
	}

	// A second run (new client, same state dir) must hit the network again —
	// the cache may not freeze the commit — and adopt the new commit.
	current = shaB
	c2 := newClient(o, dir)
	if err := c2.ensureMetadata(context.Background()); err != nil {
		t.Fatalf("second ensureMetadata: %v", err)
	}
	if hits != 2 {
		t.Fatalf("cached metadata short-circuited the fetch: %d requests", hits)
	}
	if c2.pinned() != shaB {
		t.Fatalf("pin = %q, want %q", c2.pinned(), shaB)
	}
	cached, ok := c2.loadMetadataCache()
	if !ok || cached.SHA != shaB {
		t.Fatalf("cache was not rewritten: %+v ok=%v", cached, ok)
	}
}

func TestEnsureMetadataRequestedSHAWins(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"gated":false,"sha":`+`"`+shaB+`"}`)
	}))
	defer srv.Close()

	o := testOptions()
	o.endpoint = srv.URL
	o.revision = shaA
	c := newClient(o, t.TempDir())
	if err := c.ensureMetadata(context.Background()); err != nil {
		t.Fatalf("ensureMetadata: %v", err)
	}
	if c.pinned() != shaA {
		t.Errorf("pin = %q, want the requested %q", c.pinned(), shaA)
	}
}

// The endpoint is a closed port, so the fetch fails at the transport level.
func TestEnsureMetadataFallsBackToCache(t *testing.T) {
	dir := t.TempDir()
	o := testOptions()
	o.endpoint = "http://127.0.0.1:1"
	c := newClient(o, dir)

	seed := newMetadataCache(o, gpt2Body(shaA), time.Now().UTC().Add(-26*time.Hour))
	data, err := json.Marshal(seed)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "repo_metadata.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := c.ensureMetadata(context.Background()); err != nil {
		t.Fatalf("unreachable endpoint with a valid cache must not fail: %v", err)
	}
	if c.pinned() != shaA {
		t.Errorf("pin = %q, want the cached %q", c.pinned(), shaA)
	}
}

func TestEnsureMetadataCacheFingerprintMismatch(t *testing.T) {
	dir := t.TempDir()
	o := testOptions()
	o.endpoint = "http://127.0.0.1:1"

	// The cache was written for main; a --revision v2 run must not use it.
	seed := newMetadataCache(o, gpt2Body(shaA), time.Now().UTC())
	data, _ := json.Marshal(seed)
	if err := os.WriteFile(filepath.Join(dir, "repo_metadata.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}

	o2 := *o
	o2.revision = "v2"
	c := newClient(&o2, dir)
	err := c.ensureMetadata(context.Background())
	if err == nil {
		t.Fatal("expected the unreachable endpoint to fail when the cache does not match")
	}
	if c.pinned() != "" {
		t.Errorf("a mismatched cache must not pin the run, pinned %q", c.pinned())
	}
}

func TestEnsureMetadataNoCacheNoEndpoint(t *testing.T) {
	c := newClient(&options{
		repoID:   "openai-community/gpt2",
		revision: "main",
		endpoint: "http://127.0.0.1:1",
	}, t.TempDir())
	if err := c.ensureMetadata(context.Background()); err == nil {
		t.Fatal("unreachable endpoint without a cache must fail")
	}
}

func TestEnsureMetadataGatedFromCache(t *testing.T) {
	dir := t.TempDir()
	o := testOptions()
	o.endpoint = "http://127.0.0.1:1"

	gated := []byte(`{"id":"meta-llama/Llama-2-7b","gated":true,"sha":"` + shaA + `"}`)
	seed := newMetadataCache(o, gated, time.Now().UTC())
	data, _ := json.Marshal(seed)
	if err := os.WriteFile(filepath.Join(dir, "repo_metadata.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}

	c := newClient(o, dir)
	err := c.ensureMetadata(context.Background())
	if err == nil || !strings.Contains(err.Error(), "requires authentication") {
		t.Fatalf("the cached gated answer must still be enforced, got %v", err)
	}
}

func TestManifestReuseCommitFingerprint(t *testing.T) {
	o := testOptions()
	m := &manifest{
		RepoID:   o.repoID,
		Revision: o.revision,
		Endpoint: o.endpoint,
		Commit:   shaA,
	}
	if !m.matches(o, shaA) {
		t.Error("same commit must be reusable")
	}
	if m.matches(o, shaB) {
		t.Error("a different resolved commit must force a re-walk")
	}
	if m.matches(o, "") {
		t.Error("an unpinned run must not reuse a pinned manifest")
	}

	// Additive field: a manifest written before "commit" existed (or by an older
	// zen-hf) is still reusable by a run that is likewise unpinned.
	old := *m
	old.Commit = ""
	if !old.matches(o, "") {
		t.Error("a legacy manifest must be reusable while unpinned")
	}
	if old.matches(o, shaA) {
		t.Error("a legacy manifest must not be reused once the run is pinned")
	}

	// The JSON stays readable for older zen-hf: existing field names untouched.
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"repo_id"`, `"revision"`, `"endpoint"`, `"dataset"`, `"auth_set"`, `"files"`} {
		if !strings.Contains(string(data), key) {
			t.Errorf("manifest JSON lost %s: %s", key, data)
		}
	}
	if !strings.Contains(string(data), `"commit"`) {
		t.Errorf("manifest JSON must carry the commit: %s", data)
	}
}

func TestLoadOrWalkRewalksOnCommitChange(t *testing.T) {
	dir := t.TempDir()
	o := testOptions()
	c := newClient(o, dir)
	m := &manifest{RepoID: o.repoID, Revision: o.revision, Endpoint: o.endpoint, Commit: shaA,
		Files: []manifestFile{{Path: "config.json", Size: 10}}}
	if err := c.saveManifest(m); err != nil {
		t.Fatal(err)
	}

	// Unpinned run: the recorded commit does not match "" -> re-walk. The walk
	// itself would hit the network, so we only assert the reuse decision here.
	if m.matches(o, "") {
		t.Fatal("commit drift must invalidate the cached listing")
	}
	c.setCommit(shaA)
	if !m.matches(c.opts, c.pinned()) {
		t.Fatal("same commit + same options must be reusable")
	}
}

// --- WP5 findings 3, 12 and 5 ---------------------------------------------------------

// Finding 3: patchSize used to write c.manifest.Files[i].Size with no lock at all while
// another worker's saveManifest was marshalling the very same slice. Under -race this is a
// data race; without it, the total drifts, because the old code also never healed
// manifest.TotalSize (finding 12).
func TestPatchSizeIsSerialisedWithSaveManifest(t *testing.T) {
	dir := t.TempDir()
	c := newClient(testOptions(), dir)
	c.manifest = &manifest{
		Files:      []manifestFile{{Path: "a.bin", Size: 1000}, {Path: "b.bin", Size: 2000}},
		TotalFiles: 2,
		TotalSize:  3000,
	}
	const steps = 40
	var wg sync.WaitGroup
	for _, f := range []struct {
		path string
		base int64
	}{{"a.bin", 1000}, {"b.bin", 2000}} {
		wg.Add(1)
		go func(path string, base int64) {
			defer wg.Done()
			for i := 1; i <= steps; i++ {
				c.patchSize(path, base+int64(i*10))
			}
		}(f.path, f.base)
	}
	// A third worker rewrites the whole manifest on every loop, exactly as a *second*
	// file's patchSize does: this is the marshalling that raced the mutation.
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			select {
			case <-stop:
				return
			default:
			}
			_ = c.saveManifest(c.manifest)
		}
		close(stop)
	}()
	wg.Wait()

	wantA, wantB := int64(1000+steps*10), int64(2000+steps*10)
	if got := c.manifest.Files[0].Size; got != wantA {
		t.Errorf("a.bin size = %d, want %d", got, wantA)
	}
	if got := c.manifest.Files[1].Size; got != wantB {
		t.Errorf("b.bin size = %d, want %d", got, wantB)
	}
	if got := c.manifest.TotalSize; got != wantA+wantB {
		t.Errorf("manifest.TotalSize = %d, want %d (finding 12 heals it with the entry)", got, wantA+wantB)
	}
	// Whatever is on disk must be a whole, parseable snapshot with a healed total.
	if err := c.saveManifest(c.manifest); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	saved := &manifest{}
	if err := json.Unmarshal(raw, saved); err != nil {
		t.Fatalf("manifest.json is not valid JSON: %v", err)
	}
	if saved.TotalSize != wantA+wantB {
		t.Errorf("manifest.json total = %d, want %d", saved.TotalSize, wantA+wantB)
	}
	for i, want := range []int64{wantA, wantB} {
		if saved.Files[i].Size != want {
			t.Errorf("manifest.json file %d = %d, want %d", i, saved.Files[i].Size, want)
		}
	}
}

// Finding 5: the metadata request must be scoped to the revision the run asked for —
// including when that name is "main", which is exactly the case the old condition
// skipped, leaving the pin on the default branch while the listing came from `main`.
func TestFetchMetadataIsScopedToTheRequestedRevision(t *testing.T) {
	for _, rev := range []string{"main", "v2", "5_0", "refs/pr/3"} {
		var mu sync.Mutex
		var got []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			got = append(got, r.URL.RequestURI())
			mu.Unlock()
			fmt.Fprintf(w, `{"gated":false,"sha":%q}`, shaA)
		}))
		o := testOptions()
		o.endpoint = srv.URL
		o.revision = rev
		c := newClient(o, t.TempDir())
		if err := c.ensureMetadata(context.Background()); err != nil {
			srv.Close()
			t.Fatalf("revision %q: ensureMetadata: %v", rev, err)
		}
		want := "/api/models/openai-community/gpt2/revision/" + rev + "?blobs=true"
		mu.Lock()
		paths := append([]string(nil), got...)
		mu.Unlock()
		srv.Close()
		if len(paths) != 1 || paths[0] != want {
			t.Errorf("revision %q: requests = %q, want exactly %q", rev, paths, want)
		}
		if c.pinned() != shaA {
			t.Errorf("revision %q: pin = %q, want %q", rev, c.pinned(), shaA)
		}
	}
}

// A mirror without the /revision/ form gets one retry of the unscoped path; a transient
// failure does not (it falls through to the cached copy instead), and two refusals stay an
// error rather than an infinite retry ladder.
func TestFetchMetadataUnscopedRetry(t *testing.T) {
	cases := []struct {
		name         string
		scopedStatus int
		plainStatus  int
		wantPaths    []string
		wantErr      bool
		wantPin      string
	}{
		{
			// The unscoped body describes the default branch, so its sha must NOT become
			// the pin: a typo in --revision has to fail in the listing, not silently
			// download the default branch's tree.
			name: "404 scoped, plain answers", scopedStatus: 404, plainStatus: 200,
			wantPaths: []string{"/revision/v2?blobs=true", "?blobs=true"}, wantPin: "",
		},
		{
			name: "503 scoped is transient, no retry", scopedStatus: 503, plainStatus: 200,
			wantPaths: []string{"/revision/v2?blobs=true"}, wantErr: true,
		},
		{
			name: "both refuse", scopedStatus: 404, plainStatus: 404,
			wantPaths: []string{"/revision/v2?blobs=true", "?blobs=true"}, wantErr: true,
		},
	}
	const base = "/api/models/openai-community/gpt2"
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var mu sync.Mutex
			var got []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				got = append(got, strings.TrimPrefix(r.URL.Path, base)+"?"+r.URL.RawQuery)
				mu.Unlock()
				if strings.Contains(r.URL.Path, "/revision/") {
					w.WriteHeader(c.scopedStatus)
					fmt.Fprint(w, "no such revision path")
					return
				}
				if c.plainStatus != 200 {
					w.WriteHeader(c.plainStatus)
					fmt.Fprint(w, "no")
					return
				}
				fmt.Fprintf(w, `{"gated":false,"sha":%q}`, shaA)
			}))
			defer srv.Close()
			o := testOptions()
			o.endpoint = srv.URL
			o.revision = "v2"
			cl := newClient(o, t.TempDir())
			err := cl.ensureMetadata(context.Background())
			mu.Lock()
			paths := append([]string(nil), got...)
			mu.Unlock()
			if c.wantErr {
				if err == nil {
					t.Fatal("expected the run to fail")
				}
			} else if err != nil {
				t.Fatalf("ensureMetadata: %v", err)
			}
			if !reflect.DeepEqual(paths, c.wantPaths) {
				t.Errorf("requests = %q, want %q", paths, c.wantPaths)
			}
			if cl.pinned() != c.wantPin {
				t.Errorf("pin = %q, want %q", cl.pinned(), c.wantPin)
			}
		})
	}
}

// An unscoped metadata body describes the repo's default branch. It may answer the
// gated check, but making it the pin would turn a typo in --revision into a silent
// download of the default branch: the run has to fail in the listing instead, so the
// revision name must stay in every URL and the envelope must remember that its sha is
// not attributable to the requested revision.
func TestUnscopedMetadataNeverBecomesThePin(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/revision/") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		fmt.Fprintf(w, `{"gated":false,"sha":%q}`, shaA)
	}))
	defer srv.Close()

	dir := t.TempDir()
	o := testOptions()
	o.endpoint = srv.URL
	o.revision = "nosuchbranch"
	c := newClient(o, dir)
	if err := c.ensureMetadata(context.Background()); err != nil {
		t.Fatalf("ensureMetadata: %v", err)
	}
	if c.pinned() != "" {
		t.Errorf("an unscoped sha must not pin the run, pinned %q", c.pinned())
	}
	if got := c.apiRevision(); got != "nosuchbranch" {
		t.Errorf("apiRevision = %q, want the name so the listing can fail for it", got)
	}
	data, err := os.ReadFile(filepath.Join(dir, "repo_metadata.json"))
	if err != nil {
		t.Fatal(err)
	}
	var mc metadataCache
	if err := json.Unmarshal(data, &mc); err != nil {
		t.Fatal(err)
	}
	if !mc.Unscoped {
		t.Error("the envelope must record that its sha belongs to the default branch")
	}
}

// The same rule through the cached fallback: an envelope marked unscoped must not pin a
// later run that cannot reach the endpoint, even though its gated check is still usable.
func TestCachedUnscopedEnvelopeDoesNotPin(t *testing.T) {
	dir := t.TempDir()
	o := testOptions()
	o.endpoint = "http://127.0.0.1:1"
	o.revision = "nosuchbranch"

	seed := newMetadataCacheScoped(o, gpt2Body(shaA), time.Now().UTC(), true)
	data, _ := json.Marshal(seed)
	if err := os.WriteFile(filepath.Join(dir, "repo_metadata.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}

	c := newClient(o, dir)
	if err := c.ensureMetadata(context.Background()); err != nil {
		t.Fatalf("the cached body is still good for the gated check: %v", err)
	}
	if c.pinned() != "" {
		t.Errorf("a cached unscoped sha must not pin the run, pinned %q", c.pinned())
	}
	if got := c.apiRevision(); got != "nosuchbranch" {
		t.Errorf("apiRevision = %q, want the requested name", got)
	}
}
