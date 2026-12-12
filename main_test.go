package main

// End-to-end tests for the whole CLI path (WP4b): a fake repo that speaks metadata,
// treesize, tree, /resolve/ and the CDN, driven through download() itself, so --dry-run
// and --force are tested as the user experiences them — including the lines they print,
// the requests they make (or must not make) and the files they leave on disk.

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// repoHub is the fake endpoint. Regular files are served straight from /resolve/ with the
// quoted git-blob-sha1 ETag the real Hub uses; files marked LFS answer X-Linked-Etag with
// their sha256 and redirect to /cdn/, which is how HF serves big objects. Both identities
// therefore go through the real verification code.
type repoHub struct {
	t      *testing.T
	srv    *httptest.Server
	commit string
	files  map[string][]byte
	lfs    map[string]bool
	// plainSHA1 makes the identity headers answer a *plain* sha1 of the content for
	// regular files instead of the git blob sha1. That is the mirror behaviour WP6/1 is
	// about: a well-formed 40-hex ETag every regular file "fails" to match, which used to
	// make --verify=all delete the whole repository and then be unable to re-verify it.
	plainSHA1 bool
	// rejectRanges answers every /resolve/ probe with 416 no matter what it was asked,
	// which is how a strict server treats `bytes=0-0` on an empty object (WP6/10).
	rejectRanges bool

	mu       sync.Mutex
	probes   map[string]int // identity/content requests per repo path (resolve + cdn)
	resolves map[string]int // /resolve/ requests per repo path
	ranges   map[string][]string
	apis     []string
	uas      []string
	authSeen []string
}

func newRepoHub(t *testing.T, files map[string][]byte, lfs map[string]bool) *repoHub {
	t.Helper()
	h := &repoHub{
		t: t, commit: shaA, files: files, lfs: lfs,
		probes: map[string]int{}, resolves: map[string]int{}, ranges: map[string][]string{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/", h.serveAPI)
	mux.HandleFunc("/cdn/", h.serveCDN)
	mux.HandleFunc("/", h.serveResolve)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	h.srv = srv
	return h
}

func (h *repoHub) note(r *http.Request) {
	h.mu.Lock()
	h.uas = append(h.uas, r.Header.Get("User-Agent"))
	h.authSeen = append(h.authSeen, r.Header.Get("Authorization"))
	h.mu.Unlock()
}

func (h *repoHub) counts() (probes, resolves int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, n := range h.probes {
		probes += n
	}
	for _, n := range h.resolves {
		resolves += n
	}
	return probes, resolves
}

func (h *repoHub) probeCount(path string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.probes[path]
}

func (h *repoHub) apiRequests() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.apis...)
}

func (h *repoHub) userAgents() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.uas...)
}

func (h *repoHub) totalSize() int64 {
	var n int64
	for _, b := range h.files {
		n += int64(len(b))
	}
	return n
}

// gitBlobSHA is the identity HF answers for a regular (non-LFS) blob.
func gitBlobSHA(data []byte) string {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", len(data))
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

// plainSHA1Hex is sha1(content) with no git blob header — what a non-git mirror reports.
func plainSHA1Hex(data []byte) string {
	sum := sha1.Sum(data)
	return hex.EncodeToString(sum[:])
}

// rangeHeadersOf returns the Range headers this hub saw on the probes for one path.
func (h *repoHub) rangeHeadersOf(path string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.ranges[path]...)
}

func (h *repoHub) serveAPI(w http.ResponseWriter, r *http.Request) {
	h.note(r)
	h.mu.Lock()
	h.apis = append(h.apis, r.URL.Path+"?"+r.URL.RawQuery)
	h.mu.Unlock()
	switch {
	case strings.Contains(r.URL.Path, "/treesize/"):
		fmt.Fprintf(w, `{"size":%d}`, h.totalSize())
	case strings.Contains(r.URL.Path, "/tree/"):
		var entries []treeEntry
		for p, b := range h.files {
			entries = append(entries, treeEntry{Type: "file", Path: p, Size: int64(len(b))})
		}
		_ = json.NewEncoder(w).Encode(entries)
	default: // repo metadata
		fmt.Fprintf(w, `{"id":"test/repo","gated":false,"sha":%q}`, h.commit)
	}
}

// identityHeaders stamps the two identity headers a real endpoint would: the quoted
// git-blob-sha1 ETag for a regular file, the bare sha256 X-Linked-Etag for an LFS one.
func (h *repoHub) identityHeaders(w http.ResponseWriter, path string, data []byte) bool {
	w.Header().Set("X-Repo-Commit", h.commit)
	if h.lfs[path] {
		sum := sha256.Sum256(data)
		w.Header().Set("X-Linked-Etag", hex.EncodeToString(sum[:]))
		w.Header().Set("X-Linked-Size", strconv.Itoa(len(data)))
		return true // the caller redirects to the CDN, like HF does for LFS objects
	}
	if h.plainSHA1 {
		w.Header().Set("ETag", `"`+plainSHA1Hex(data)+`"`)
		return false
	}
	w.Header().Set("ETag", `"`+gitBlobSHA(data)+`"`)
	return false
}

