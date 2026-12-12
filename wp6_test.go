package main

// Tests for WP6 — the second review pass. One cluster per row of the plan's table:
//
//	1  the --verify=all audit never deletes the file it is auditing
//	2  a hash is cancellable, and a cancelled hash decides nothing
//	5  --no-color is settled before the first print
//	6  a flag in the repo-id position is an error, not a repository named "--no-color"
//	7  a --force removal that fails is reported as that file's failure
//	8  the verification summary names the corrections it made
//	9  redaction is an allowlist, so a new cloud's signature parameter is covered by construction
//	10 an empty file is downloadable, and never probed with `Range: bytes=0-0`
//	11 the scratch names of a run avoid the `.part` names the repository itself lists
//	12 the second Ctrl+C leaves with 130, the code the README maps to "interrupted"

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// --- row 1: the audit must never empty the repository -----------------------------------

// The failure WP6/1 prevents: an endpoint whose 40-hex `ETag` is a plain sha1 of the
// content (a mirror, not git) makes *every* regular file look corrupt to an audit that
// expects a git blob sha1. Before the fix the audit deleted each one, then could not
// re-verify the replacement either — the repository was emptied and the run exited 1.
// Now the audited bytes stay put until a verified replacement exists, so a run that
// cannot heal anything leaves the user's files exactly as they were.
func TestVerifyAllNeverDeletesWhatItCannotTrust(t *testing.T) {
	dir := testEnv(t)
	files := map[string][]byte{"a.json": testBody(1000), "b.json": testBody(2000)}
	h := newRepoHub(t, files, nil)
	h.plainSHA1 = true // a well-formed identity every regular file will "fail"

	for p, content := range files {
		seedComplete(t, dir, p, content) // right length, and even the served bytes
	}

	o := h.options(dir)
	o.verify = verifyAll
	var code int
	out := captureStdout(t, func() { code = download(o) })

	if !strings.Contains(out, "checksum mismatch") {
		t.Errorf("the audit should have complained about the git-blob-sha1 expectation:\n%s", out)
	}
	if code != 1 {
		t.Errorf("exit code = %d, want 1: the re-download cannot match this identity either\n%s", code, out)
	}
	for p, want := range files {
		fp := filepath.Join(dir, filepath.FromSlash(p))
		got, err := os.ReadFile(fp)
		if err != nil {
			t.Fatalf("%s: the audit deleted the user's file: %v", p, err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s: the audited file was modified (first diff at %d)", p, firstDiff(got, want))
		}
	}
	for _, n := range listDir(t, dir) {
		if strings.HasPrefix(n, stateDirName+"/") {
			continue
		}
		if strings.HasSuffix(n, ".corrupt") {
			t.Errorf("the audit renamed %s aside; it is not entitled to judge that file", n)
		}
	}
	// The summary must not claim it healed anything (row 8's honesty).
	if strings.Contains(out, "corrected") {
		t.Errorf("nothing was healed, but the run said otherwise:\n%s", out)
	}
}

// --- row 2: hashing is cancellable ------------------------------------------------------

// hashFile must notice the cancellation instead of reading the whole file first: the plan's
// own message ("Stopping download, please wait...") is a lie when the wait is a 100 GB hash.
func TestHashFileStopsMidRead(t *testing.T) {
	if testing.Short() {
		t.Skip("needs a large sparse file to have something to cancel")
	}
	path := filepath.Join(t.TempDir(), "huge.bin")
	const size = 1 << 30 // sparse: 1 GiB of holes, ~0.5 s of hashing on this machine class
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(size); err != nil {
		t.Skipf("cannot create a sparse 1 GiB file here: %v", err)
	}
	f.Close()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(2 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	got, err := hashFile(ctx, path, "sha256", size)
	elapsed := time.Since(start)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("a hash cancelled after 2ms of a ~500ms read returned %v (digest %q): it is not cancellable", err, got)
	}
	if got != "" {
		t.Errorf("a cancelled hash returned a digest %q, want none", got)
	}
	if elapsed > 400*time.Millisecond {
		t.Errorf("the cancelled hash took %v; it should stop within a chunk or two", elapsed)
	}
}

// A context that was already cancelled decides nothing at all — and an undecided file is
// left alone, not deleted, and not counted as verified.
func TestCancelledHashLeavesTheFileAlone(t *testing.T) {
	data := testBody(4000)
	h := newHub(t, data, func(int, string) reply { return reply{honorRange: true} })
	d := h.downloader(t, int64(len(data)))
	final, err := d.finalPath(testFile)
	if err != nil {
		t.Fatal(err)
	}
	partPath := d.partPath(final)
	if err := os.WriteFile(partPath, data, 0o644); err != nil {
		t.Fatal(err)
	}
	info := &fileInfo{commit: testCommit, etag: testEtagFor(data), size: int64(len(data))}
	store, err := openFileStore(partPath, d.sidePath(final), info, computeSegments(int64(len(data))))
	if err != nil {
		t.Fatal(err)
	}
	defer store.close()
	store.side.Segs[0].Done = int64(len(data)) // the bytes are all accounted for

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err = d.verifyFinal(ctx, store, final, int64(len(data)))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("verifyFinal with a cancelled context = %v, want context.Canceled", err)
	}
	if got := d.verifier.stats.checked.Load(); got != 0 {
		t.Errorf("a cancelled hash counted %d files as verified", got)
	}
	if got := d.verifier.stats.mismatched.Load(); got != 0 {
		t.Errorf("a cancelled hash counted %d mismatches: \"unknown\" is not \"wrong\"", got)
	}

	// finalize keeps the same rule: only a *checksumError* may throw the data away.
	err = d.finalize(ctx, store, final, int64(len(data)))
	if err == nil {
		t.Fatal("finalize promoted a file whose hash was never taken")
	}
	if _, serr := os.Stat(partPath); serr != nil {
		t.Errorf("finalize removed the .part after a hash it could not finish: %v", serr)
	}
	if _, serr := os.Stat(final); !os.IsNotExist(serr) {
		t.Error("finalize promoted the file despite the cancelled hash")
	}
}

