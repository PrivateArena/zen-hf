package main

// Content verification tests (WP4). Two kinds: the known vectors that pin the mapping
// from an identity header to a digest (including the live-verified gpt2 config.json case,
// whose ETag *is* its git blob sha1), and the engine behaviour around a mismatch — one
// re-download, never two, and never a rename.

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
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

// gpt2ConfigB64 is the exact 665-byte body of https://huggingface.co/gpt2/resolve/main/config.json,
// and gpt2ConfigEtag is the ETag header HF answers for it (quoted, as stored).
// Verified against `git hash-object` on the same bytes: the two agree, which is the whole
// basis for classifying a 40-hex etag as a git blob sha1.
const (
	gpt2ConfigB64  = "ewogICJhY3RpdmF0aW9uX2Z1bmN0aW9uIjogImdlbHVfbmV3IiwKICAiYXJjaGl0ZWN0dXJlcyI6IFsKICAgICJHUFQyTE1IZWFkTW9kZWwiCiAgXSwKICAiYXR0bl9wZHJvcCI6IDAuMSwKICAiYm9zX3Rva2VuX2lkIjogNTAyNTYsCiAgImVtYmRfcGRyb3AiOiAwLjEsCiAgImVvc190b2tlbl9pZCI6IDUwMjU2LAogICJpbml0aWFsaXplcl9yYW5nZSI6IDAuMDIsCiAgImxheWVyX25vcm1fZXBzaWxvbiI6IDFlLTA1LAogICJtb2RlbF90eXBlIjogImdwdDIiLAogICJuX2N0eCI6IDEwMjQsCiAgIm5fZW1iZCI6IDc2OCwKICAibl9oZWFkIjogMTIsCiAgIm5fbGF5ZXIiOiAxMiwKICAibl9wb3NpdGlvbnMiOiAxMDI0LAogICJyZXNpZF9wZHJvcCI6IDAuMSwKICAic3VtbWFyeV9hY3RpdmF0aW9uIjogbnVsbCwKICAic3VtbWFyeV9maXJzdF9kcm9wb3V0IjogMC4xLAogICJzdW1tYXJ5X3Byb2pfdG9fbGFiZWxzIjogdHJ1ZSwKICAic3VtbWFyeV90eXBlIjogImNsc19pbmRleCIsCiAgInN1bW1hcnlfdXNlX3Byb2oiOiB0cnVlLAogICJ0YXNrX3NwZWNpZmljX3BhcmFtcyI6IHsKICAgICJ0ZXh0LWdlbmVyYXRpb24iOiB7CiAgICAgICJkb19zYW1wbGUiOiB0cnVlLAogICAgICAibWF4X2xlbmd0aCI6IDUwCiAgICB9CiAgfSwKICAidm9jYWJfc2l6ZSI6IDUwMjU3Cn0="
	gpt2ConfigEtag = `"10c66461e4c109db5a2196bff4bb59be30396ed8"`
	gpt2ConfigSHA  = "10c66461e4c109db5a2196bff4bb59be30396ed8"
)

func TestExpectedHash(t *testing.T) {
	const sha40 = "0123456789abcdef0123456789abcdef01234567"
	const sha64 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	cases := []struct {
		name string
		etag string
		algo string
		hex  string
		ok   bool
	}{
		{"live gpt2 etag (quoted 40-hex)", gpt2ConfigEtag, "git", gpt2ConfigSHA, true},
		{"bare 40-hex", sha40, "git", sha40, true},
		{"bare 64-hex (LFS/Xet)", sha64, "sha256", sha64, true},
		{"uppercase 64-hex is lowered", strings.ToUpper(sha64), "sha256", sha64, true},
		{"weak validator", `W/"` + sha40 + `"`, "git", sha40, true},
		{"lowercase w/ prefix", `w/"` + sha64 + `"`, "sha256", sha64, true},
		{"surrounding spaces", "  " + sha40 + " ", "git", sha40, true},
		{"md5-length hex is not verifiable", "e3b0c44298fc1c149afbf4c8996fb924", "", "", false},
		{"non-hex 40 chars", strings.Repeat("z", 40), "", "", false},
		{"empty", "", "", "", false},
		{"just quotes", `""`, "", "", false},
		{"one quote char", `"`, "", "", false},
		{"opaque etag", `1-mock-abc`, "", "", false},
		{"41 hex", sha40 + "a", "", "", false},
		{"63 hex", sha64[:63], "", "", false},
	}
	for _, c := range cases {
		algo, hexStr, ok := expectedHash(c.etag)
		if ok != c.ok || algo != c.algo || hexStr != c.hex {
			t.Errorf("%s: expectedHash(%q) = (%q,%q,%v), want (%q,%q,%v)",
				c.name, c.etag, algo, hexStr, ok, c.algo, c.hex, c.ok)
		}
	}
}