// repoPath turns both URL shapes back into the repo path.
func repoPath(urlPath string) string {
	if p, ok := strings.CutPrefix(urlPath, "/cdn/"); ok {
		return p
	}
	if _, rest, ok := strings.Cut(urlPath, "/resolve/"); ok {
		if _, file, ok := strings.Cut(rest, "/"); ok {
			return file
		}
	}
	return ""
}

func (h *repoHub) serveResolve(w http.ResponseWriter, r *http.Request) {
	path := repoPath(r.URL.Path)
	h.note(r)
	data, ok := h.files[path]
	if !ok || path == "" {
		http.NotFound(w, r)
		return
	}
	h.mu.Lock()
	h.probes[path]++
	h.resolves[path]++
	h.ranges[path] = append(h.ranges[path], r.Header.Get("Range"))
	strict := h.rejectRanges
	h.mu.Unlock()
	if strict {
		// A server that refuses the byte range outright (WP6/10's strict mirror).
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}

	lfs := h.identityHeaders(w, path, data)
	if lfs {
		w.Header().Set("Location", "/cdn/"+path)
		w.WriteHeader(http.StatusFound)
		return
	}
	serveRange(w, r, data)
}

func (h *repoHub) serveCDN(w http.ResponseWriter, r *http.Request) {
	path := repoPath(r.URL.Path)
	h.note(r)
	data, ok := h.files[path]
	if !ok {
		http.NotFound(w, r)
		return
	}
	h.mu.Lock()
	h.probes[path]++
	h.mu.Unlock()
	serveRange(w, r, data)
}