// --- row 3: a discarded attempt is not progress -----------------------------------------
// (pinned in download_test.go: TestMismatchRedownloadsOnceThenSucceeds asserts doneBytes.)

// --- row 5: --no-color before the first print -------------------------------------------

// withCharDeviceStdout makes os.Stdout the kind of file the colour gate accepts (a
// character device) for the duration of fn, so "would this have been coloured?" is a
// question with a real answer. /dev/null is a character device, which is exactly the case
// stdoutIsCharDevice documents.
func withCharDeviceStdout(t *testing.T) {
	t.Helper()
	old := os.Stdout
	f, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Skipf("cannot open %s: %v", os.DevNull, err)
	}
	os.Stdout = f
	t.Cleanup(func() {
		os.Stdout = old
		f.Close()
		applyColorPolicy(false) // hand the process back the honest decision
	})
	if !stdoutIsCharDevice() {
		t.Skipf("%s is not a character device here", os.DevNull)
	}
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm")
}

func TestNoColorIsSettledBeforeTheFirstPrint(t *testing.T) {
	withCharDeviceStdout(t)

	// The fixture: a character-device stdout and nothing else saying "plain text", so a
	// run that does not know about --no-color must switch the palette on.
	if code := run([]string{"repo", "-x", "99"}); code != 1 {
		t.Fatalf("a bad -x should be an error, exit %d", code)
	}
	if !colorsOn || colorRed == "" {
		t.Fatal("fixture: on a character device with no NO_COLOR the palette must be on")
	}

	// The fix: the same parse error with --no-color anywhere on the command line prints
	// without a single escape, because the policy was settled before the print.
	if code := run([]string{"repo", "--no-color", "-x", "99"}); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if colorsOn || colorRed != "" {
		t.Error("--no-color arrived too late: the palette was still carrying escapes for the error line")
	}

	// The subcommand switch (`install`, `uninstall`, `-h`) is reached after the same scan,
	// which is what makes their output obey --no-color too. -h is the side-effect-free one.
	if code := run([]string{"-h"}); code != 1 {
		t.Fatalf("--help exit %d, want 1 (hfd parity)", code)
	}
	if !colorsOn {
		t.Fatal("fixture lost: the palette should be back on for a plain -h")
	}
	if code := run([]string{"--no-color", "-h"}); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if colorsOn {
		t.Error("--no-color must be settled before the subcommands print as well")
	}
}