// The known vector, end to end: the real gpt2 config.json body must hash to the ETag HF
// answers for it, through the same code the engine calls before it renames a file.
func TestHashFileGpt2ConfigBlobSHA(t *testing.T) {
	content, err := base64.StdEncoding.DecodeString(gpt2ConfigB64)
	if err != nil {
		t.Fatalf("embedded fixture is not valid base64: %v", err)
	}
	if len(content) != 665 {
		t.Fatalf("fixture is %d bytes, want the 665 of the live config.json", len(content))
	}
	// The same value computed independently of hashFile, so the vector cannot be
	// reproduced by the implementation of the thing it tests.
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", len(content))
	h.Write(content)
	if got := hex.EncodeToString(h.Sum(nil)); got != gpt2ConfigSHA {
		t.Fatalf("the reference git blob sha1 is %s, not the recorded %s", got, gpt2ConfigSHA)
	}

	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
	algo, want, ok := expectedHash(gpt2ConfigEtag)
	if !ok || algo != "git" {
		t.Fatalf("expectedHash(%q) = (%q,%v)", gpt2ConfigEtag, algo, ok)
	}
	got, err := hashFile(context.Background(), path, algo, int64(len(content)))
	if err != nil {
		t.Fatalf("hashFile: %v", err)
	}
	if got != want {
		t.Errorf("hashFile = %s, want %s", got, want)
	}
	// size < 0 means "whatever the file is", which must agree with the explicit size.
	got2, err := hashFile(context.Background(), path, algo, -1)
	if err != nil || got2 != want {
		t.Errorf("hashFile with an unknown size = %q, %v", got2, err)
	}
	// A wrong size in the blob header is a different digest: the prefix really is fed in.
	if wrong, err := hashFile(context.Background(), path, algo, 666); err != nil || wrong == want {
		t.Errorf("a blob header with the wrong size produced %q (%v)", wrong, err)
	}
}

func TestHashFileSha256(t *testing.T) {
	// Bigger than the 1 MiB streaming chunk, so the chunked loop is what produced this.
	data := make([]byte, 3<<20+12345)
	for i := range data {
		data[i] = byte(i*31 + i/97)
	}
	path := filepath.Join(t.TempDir(), "weights.bin")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	want := hex.EncodeToString(sum[:])
	got, err := hashFile(context.Background(), path, "sha256", int64(len(data)))
	if err != nil {
		t.Fatalf("hashFile: %v", err)
	}
	if got != want {
		t.Errorf("sha256 = %s, want %s", got, want)
	}
	// The 40-hex identity must not be computed as a plain sha1 of the file either:
	// an unknown algorithm is an error, never a silent fallback.
	if _, err := hashFile(context.Background(), path, "md5", -1); err == nil {
		t.Error("an unknown algorithm must not hash anything")
	}
	if _, err := hashFile(context.Background(), filepath.Join(t.TempDir(), "gone"), "sha256", 10); err == nil {
		t.Error("a missing file must be an error")
	}
}