// serveRange answers a ranged request properly (206 + Content-Range), so the engine's
// segment path, not the "server ignored Range" fallback, is what runs.
func serveRange(w http.ResponseWriter, r *http.Request, data []byte) {
	if rg := r.Header.Get("Range"); rg != "" {
		lo, hi, ok := parseTestRange(rg, int64(len(data)))
		if !ok {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		body := data[lo : hi+1]
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", lo, hi, len(data)))
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusPartialContent)
		w.Write(body)
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Write(data)
}

// testEnv isolates the process state download() reads from: no ambient token, no HOME
// token file, no rate limit, and a directory to work in.
func testEnv(t *testing.T) string {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("HF_TOKEN", "")
	t.Setenv("HF_TOKEN_PATH", "")
	t.Setenv("HF_HOME", "")
	t.Setenv("ZENHF_LIMIT_RATE", "")
	t.Setenv("HFD_LIMIT_RATE", "")
	t.Setenv("NO_COLOR", "")
	t.Setenv("ZENHF_DEBUG", "")
	return t.TempDir()
}

func (h *repoHub) options(dir string) *options {
	return &options{
		repoID:     "test/repo",
		revision:   "main",
		endpoint:   h.srv.URL,
		localDir:   dir,
		threads:    2,
		concurrent: 2,
	}
}

// seedComplete writes a file the size check will accept, with the given content.
func seedComplete(t *testing.T, dir, path string, content []byte) string {
	t.Helper()
	fp := filepath.Join(dir, filepath.FromSlash(path))
	if err := os.MkdirAll(filepath.Dir(fp), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fp, content, 0o644); err != nil {
		t.Fatal(err)
	}
	return fp
}

func listDir(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		out = append(out, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// --dry-run must show the plan and stop: the listing APIs run, no file is fetched, and
// nothing on disk changes — not the completed file, not the .part, and not a new one.
func TestDryRunPlansAndWritesNothing(t *testing.T) {
	dir := testEnv(t)
	files := map[string][]byte{
		"a.json": testBody(1000),
		"b.json": testBody(2000),
		"c.bin":  testBody(3000),
	}
	h := newRepoHub(t, files, map[string]bool{"c.bin": true})

	// b.json is already there and correct; c.bin has 1000 of its 3000 bytes in a .part.
	done := seedComplete(t, dir, "b.json", files["b.json"])
	partial := filepath.Join(dir, "c.bin.part")
	if err := os.WriteFile(partial, files["c.bin"][:1000], 0o644); err != nil {
		t.Fatal(err)
	}
	writeSidecar(t, partial+".json", sidecar{
		Version: sidecarVersion, Commit: shaA, Size: 3000,
		Segs: []segState{{Start: 0, End: 2999, Done: 1000}},
	})
	before := listDir(t, dir)
	// The state directory is created by the listing itself, which every run does; the
	// point of the assertion is that the dry run adds nothing else and changes nothing.
	ignoreState := func(names []string) []string {
		var out []string
		for _, n := range names {
			if !strings.HasPrefix(n, stateDirName+"/") {
				out = append(out, n)
			}
		}
		return out
	}

	o := h.options(dir)
	o.dryRun = true
	var code int
	out := captureStdout(t, func() { code = download(o) })

	if code != 0 {
		t.Fatalf("--dry-run exit code = %d, want 0\n%s", code, out)
	}
	probes, resolves := h.counts()
	if probes != 0 || resolves != 0 {
		t.Errorf("a dry run made %d content requests (%d resolves), want none", probes, resolves)
	}
	if len(h.apiRequests()) == 0 {
		t.Error("a dry run must still resolve the revision and list the files")
	}
	for _, want := range []string{
		"will download", "already done", "resuming", "total", "bandwidth cap", "free space",
		"a.json", "c.bin", // pending
		"test/repo@" + shortSHA(shaA), "(revision main)",
		"->  " + dir,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the plan does not mention %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "b.json") {
		t.Errorf("an already-complete file should not be listed as pending:\n%s", out)
	}

	after := ignoreState(listDir(t, dir))
	before = ignoreState(before)
	if strings.Join(after, ",") != strings.Join(before, ",") {
		t.Errorf("the dry run changed the tree:\nbefore %v\nafter  %v", before, after)
	}
	if got := readOrDie(t, done); string(got) != string(files["b.json"]) {
		t.Error("the completed file was modified")
	}
	if st, err := os.Stat(partial); err != nil || st.Size() != 1000 {
		t.Errorf("the .part was touched: %v, %v", st, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "a.json")); !os.IsNotExist(err) {
		t.Error("a pending file was created by the dry run")
	}
}

// --force + --dry-run: name what would go, and leave it alone.
func TestDryRunForceReportsDiscardsWithoutDeleting(t *testing.T) {
	dir := testEnv(t)
	files := map[string][]byte{"a.json": testBody(1000), "b.json": testBody(2000)}
	h := newRepoHub(t, files, nil)
	done := seedComplete(t, dir, "b.json", files["b.json"])

	o := h.options(dir)
	o.dryRun = true
	o.force = true
	var code int
	out := captureStdout(t, func() { code = download(o) })

	if code != 0 {
		t.Fatalf("exit code = %d, want 0\n%s", code, out)
	}
	if !strings.Contains(out, "--force would discard 1 file (2.00KB)") {
		t.Errorf("the plan does not report the discard:\n%s", out)
	}
	if _, err := os.Stat(done); err != nil {
		t.Errorf("a dry run deleted the file: %v", err)
	}
	if probes, _ := h.counts(); probes != 0 {
		t.Errorf("a forced dry run fetched %d objects, want 0", probes)
	}
	// With force on, the size-matched file is counted as work to do, not as done.
	if !strings.Contains(out, "will download   2 files") {
		t.Errorf("with --force both files should be pending:\n%s", out)
	}
	if strings.Contains(out, "already done   1 file") {
		t.Errorf("--force must not count the discarded file as done:\n%s", out)
	}
}

// --force for real: the size-matched file goes away and comes back from the endpoint,
// and the bookkeeping of a file that is not in the listing is never touched.
func TestForceRefetchesASizeMatchedFile(t *testing.T) {
	dir := testEnv(t)
	files := map[string][]byte{"a.json": testBody(1000), "b.json": testBody(2000)}
	h := newRepoHub(t, files, nil)
	wrong := make([]byte, len(files["b.json"])) // right length, wrong content
	copy(wrong, "not what the repo has")
	done := seedComplete(t, dir, "b.json", wrong)
	keep := seedComplete(t, dir, "unlisted.txt", []byte("mine"))

	o := h.options(dir)
	o.force = true
	var code int
	out := captureStdout(t, func() { code = download(o) })

	if code != 0 {
		t.Fatalf("exit code = %d, want 0\n%s", code, out)
	}
	if !strings.Contains(out, "--force discarding 1 file (2.00KB)") {
		t.Errorf("the discard was not announced:\n%s", out)
	}
	if got := readOrDie(t, done); string(got) != string(files["b.json"]) {
		t.Error("the size-matched file was not re-fetched")
	}
	if h.probeCount("b.json") == 0 {
		t.Error("no request was made for the forced file")
	}
	if got := readOrDie(t, keep); string(got) != "mine" {
		t.Error("--force touched a file the listing does not name")
	}
	// The run verified what it wrote, and says so: both files carry a usable identity.
	if !strings.Contains(out, "verified 2 files · 0 corrected · 0 unverifiable") {
		t.Errorf("the verification summary is missing:\n%s", out)
	}
}

// --verify=all is the audit of the "already complete by size" fast path (WP5/7): a file of
// the right length and the wrong content is named, deleted and re-fetched in the same
// run. Without --verify=all the same file is trusted, which is the hole being closed.
func TestVerifyAllAuditsTheSkipPath(t *testing.T) {
	dir := testEnv(t)
	files := map[string][]byte{"a.json": testBody(1000), "b.json": testBody(2000)}
	h := newRepoHub(t, files, nil)
	wrong := make([]byte, len(files["b.json"]))
	copy(wrong, "corrupt by an older tool")
	done := seedComplete(t, dir, "b.json", wrong)

	o := h.options(dir)
	o.verify = verifyAll
	var code int
	out := captureStdout(t, func() { code = download(o) })
	if code != 0 {
		t.Fatalf("exit code = %d, want 0\n%s", code, out)
	}
	if !strings.Contains(out, "--verify=all: b.json: checksum mismatch (want ") {
		t.Errorf("the audit did not name the bad file:\n%s", out)
	}
	if got := readOrDie(t, done); string(got) != string(files["b.json"]) {
		t.Error("the audited file was not re-fetched")
	}
	if h.probeCount("b.json") < 2 {
		t.Errorf("b.json got %d requests, want the audit probe plus the re-download", h.probeCount("b.json"))
	}
	// a.json was verified and kept, b.json verified after the re-download — and the run
	// must say out loud that it found something wrong and healed it (WP6/8).
	if !strings.Contains(out, "verified 2 files · 1 corrected · 0 unverifiable (healed: b.json)") {
		t.Errorf("the audit did not report the correction:\n%s", out)
	}
	// Nothing was deleted to make the point: the bad copy was replaced by a rename once
	// the fresh bytes had hashed clean (WP6/1), and no scratch or `.corrupt` name is left.
	for _, n := range listDir(t, dir) {
		if strings.HasPrefix(n, stateDirName+"/") {
			continue
		}
		if strings.HasSuffix(n, ".part") || strings.HasSuffix(n, ".part.json") || strings.HasSuffix(n, ".corrupt") {
			t.Errorf("the audit run left %s behind", n)
		}
	}

	// The same state with the default mode: the size match is trusted, no request at all.
	dir2 := testEnv(t)
	h2 := newRepoHub(t, files, nil)
	seedComplete(t, dir2, "b.json", wrong)
	o2 := h2.options(dir2)
	var code2 int
	out2 := captureStdout(t, func() { code2 = download(o2) })
	if code2 != 0 {
		t.Errorf("exit code %d\n%s", code2, out2)
	}
	if h2.probeCount("b.json") != 0 {
		t.Error("--verify=new should not re-hash a file it did not write")
	}
	if strings.Contains(out2, "mismatch") {
		t.Errorf("the default mode must not audit the skip path:\n%s", out2)
	}
	if got := readOrDie(t, filepath.Join(dir2, "b.json")); string(got) != string(wrong) {
		t.Error("the default mode replaced a file it only looked at by size")
	}
}

// A plain run of the whole path: every file lands, verified against the identity the
// endpoint advertised, and the second run has nothing to do.
func TestRunThenUpToDate(t *testing.T) {
	dir := testEnv(t)
	files := map[string][]byte{
		"config.json":    testBody(700),  // regular: git blob sha1 ETag
		"weights/00.bin": testBody(5000), // LFS: sha256 X-Linked-Etag
		"sub/other.json": testBody(1200), // regular, in a subdirectory
	}
	h := newRepoHub(t, files, map[string]bool{"weights/00.bin": true})

	o := h.options(dir)
	var code int
	out := captureStdout(t, func() { code = download(o) })
	if code != 0 {
		t.Fatalf("first run exited %d\n%s", code, out)
	}
	for p, want := range files {
		got := readOrDie(t, filepath.Join(dir, filepath.FromSlash(p)))
		if string(got) != string(want) {
			t.Errorf("%s is not the served content", p)
		}
	}
	if !strings.Contains(out, "verified 3 files · 0 corrected · 0 unverifiable") {
		t.Errorf("verification summary missing:\n%s", out)
	}
	for _, ua := range h.userAgents() {
		if ua != userAgent {
			t.Errorf("a request carried User-Agent %q, want %q", ua, userAgent)
		}
	}

	// Second run: everything is complete, so nothing is requested and it says so.
	var code2 int
	out2 := captureStdout(t, func() { code2 = download(h.options(dir)) })
	if code2 != 0 {
		t.Errorf("second run exited %d\n%s", code2, out2)
	}
	if !strings.Contains(out2, "Up to date. 3 files in "+dir) {
		t.Errorf("the second run did not recognize the cache:\n%s", out2)
	}
	if !strings.Contains(out2, "@"+shortSHA(shaA)) {
		t.Errorf("the Up to date line should name the pinned commit:\n%s", out2)
	}
}