func TestNoColorRequestedScansWholeArgs(t *testing.T) {
	for _, c := range []struct {
		args []string
		want bool
	}{
		{[]string{"repo", "--no-color"}, true},
		{[]string{"--no-color", "repo"}, true},
		{[]string{"install"}, false},
		{[]string{"repo", "--include", "no-color"}, false}, // not the flag, a pattern
		{[]string{"repo", "--no-color=false"}, false},      // not a flag we accept
	} {
		if got := noColorRequested(c.args); got != c.want {
			t.Errorf("noColorRequested(%q) = %v, want %v", c.args, got, c.want)
		}
	}
}

// --- row 6: a leading flag is not a repository ------------------------------------------

func TestLeadingFlagIsNotARepoID(t *testing.T) {
	for _, args := range [][]string{
		{"--no-color", "repo"},
		{"-x", "4", "repo"},
		{"--verify=all", "repo"},
		{"-"},
	} {
		if _, err := parseArgs(args); err != errHelpUnknownOption {
			t.Errorf("parseArgs(%q) err = %v, want the help error", args, err)
		}
	}
	// A repo id that merely contains dashes stays legal, in either position.
	o, err := parseArgs([]string{"org/my-model", "--include", "*.json"})
	if err != nil || o.repoID != "org/my-model" {
		t.Errorf("parseArgs with a dashed repo id = %+v, %v", o, err)
	}
	// And through run(): the help is printed, nothing is fetched.
	out := captureStdout(t, func() {
		if code := run([]string{"--no-color", "some/repo"}); code != 1 {
			t.Errorf("exit code = %d, want 1", code)
		}
	})
	if !strings.Contains(out, "Usage:") {
		t.Errorf("a flag in the repo-id position should print the help, got:\n%s", out)
	}
	if strings.Contains(out, "[Error]") {
		t.Errorf("the unknown-flag help path should not also print an error line:\n%s", out)
	}
}

// --- row 7: --force says when it could not discard --------------------------------------

func TestForceRemovalFailureIsReported(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: a read-only directory would not stop the removal")
	}
	dir := testEnv(t)
	files := map[string][]byte{"ro/b.json": testBody(2000), "a.json": testBody(1000)}
	h := newRepoHub(t, files, nil)
	stale := seedComplete(t, dir, "ro/b.json", make([]byte, 2000))
	ro := filepath.Dir(stale)
	if err := os.Chmod(ro, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(ro, 0o700) })

	o := h.options(dir)
	o.force = true
	var code int
	out := captureStdout(t, func() { code = download(o) })

	if code == 0 {
		t.Errorf("a --force that could not discard its file must not report success:\n%s", out)
	}
	if !strings.Contains(out, "--force could not discard ro/b.json") {
		t.Errorf("the failed removal was swallowed:\n%s", out)
	}
	if _, err := os.Stat(stale); err != nil {
		t.Errorf("the file the plan could not remove somehow went away: %v", err)
	}
	if !strings.Contains(out, "--force discarding 1 file") {
		t.Errorf("the plan should still announce the intended discard:\n%s", out)
	}
}

// --- row 8: the counters are shown ------------------------------------------------------