func TestParseVerifyMode(t *testing.T) {
	for _, c := range []struct {
		in   string
		want string
		bad  bool
	}{
		{"", verifyNew, false},
		{"off", verifyOff, false},
		{"OFF", verifyOff, false},
		{" new ", verifyNew, false},
		{"all", verifyAll, false},
		{"everything", "", true},
	} {
		got, err := parseVerifyMode(c.in)
		if c.bad {
			if err == nil {
				t.Errorf("parseVerifyMode(%q) should be rejected, got %q", c.in, got)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("parseVerifyMode(%q) = %q, %v; want %q", c.in, got, err, c.want)
		}
	}
}

func TestVerifierCounting(t *testing.T) {
	dir := t.TempDir()
	data := testBody(1000)
	path := filepath.Join(dir, "f.bin")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	good := testEtagFor(data)

	// off: nothing is hashed, nothing is counted.
	off := newVerifier(verifyOff)
	if err := off.verify(context.Background(), path, good, int64(len(data))); err != nil {
		t.Fatalf("verify in off mode: %v", err)
	}
	if got := off.stats.checked.Load(); got != 0 {
		t.Errorf("off mode verified %d files", got)
	}
	if s := off.summary(); s != "" {
		t.Errorf("off mode has nothing to report, got %q", s)
	}

	// An etag with no hash is *unverifiable*, never a success.
	un := newVerifier(verifyNew)
	if err := un.verify(context.Background(), path, testEtag, int64(len(data))); err != nil {
		t.Fatalf("an unverifiable etag must not fail: %v", err)
	}
	if un.stats.checked.Load() != 0 || un.stats.unverifiable.Load() != 1 {
		t.Errorf("counters = checked %d, unverifiable %d; want 0 and 1",
			un.stats.checked.Load(), un.stats.unverifiable.Load())
	}
	if !strings.Contains(un.summary(), "verified 0 files · 0 corrected · 1 unverifiable") {
		t.Errorf("summary = %q", un.summary())
	}

	// A match counts once, with its bytes; a mismatch is a typed error naming both.
	v := newVerifier(verifyNew)
	if err := v.verify(context.Background(), path, good, int64(len(data))); err != nil {
		t.Fatalf("verify of matching content: %v", err)
	}
	if v.stats.checked.Load() != 1 || v.stats.bytes.Load() != int64(len(data)) {
		t.Errorf("after one good file: checked %d, bytes %d", v.stats.checked.Load(), v.stats.bytes.Load())
	}
	bad := strings.Repeat("0", 63) + "f" // a well-formed sha256 the file certainly is not
	err := v.verify(context.Background(), path, bad, int64(len(data)))
	var ce *checksumError
	if !asChecksum(err, &ce) {
		t.Fatalf("a mismatch must return a *checksumError, got %v", err)
	}
	if ce.want != bad || !strings.Contains(err.Error(), "checksum mismatch (want "+bad) {
		t.Errorf("error = %v, want it to name the expected digest", err)
	}
	if v.stats.checked.Load() != 1 || v.stats.mismatched.Load() != 1 {
		t.Errorf("a mismatch must not count as verified: checked %d, mismatched %d",
			v.stats.checked.Load(), v.stats.mismatched.Load())
	}
}

// asChecksum is errors.As for the concrete type, spelled out so the test fails loudly if
// the sentinel wiring (Unwrap) is ever dropped.
func asChecksum(err error, target **checksumError) bool {
	for err != nil {
		if ce, ok := err.(*checksumError); ok {
			*target = ce
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

// --- the mismatch path through the engine ---------------------------------------------

// corruptHub is a fake endpoint that can serve bytes which do not match the identity it
// advertises: the situation the WP4 check exists for (a bad mirror, a corrupted cache, a
// truncated object that still came out the right length).
type corruptHub struct {
	t    *testing.T
	srv  *httptest.Server
	good []byte
	bad  []byte // same length, different content

	mu       sync.Mutex
	bodyReqs int
	probes   int
	always   bool // false: only the first body request is served the bad bytes
	seenUA   []string
}

func newCorruptHub(t *testing.T, good, bad []byte, always bool) *corruptHub {
	h := &corruptHub{t: t, good: good, bad: bad, always: always}
	mux := http.NewServeMux()
	mux.HandleFunc("/cdn/", h.serveBody)
	mux.HandleFunc("/", h.serveResolve)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	h.srv = srv
	return h
}

func (h *corruptHub) current() []byte {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.bodyReqs == 0 || h.always {
		return h.bad
	}
	return h.good
}

func (h *corruptHub) counts() (bodies, probes int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.bodyReqs, h.probes
}

func (h *corruptHub) userAgents() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.seenUA...)
}

func (h *corruptHub) noteUA(r *http.Request) {
	h.mu.Lock()
	h.seenUA = append(h.seenUA, r.Header.Get("User-Agent"))
	h.mu.Unlock()
}

func (h *corruptHub) serveResolve(w http.ResponseWriter, r *http.Request) {
	h.noteUA(r)
	h.mu.Lock()
	h.probes++
	h.mu.Unlock()
	sum := sha256.Sum256(h.good)
	w.Header().Set("X-Repo-Commit", testCommit)
	w.Header().Set("X-Linked-Etag", hex.EncodeToString(sum[:])) // the identity of the *good* bytes
	w.Header().Set("X-Linked-Size", strconv.Itoa(len(h.good)))
	w.Header().Set("Location", "/cdn/"+testFile)
	w.WriteHeader(http.StatusFound)
}

func (h *corruptHub) serveBody(w http.ResponseWriter, r *http.Request) {
	h.noteUA(r)
	data := h.current()
	rg := r.Header.Get("Range")
	h.mu.Lock()
	h.bodyReqs++
	h.mu.Unlock()
	if rg != "" {
		lo, hi, ok := parseTestRange(rg, int64(len(data)))
		if !ok {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		total := len(data) // the whole object, not the slice about to be sent
		data = data[lo : hi+1]
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", lo, hi, total))
		w.WriteHeader(http.StatusPartialContent)
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Write(data)
}

func corruptDownloader(t *testing.T, h *corruptHub, size int64, mode string) *downloader {
	t.Helper()
	o := &options{
		repoID:     "test/repo",
		revision:   testCommit,
		endpoint:   h.srv.URL,
		threads:    1,
		concurrent: 1,
		verify:     mode,
	}
	c := newClient(o, t.TempDir())
	c.setCommit(testCommit)
	m := &manifest{TotalFiles: 1, TotalSize: size, Files: []manifestFile{{Path: testFile, Size: size}}}
	c.manifest = m
	return newDownloader(o, c, t.TempDir(), 0, m)
}

// A checksum mismatch is retried exactly once, from a clean slate, and the second attempt
// is what gets promoted.
func TestMismatchRedownloadsOnceThenSucceeds(t *testing.T) {
	good := testBody(2000)
	bad := testBody(2000)
	bad[10] ^= 0xff
	h := newCorruptHub(t, good, bad, false)
	d := corruptDownloader(t, h, int64(len(good)), verifyNew)

	out := captureStdout(t, func() {
		if err := d.downloadFile(context.Background(), d.manifest.Files[0]); err != nil {
			t.Errorf("the second attempt had the right bytes: %v", err)
		}
	})
	if !strings.Contains(out, "checksum mismatch (want ") {
		t.Errorf("the mismatch was never reported: %q", out)
	}
	bodies, probes := h.counts()
	if bodies != 2 {
		t.Errorf("body requests = %d, want exactly 2 (the original plus one re-download)", bodies)
	}
	if probes != 2 {
		t.Errorf("resolve requests = %d, want the retry to re-resolve once", probes)
	}
	final := filepath.Join(d.localDir, testFile)
	if got := readOrDie(t, final); !bytes.Equal(got, good) {
		t.Errorf("the promoted file is not the good content (first diff at %d)", firstDiff(got, good))
	}
	// The discard took the bookkeeping with it: nothing may survive a completed file.
	for _, suffix := range []string{".part", ".part.json", ".part.json.tmp"} {
		if _, err := os.Stat(final + suffix); !os.IsNotExist(err) {
			t.Errorf("%s survived the mismatch discard: %v", suffix, err)
		}
	}
	if got := d.verifier.stats.mismatched.Load(); got != 1 {
		t.Errorf("mismatched = %d, want 1", got)
	}
	if got := d.verifier.stats.checked.Load(); got != 1 {
		t.Errorf("checked = %d, want the file counted once (not twice for two attempts)", got)
	}
	// WP6/3: the discarded attempt transferred 2000 bytes and the retry transferred 2000
	// more, but only one of those is progress. doneBytes must land on the file size, not on
	// twice it.
	if got := d.progress.doneBytes.Load(); got != int64(len(good)) {
		t.Errorf("doneBytes = %d, want %d: the bytes of a discarded attempt must not stay credited",
			got, len(good))
	}
	if got := d.progress.resumedBytes.Load(); got != 0 {
		t.Errorf("resumedBytes = %d, want 0 (nothing was resumed in this run)", got)
	}
	if got := d.verifier.stats.corrected.Load(); got != 1 {
		t.Errorf("corrected = %d, want 1: the healed file belongs in the summary (WP6/8)", got)
	}
}

// The same rollback with a resumed prefix (WP6/3): the attempt that ends in a mismatch is
// thrown away together with the bytes it was built on, so neither half may stay credited.
func TestMismatchRollsBackResumedBytesToo(t *testing.T) {
	good := testBody(3000)
	bad := testBody(3000)
	bad[2500] ^= 0xff
	h := newCorruptHub(t, good, bad, false)
	d := corruptDownloader(t, h, int64(len(good)), verifyNew)
	// 1000 bytes genuinely on disk from an earlier run, with bookkeeping the engine trusts.
	seedSegmentedResume(t, d, good, 1000)

	if err := d.downloadFile(context.Background(), d.manifest.Files[0]); err != nil {
		t.Fatalf("the second attempt served the right bytes: %v", err)
	}
	if got := d.progress.doneBytes.Load(); got != int64(len(good)) {
		t.Errorf("doneBytes = %d, want %d", got, len(good))
	}
	// The 1000 resumed bytes were credited at open and rolled back when the attempt was
	// discarded; re-transferring them is this run's work, so nothing is left in the
	// "resumed" bucket at the end. That is what keeps the speed figure honest.
	if got := d.progress.resumedBytes.Load(); got != 0 {
		t.Errorf("resumedBytes = %d, want 0 after the resumed prefix was thrown away", got)
	}
	if got := readOrDie(t, filepath.Join(d.localDir, testFile)); !bytes.Equal(got, good) {
		t.Errorf("the promoted file is not the good content (first diff at %d)", firstDiff(got, good))
	}
	if got := d.verifier.stats.corrected.Load(); got != 1 {
		t.Errorf("corrected = %d, want 1", got)
	}
}

// Two mismatches: the file is not what the identity says it is, and looping on the user's
// bandwidth will not change that. Hard error naming the file and both hashes, no rename.
func TestSecondMismatchIsAFatalError(t *testing.T) {
	good := testBody(1500)
	bad := testBody(1500)
	bad[0] ^= 0xff
	h := newCorruptHub(t, good, bad, true)
	d := corruptDownloader(t, h, int64(len(good)), verifyNew)

	var err error
	out := captureStdout(t, func() { err = d.downloadFile(context.Background(), d.manifest.Files[0]) })
	if err == nil {
		t.Fatal("a file that mismatched twice must fail the run")
	}
	wantSum := sha256.Sum256(good)
	gotSum := sha256.Sum256(bad)
	for _, frag := range []string{
		testFile,
		"checksum mismatch",
		hex.EncodeToString(wantSum[:]),
		hex.EncodeToString(gotSum[:]),
	} {
		if !strings.Contains(err.Error(), frag) {
			t.Errorf("error %q does not name %q", err, frag)
		}
	}
	if n := strings.Count(out, "checksum mismatch (want "); n != 2 {
		t.Errorf("the mismatch was printed %d times, want one line per attempt", n)
	}
	bodies, _ := h.counts()
	if bodies != 2 {
		t.Errorf("body requests = %d, want the retry to be bounded at one extra attempt", bodies)
	}
	final := filepath.Join(d.localDir, testFile)
	if _, statErr := os.Stat(final); !os.IsNotExist(statErr) {
		t.Errorf("a twice-mismatching file was promoted (%v)", statErr)
	}
	if _, statErr := os.Stat(final + ".part"); !os.IsNotExist(statErr) {
		t.Errorf("the .part of the failed file was left behind")
	}
	if got := d.verifier.stats.mismatched.Load(); got != 2 {
		t.Errorf("mismatched = %d, want 2", got)
	}
}

// --verify=off means the mismatch is not looked for at all: no extra read, no extra
// attempt, and the file is promoted on the size/Σ Done gates alone.
func TestVerifyOffIgnoresTheMismatch(t *testing.T) {
	good := testBody(1000)
	bad := testBody(1000)
	bad[5] ^= 0xff
	h := newCorruptHub(t, good, bad, true)
	d := corruptDownloader(t, h, int64(len(good)), verifyOff)
	if err := d.downloadFile(context.Background(), d.manifest.Files[0]); err != nil {
		t.Fatalf("off mode must not judge the content: %v", err)
	}
	if bodies, _ := h.counts(); bodies != 1 {
		t.Errorf("body requests = %d, want one (no retry without verification)", bodies)
	}
	if got := readOrDie(t, filepath.Join(d.localDir, testFile)); !bytes.Equal(got, bad) {
		t.Error("off mode must still write what it received")
	}
	if got := d.verifier.stats.checked.Load(); got != 0 {
		t.Errorf("off mode verified %d files", got)
	}
}

// seedSegmentedResume leaves the disk in the state an interrupted run would: a .part with
// `done` real bytes and a sidecar whose per-segment accounting matches, using the segment
// layout the engine is about to compute (the plain seedResume helper writes a single
// segment, which a multi-segment run would rightly discard).
func seedSegmentedResume(t *testing.T, d *downloader, data []byte, done int64) {
	t.Helper()
	final, err := d.finalPath(testFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(final), 0o755); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, len(data))
	copy(buf, data[:done])
	if err := os.WriteFile(final+".part", buf, 0o644); err != nil {
		t.Fatal(err)
	}
	segs := computeSegments(int64(len(data)))
	left := done
	for i := range segs {
		want := segs[i].End - segs[i].Start + 1
		segs[i].Done = min(left, want)
		left -= segs[i].Done
	}
	writeSidecar(t, final+".part.json", sidecar{
		Version: sidecarVersion, Commit: testCommit, Etag: testEtagFor(data),
		Size: int64(len(data)), Segs: segs,
	})
}

// Requirement D2: a file is hashed exactly once per run, whatever the resume looked like.
// A resumed file whose segments arrive over several requests must not be hashed per
// segment, and a file that only needed the finalize pass must not be hashed twice either.
func TestEachFileIsHashedOnce(t *testing.T) {
	withSegmentSizes(t, 1000, 1000) // 3000 bytes -> three segments
	data := testBody(3000)
	cases := []struct {
		name  string
		seed  int64
		abort bool
	}{
		{"fresh, three segments", 0, true},
		{"resumed mid-file", 1500, false},
		{"already complete on disk", 3000, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHub(t, data, func(n int, _ string) reply {
				if c.abort && n == 1 {
					return reply{honorRange: true, writeBytes: 400} // forces a second attempt
				}
				return reply{honorRange: true}
			})
			d := h.downloader(t, int64(len(data)))
			if c.seed > 0 {
				seedSegmentedResume(t, d, data, c.seed)
			}
			if err := downloadOne(t, d); err != nil {
				t.Fatalf("downloadFile: %v", err)
			}
			if got := d.verifier.stats.checked.Load(); got != 1 {
				t.Errorf("verified %d times, want exactly 1 (one pass over the finished file)", got)
			}
			if got := d.verifier.stats.bytes.Load(); got != int64(len(data)) {
				t.Errorf("verified bytes = %d, want %d", got, len(data))
			}
			if got := readOrDie(t, filepath.Join(d.localDir, testFile)); !bytes.Equal(got, data) {
				t.Error("the file is not byte-exact")
			}
		})
	}
}