func TestVerifierSummaryNamesCorrections(t *testing.T) {
	dir := t.TempDir()
	data := testBody(1000)
	part := filepath.Join(dir, "model.bin.part") // the name the engine hashes
	final := filepath.Join(dir, "model.bin")
	bad := make([]byte, len(data))
	copy(bad, data)
	bad[0] ^= 0xff
	if err := os.WriteFile(part, bad, 0o644); err != nil { // the bytes of the first attempt
		t.Fatal(err)
	}

	v := newVerifier(verifyNew)
	ctx := context.Background()
	if err := v.verify(ctx, part, strings.Repeat("0", 64), int64(len(data))); err == nil {
		t.Fatal("a wrong digest should be a mismatch")
	}
	// A mismatch alone is announced on its own line; the summary waits for a verdict.
	if got := v.summary(); got != "" {
		t.Errorf("nothing has been verified yet, so there is nothing to summarise: %q", got)
	}
	// The replacement verifies: same final name, right bytes.
	if err := os.WriteFile(part, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := v.verify(ctx, part, testEtagFor(data), int64(len(data))); err != nil {
		t.Fatalf("the healed file should verify: %v", err)
	}
	// The audit and the engine hash different names for the same file; the `.part` suffix
	// is what ties them together.
	if err := os.WriteFile(final, bad, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := v.verify(ctx, final, strings.Repeat("f", 64), int64(len(bad))); err == nil {
		t.Fatal("expected a mismatch for the audit path")
	}
	if err := v.verify(ctx, final, testEtagFor(bad), int64(len(bad))); err != nil {
		t.Fatalf("the audit's own verdict should agree with the bytes: %v", err)
	}
	got := v.summary()
	if !strings.Contains(got, "verified 2 files · 2 corrected · 0 unverifiable") {
		t.Errorf("summary = %q", got)
	}
	if !strings.Contains(got, "healed: model.bin") {
		t.Errorf("the healed paths are missing from %q", got)
	}

	// The printed line is a warning, not a dim footnote, when something was corrected.
	was := colorsOn
	t.Cleanup(func() { setColorMode(was) })
	setColorMode(true)
	out := captureStdout(t, v.printSummary)
	if !strings.Contains(out, "\033[1;33m") {
		t.Errorf("a run that corrected files printed its summary without the warning colour: %q", out)
	}
	setColorMode(false)
	out = captureStdout(t, v.printSummary)
	if strings.Contains(out, "\033") {
		t.Errorf("--no-color must not be traded away for the warning either: %q", out)
	}
}

// --- row 9: redaction is an allowlist ---------------------------------------------------

func TestRedactSecretsIsAnAllowlist(t *testing.T) {
	q := func(t *testing.T, raw string) url.Values {
		t.Helper()
		got := redactSecrets(raw)
		if strings.Contains(got, "SECRET") {
			t.Fatalf("a secret survived redaction: %q", got)
		}
		u, err := url.Parse(got)
		if err != nil {
			t.Fatalf("redaction produced an unparsable URL %q: %v", got, err)
		}
		return u.Query()
	}

	// A Google-style signed URL: `sig` and `x-goog-signature` were never in the old
	// blocklist, and are covered here by construction.
	got := q(t, "https://storage.googleapis.com/b/o?X-Goog-Signature=SECRET&GoogleAccessId=me&sig=SECRET&filename=o.bin&generation=7")
	for _, k := range []string{"X-Goog-Signature", "GoogleAccessId", "sig", "generation"} {
		if v := got.Get(k); v != "<redacted>" {
			t.Errorf("a signed URL kept %s=%q, want it masked", k, v)
		}
	}
	if got.Get("filename") != "o.bin" {
		t.Errorf("the allowlisted filename should survive: %q", got.Encode())
	}

	// The four allowlisted parameters, whatever the case they arrive in. The name is kept
	// as it was sent; only the values of everything else are masked.
	got = q(t, "https://cdn-lfs.hf.co/x?filename=a.bin&download=true&HEAD=1&RANGE=0-9&token=SECRET&x-amz-signature=SECRET")
	for k, want := range map[string]string{"filename": "a.bin", "download": "true", "HEAD": "1", "RANGE": "0-9"} {
		if v := got.Get(k); v != want {
			t.Errorf("allowlisted %s = %q, want %q", k, v, want)
		}
	}
	for _, k := range []string{"token", "x-amz-signature"} {
		if v := got.Get(k); v != "<redacted>" {
			t.Errorf("%s = %q, want it masked", k, v)
		}
	}

	// An empty value for a non-allowlisted key stays as it was: nothing to hide.
	if s := redactSecrets("https://x/y?foo="); s != "https://x/y?foo=" {
		t.Errorf("an empty parameter became %q", s)
	}
	// A URL with no query at all is returned untouched (and an unparsable one too).
	if s := redactSecrets("https://x/y"); s != "https://x/y" {
		t.Errorf("a query-less URL became %q", s)
	}
	if s := redactSecrets("not a url %%%%"); s != "not a url %%%%" {
		t.Errorf("an unparsable URL became %q", s)
	}
}

// --- row 10: an empty file is a file ----------------------------------------------------

func TestZeroByteFileDownloadsEndToEnd(t *testing.T) {
	dir := testEnv(t)
	files := map[string][]byte{"empty.json": {}, "a.json": testBody(1000)}
	h := newRepoHub(t, files, nil)

	o := h.options(dir)
	var code int
	out := captureStdout(t, func() { code = download(o) })
	if code != 0 {
		t.Fatalf("a repo with an empty file exited %d\n%s", code, out)
	}
	st, err := os.Stat(filepath.Join(dir, "empty.json"))
	if err != nil {
		t.Fatalf("the empty file was never written: %v\n%s", err, out)
	}
	if st.Size() != 0 {
		t.Errorf("the empty file is %d bytes", st.Size())
	}
	// The probe must not have asked for `bytes=0-0`, which no server is required to like.
	for _, rg := range h.rangeHeadersOf("empty.json") {
		if rg != "" {
			t.Errorf("the probe for an empty file sent Range: %q", rg)
		}
	}
	if !strings.Contains(out, "verified 2 files · 0 corrected · 0 unverifiable") {
		t.Errorf("the empty file was not verified like any other:\n%s", out)
	}
	if strings.Contains(out, "Error") {
		t.Errorf("the run complained about the empty file:\n%s", out)
	}
	// Second run: an empty file on disk is complete, not pending.
	var code2 int
	out2 := captureStdout(t, func() { code2 = download(h.options(dir)) })
	if code2 != 0 || !strings.Contains(out2, "Up to date. 2 files") {
		t.Errorf("the empty file was not recognised as done: exit %d\n%s", code2, out2)
	}
}

// The same thing against a server that answers 416 no matter what: the empty file is
// "empty, verified by size", not a fatal resolve error (WP6/10).
func TestStrictServerStillServesAnEmptyFile(t *testing.T) {
	dir := testEnv(t)
	files := map[string][]byte{"empty.json": {}}
	h := newRepoHub(t, files, nil)
	h.rejectRanges = true

	o := h.options(dir)
	var code int
	out := captureStdout(t, func() { code = download(o) })
	if code != 0 {
		t.Fatalf("a 416 answer for an empty file must not fail the run: exit %d\n%s", code, out)
	}
	if st, err := os.Stat(filepath.Join(dir, "empty.json")); err != nil || st.Size() != 0 {
		t.Errorf("empty.json: %v, %v", st, err)
	}
}

// resolve() directly: no Range for a 0-size listing, 416 accepted for one, and a
// non-empty file still failing loudly on a 416.
func TestResolveEmptyFileRangeRules(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("Range"))
		mu.Unlock()
		w.Header().Set("X-Repo-Commit", testCommit)
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
	}))
	t.Cleanup(srv.Close)
	rate := func(i int) string {
		mu.Lock()
		defer mu.Unlock()
		return seen[i]
	}

	o := &options{repoID: "test/repo", revision: testCommit, endpoint: srv.URL, threads: 1, concurrent: 1}
	c := newClient(o, t.TempDir())
	c.setCommit(testCommit)
	m := &manifest{TotalFiles: 1}
	d := newDownloader(o, c, t.TempDir(), 0, m)

	info, err := d.resolve(context.Background(), manifestFile{Path: "empty.json", Size: 0})
	if err != nil {
		t.Fatalf("a 416 for a 0-byte file must be \"empty, verified by size\": %v", err)
	}
	if info.size != 0 {
		t.Errorf("resolved size = %d, want 0", info.size)
	}
	if rate(0) != "" {
		t.Errorf("the probe for a 0-byte file sent Range: %q", rate(0))
	}
	if _, err := d.resolve(context.Background(), manifestFile{Path: "big.bin", Size: 10}); err == nil {
		t.Error("a 416 for a non-empty file is still an error")
	}
	if rate(1) != "bytes=0-0" {
		t.Errorf("the probe for a non-empty file sent Range: %q, want bytes=0-0", rate(1))
	}
}

// --- row 11: our scratch names dodge the repository's ------------------------------------

func TestScratchSuffixesAreChosenFromTheListing(t *testing.T) {
	plain := &manifest{Files: []manifestFile{{Path: "a.txt"}, {Path: "part.bin"}, {Path: "x/part.json"}}}
	if p, s := scratchSuffixes(plain); p != suffixPart || s != suffixSidecar {
		t.Errorf("an innocent listing got %q/%q, want %q/%q", p, s, suffixPart, suffixSidecar)
	}
	for _, clash := range []*manifest{
		{Files: []manifestFile{{Path: "a.txt"}, {Path: "a.txt.part"}}},      // our .part for a.txt
		{Files: []manifestFile{{Path: "a.txt"}, {Path: "a.txt.part.json"}}}, // our sidecar for a.txt
		{Files: []manifestFile{{Path: "sub/m"}, {Path: "sub/m.part"}}},      // in a subdirectory
	} {
		if p, s := scratchSuffixes(clash); p != suffixZenPart || s != suffixZenSidecar {
			t.Errorf("the listing %v collides with our scratch names but got %q/%q", clash.Files, p, s)
		}
	}
	// Determinism: a resume of the same listing must pick the same names, or it restarts.
	colliding := &manifest{Files: []manifestFile{{Path: "z.part"}, {Path: "z"}, {Path: "a"}}}
	firstPart, firstSide := scratchSuffixes(colliding)
	for i := 0; i < 5; i++ {
		p, s := scratchSuffixes(colliding)
		if p != firstPart || s != firstSide {
			t.Fatalf("the choice is not stable across calls: %q/%q vs %q/%q", p, s, firstPart, firstSide)
		}
	}
}

func TestScratchNamesAvoidListedPartFiles(t *testing.T) {
	files := map[string][]byte{
		"a.txt":      testBody(2000), // split archive part 1 of the repo's own naming
		"a.txt.part": testBody(700),  // and a file that is literally named like our scratch
	}
	fh := newFileHub(t, files, func(string, int, string) reply { return reply{honorRange: true} })
	d := fh.downloader(t, 1, 1)
	if d.partSuffix != suffixZenPart || d.sideSuffix != suffixZenSidecar {
		t.Fatalf("this listing needs the fallback names, got %q/%q", d.partSuffix, d.sideSuffix)
	}
	if err := d.runAll(context.Background()); err != nil {
		t.Fatalf("runAll: %v", err)
	}
	for name, want := range files {
		got := readOrDie(t, filepath.Join(d.localDir, name))
		if !bytes.Equal(got, want) {
			t.Errorf("%s is not what the endpoint served (first diff at %d)", name, firstDiff(got, want))
		}
	}
	// Nothing of ours is left behind, under either naming scheme.
	entries, err := os.ReadDir(d.localDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), suffixZenPart) || strings.HasSuffix(e.Name(), suffixZenSidecar) {
			t.Errorf("%s survived the run", e.Name())
		}
	}
}

// --- row 12: the second Ctrl+C is still an interruption ---------------------------------

func TestSecondInterruptLeaves130(t *testing.T) {
	sig := make(chan os.Signal, 2)
	var code int
	left := make(chan struct{})
	ctx := watchSignals(sig, func(c int) { code = c; close(left) })

	sig <- os.Interrupt
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the first signal never cancelled the context")
	}
	sig <- syscall.SIGTERM
	select {
	case <-left:
	case <-time.After(5 * time.Second):
		t.Fatal("the second signal never left the process")
	}
	if code != interruptedExitCode {
		t.Errorf("force-stop exit code = %d, want %d", code, interruptedExitCode)
	}
	if interruptedExitCode != 130 {
		t.Errorf("interruptedExitCode = %d, want 130: the README maps 1 to \"error\"", interruptedExitCode)
	}
}

// The same rule as row 12, one phase earlier: a Ctrl+C that lands while the repository is
// still being listed interrupted the run, it did not fail it.
func TestInterruptedListingExits130(t *testing.T) {
	dir := testEnv(t)
	block := make(chan struct{})
	var once sync.Once
	mux := http.NewServeMux()
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/tree/") {
			once.Do(func() { close(block) })
			<-r.Context().Done() // the client gave up; only then may the handler return
			return
		}
		fmt.Fprintf(w, `{"id":"test/repo","gated":false,"sha":%q}`, shaA)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	o := &options{repoID: "test/repo", revision: "main", endpoint: srv.URL, localDir: dir, threads: 1, concurrent: 1}
	go func() {
		<-block
		time.Sleep(100 * time.Millisecond)
		_ = syscall.Kill(os.Getpid(), syscall.SIGINT) // the user pressed Ctrl+C during the walk
	}()
	done := make(chan int, 1)
	go func() { done <- download(o) }()
	var code int
	select {
	case code = <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("the interrupted run never came back")
	}
	if code != 130 {
		t.Errorf("exit code = %d, want 130: an interrupted listing is not a failed repository", code)
	}
}

// moveAsideStale is the one place a copy the listing disproves is discarded, and even that
// is a move, never a delete (WP6/1) — and it never overwrites `<name>.corrupt`, because a
// repository is allowed to contain that path.
func TestStaleCopyIsMovedAsideNotDeleted(t *testing.T) {
	dir := t.TempDir()
	d := &downloader{localDir: dir}
	final := filepath.Join(dir, "model.bin")

	if err := os.WriteFile(final, []byte("the old bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	moved, err := d.moveAsideStale(final)
	if err != nil || !moved {
		t.Fatalf("moveAsideStale = (%v,%v), want (true,nil)", moved, err)
	}
	if _, err := os.Stat(final); !os.IsNotExist(err) {
		t.Error("the stale name should be free for the incoming file")
	}
	if got := string(readOrDie(t, final+suffixCorrupt)); got != "the old bytes" {
		t.Errorf("the moved-aside copy is %q, want the bytes it had", got)
	}

	// The `.corrupt` name is taken: leave both alone, the rename in finalize still
	// replaces the stale copy once verified bytes exist.
	if err := os.WriteFile(final, []byte("even older"), 0o644); err != nil {
		t.Fatal(err)
	}
	moved, err = d.moveAsideStale(final)
	if err != nil {
		t.Fatalf("a taken .corrupt name must not fail the file: %v", err)
	}
	if moved {
		t.Error("moveAsideStale overwrote an existing .corrupt")
	}
	if got := string(readOrDie(t, final)); got != "even older" {
		t.Errorf("the stale copy became %q; it must stay put", got)
	}
	if got := string(readOrDie(t, final+suffixCorrupt)); got != "the old bytes" {
		t.Errorf("the .corrupt file's contents changed to %q", got)
	}
}

// End to end: a short local copy is re-fetched, and the bytes it held are still there
// afterwards under a name that says what they are.
func TestStaleCopySurvivesTheRunThatReplacedIt(t *testing.T) {
	dir := testEnv(t)
	files := map[string][]byte{"a.json": testBody(1000), "b.json": testBody(2000)}
	h := newRepoHub(t, files, nil)
	short := seedComplete(t, dir, "b.json", testBody(1500)) // the listing says 2000

	o := h.options(dir)
	var code int
	out := captureStdout(t, func() { code = download(o) })
	if code != 0 {
		t.Fatalf("exit code = %d\n%s", code, out)
	}
	if got := readOrDie(t, short); !bytes.Equal(got, files["b.json"]) {
		t.Error("the wrong-size copy was not re-fetched")
	}
	if !strings.Contains(out, "moved the stale b.json aside to b.json.corrupt") {
		t.Errorf("the move was not announced:\n%s", out)
	}
	if got := readOrDie(t, short+".corrupt"); !bytes.Equal(got, testBody(1500)) {
		t.Error("the bytes that were moved aside are not the ones that were there")
	}
}

// The decision itself lives on the plan entry (WP6/1), and the engine is the consumer:
// without it downloadFile's "the size matches, nothing to do" fast path would call an
// audited-and-rejected file complete and the re-download would never happen.
func TestAuditCarriesTheRefetchDecisionOnThePlan(t *testing.T) {
	dir := testEnv(t)
	files := map[string][]byte{"b.json": testBody(2000)}
	h := newRepoHub(t, files, nil)
	seedComplete(t, dir, "b.json", make([]byte, 2000)) // right length, wrong content

	o := h.options(dir)
	o.verify = verifyAll
	m := &manifest{
		RepoID: o.repoID, Revision: o.revision, Endpoint: o.endpoint, Commit: shaA,
		Files: []manifestFile{{Path: "b.json", Size: 2000}}, TotalFiles: 1, TotalSize: 2000,
	}
	c := newClient(o, filepath.Join(dir, stateDirName))
	c.manifest = m
	c.setCommit(shaA)
	d := newDownloader(o, c, dir, 0, m)

	var p workPlan
	out := captureStdout(t, func() { p = d.planWork(context.Background(), m) })
	if strings.Contains(out, "could not") {
		t.Errorf("the audit complained about something it should have judged:\n%s", out)
	}
	if p.pending() != 1 {
		t.Fatalf("pending = %d, want 1 (the audited file is work to do)", p.pending())
	}
	if !p.files[0].refetch {
		t.Fatalf("the plan entry does not carry the decision: %+v", p.files[0])
	}
	if p.doneFiles != 0 {
		t.Errorf("doneFiles = %d, want 0", p.doneFiles)
	}
	if !d.refetches["b.json"] {
		t.Error("the engine was never told the size match is not a verdict")
	}
	if _, err := os.Stat(filepath.Join(dir, "b.json")); err != nil {
		t.Error("the audit deleted the file it was only supposed to judge")
	}
	if err := d.downloadFile(context.Background(), m.Files[0]); err != nil {
		t.Fatalf("downloadFile: %v", err)
	}
	if got := readOrDie(t, filepath.Join(dir, "b.json")); !bytes.Equal(got, files["b.json"]) {
		t.Error("the file marked for re-fetch was not re-fetched")
	}
}

// Rows 8 and 11 meet here: in a run whose scratch names are `.zen.part`, the hash the
// engine takes of `x.zen.part` must still be booked against `x`, or a healed file is never
// counted as corrected.
func TestCorrectionCountingFollowsTheRunScratchNames(t *testing.T) {
	dir := t.TempDir()
	data := testBody(1000)
	zen := filepath.Join(dir, "split.zen.part") // the scratch name of a colliding run
	if err := os.WriteFile(zen, make([]byte, 1000), 0o644); err != nil {
		t.Fatal(err)
	}
	v := newVerifier(verifyNew)
	v.partSuffix = suffixZenPart
	ctx := context.Background()
	if err := v.verify(ctx, zen, strings.Repeat("a", 64), 1000); err == nil {
		t.Fatal("the zeros should not match")
	}
	if err := os.WriteFile(zen, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := v.verify(ctx, zen, testEtagFor(data), 1000); err != nil {
		t.Fatalf("the healed bytes should verify: %v", err)
	}
	if got := v.stats.corrected.Load(); got != 1 {
		t.Errorf("corrected = %d, want 1 (%s)", got, v.summary())
	}
	// The audit hashes the final name, and the two must meet on the same key.
	if got := v.summary(); !strings.Contains(got, "healed: split") {
		t.Errorf("summary = %q", got)
	}
}
