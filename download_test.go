package main

// HTTP-level tests for the transfer engine (WP3). Everything runs against an httptest
// server that speaks just enough of the Hub to drive the real code paths: the
// /resolve/ probe answers a redirect (which keeps segment traffic separable from
// resolve traffic in the request log) and /cdn serves the body with scripted faults.
// The downloader is built directly — endpoint = the test server, --revision = a fake
// 40-hex commit — so no metadata API is involved (WP2a treats a 40-hex revision as the
// pin) and the resolve URLs are deterministic.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testCommit = "0123456789abcdef0123456789abcdef01234567" // fake, 40 hex digits
	testFile   = "config.json"
	// testEtag is an identity that is deliberately *not* a content hash: it is what the
	// fixtures that never talk to a server put in a hand-written sidecar. Anything a
	// server answers with uses testEtagFor, so the WP4 content check runs on every
	// download test instead of being silently skipped as unverifiable.
	testEtag = "test-identity-not-a-content-hash"
)

// testEtagFor is the honest X-Linked-Etag for a body: the plain sha256 the Hub reports
// for LFS/Xet files. A fixture that served a hash its bytes do not produce would make
// every test exercise the mismatch path, not the download path.
func testEtagFor(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// testBody is deterministic content whose byte i depends on i alone, so a write at the
// wrong offset can never pass as correct.
func testBody(size int) []byte {
	b := make([]byte, size)
	for i := range b {
		b[i] = byte(i*7 + i/251 + 'a')
	}
	return b
}

// reply describes one answer of the fake /cdn endpoint.
type reply struct {
	status     int    // non-zero: answer that status with a short body instead of data
	honorRange bool   // false: answer a ranged request with an unranged 200 (WP3c)
	writeBytes int64  // stop after this many body bytes, below the declared length
	retryAfter string // Retry-After header to attach to an error answer
}

// hub is the fake server plus the request log the tests assert on.
type hub struct {
	t    *testing.T
	srv  *httptest.Server
	data []byte

	// location is where the resolve probe redirects. A relative value keeps the
	// request on the same host, which is what the real Hub does not do but a mirror may.
	location func(r *http.Request) string
	script   func(req int, rangeHeader string) reply
	// commitHeader overrides the X-Repo-Commit the resolve answers, to simulate a branch
	// that moved under a pinned run.
	commitHeader string

	mu       sync.Mutex
	cdnReqs  int
	cdnRange []string // Range header of every /cdn request ("" when none was sent)
	cdnAuth  []string // Authorization header of every /cdn request
	probes   int      // number of /resolve/ requests
}

func newHub(t *testing.T, data []byte, script func(int, string) reply) *hub {
	h := &hub{t: t, data: data, script: script}
	h.location = func(*http.Request) string { return "/cdn/" + testFile }
	mux := http.NewServeMux()
	mux.HandleFunc("/cdn/", h.serveBody)
	mux.HandleFunc("/", h.serveResolve)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	h.srv = srv
	return h
}

// downloader wires the engine under test to this hub, into a fresh directory.
func (h *hub) downloader(t *testing.T, size int64) *downloader {
	t.Helper()
	return h.downloaderIn(t, t.TempDir(), size)
}

// downloaderIn is downloader with an explicit local-dir, so a test can hand the next
// "process" the directory the previous one left behind.
func (h *hub) downloaderIn(t *testing.T, dir string, size int64) *downloader {
	t.Helper()
	o := &options{
		repoID:     "test/repo",
		revision:   testCommit, // 40-hex: used as the pin, so no metadata call happens
		endpoint:   h.srv.URL,
		threads:    1,
		concurrent: 1,
	}
	c := newClient(o, t.TempDir())
	c.setCommit(testCommit) // stand in for the metadata API's "sha"
	m := &manifest{
		TotalFiles: 1,
		TotalSize:  size,
		Files:      []manifestFile{{Path: testFile, Size: size}},
	}
	// In a real run loadOrWalk installs the listing on the client; patchSize needs that
	// link, so the test fixture must not stop at handing it to the downloader.
	c.manifest = m
	return newDownloader(o, c, dir, 0, m)
}

func (h *hub) serveResolve(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	h.probes++
	commit := h.commitHeader
	h.mu.Unlock()
	if commit == "" {
		commit = testCommit
	}
	w.Header().Set("X-Repo-Commit", commit)
	w.Header().Set("X-Linked-Etag", testEtagFor(h.data))
	w.Header().Set("X-Linked-Size", strconv.Itoa(len(h.data)))
	w.Header().Set("Location", h.location(r))
	w.WriteHeader(http.StatusFound)
}

func (h *hub) serveBody(w http.ResponseWriter, r *http.Request) {
	rg := r.Header.Get("Range")
	h.mu.Lock()
	h.cdnReqs++
	n := h.cdnReqs
	h.cdnRange = append(h.cdnRange, rg)
	h.cdnAuth = append(h.cdnAuth, r.Header.Get("Authorization"))
	rep := h.script(n, rg)
	h.mu.Unlock()

	if rep.status != 0 {
		if rep.retryAfter != "" {
			w.Header().Set("Retry-After", rep.retryAfter)
		}
		w.WriteHeader(rep.status)
		fmt.Fprint(w, "scripted failure")
		return
	}
	body, status := h.data, http.StatusOK
	if rg != "" && rep.honorRange {
		lo, hi, ok := parseTestRange(rg, int64(len(h.data)))
		if !ok {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		body = h.data[lo : hi+1]
		status = http.StatusPartialContent
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", lo, hi, len(h.data)))
	}
	// Content-Length always declares the full slice, so writeBytes < len(body) is a
	// body shorter than announced: the handler returns early, the server closes the
	// connection, and the client sees a mid-body abort.
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	keep := len(body)
	if rep.writeBytes > 0 && rep.writeBytes < int64(keep) {
		keep = int(rep.writeBytes)
	}
	w.Write(body[:keep])
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// parseTestRange understands "bytes=lo-hi" and "bytes=lo-".
func parseTestRange(h string, size int64) (int64, int64, bool) {
	rest, ok := strings.CutPrefix(h, "bytes=")
	if !ok {
		return 0, 0, false
	}
	loS, hiS, _ := strings.Cut(rest, "-")
	lo, err := strconv.ParseInt(loS, 10, 64)
	if err != nil || lo < 0 || lo >= size {
		return 0, 0, false
	}
	hi := size - 1
	if hiS != "" {
		if hi, err = strconv.ParseInt(hiS, 10, 64); err != nil {
			return 0, 0, false
		}
	}
	if hi >= size {
		hi = size - 1
	}
	return lo, hi, true
}

func (h *hub) ranges() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.cdnRange...)
}

func (h *hub) authHeaders() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.cdnAuth...)
}

func (h *hub) probeCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.probes
}

// withSegmentSizes shrinks the segmentation thresholds for the duration of one test: the
// WP5 seam that lets a few-kilobyte fixture exercise the multi-segment paths. The values
// are restored through t.Cleanup, and the suite has no parallel tests, so the change is
// confined to this test by construction.
func withSegmentSizes(t *testing.T, seg, single int64) {
	t.Helper()
	oldSeg, oldSingle := segSize, singleFileMax
	t.Cleanup(func() { segSize, singleFileMax = oldSeg, oldSingle })
	segSize, singleFileMax = seg, single
}

// seedResume writes the .part and its sidecar by hand, exactly as an earlier process
// would have left them: `done` bytes genuinely on disk, the rest a sparse hole.
func seedResume(t *testing.T, d *downloader, data []byte, done int64) {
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
	writeSidecar(t, final+".part.json", sidecar{
		Version: sidecarVersion,
		Commit:  testCommit,
		Etag:    testEtagFor(data),
		Size:    int64(len(data)),
		Segs:    []segState{{Start: 0, End: int64(len(data)) - 1, Done: done}},
	})
}

func writeSidecar(t *testing.T, path string, sc sidecar) {
	t.Helper()
	body, err := json.Marshal(sc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
}

func loadSidecarFile(t *testing.T, path string) sidecar {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read sidecar: %v", err)
	}
	var sc sidecar
	if err := json.Unmarshal(body, &sc); err != nil {
		t.Fatalf("parse sidecar: %v", err)
	}
	return sc
}

func readOrDie(t *testing.T, path string) []byte {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return got
}

func downloadOne(t *testing.T, d *downloader) error {
	t.Helper()
	return d.downloadFile(context.Background(), d.manifest.Files[0])
}

// Case 1: the exact Range sequence after injected mid-body aborts. Every attempt must
// resume from the bytes already written into the segment, not from the segment start.
func TestRangeSequenceResumesAfterMidBodyAborts(t *testing.T) {
	data := testBody(3000)
	h := newHub(t, data, func(n int, _ string) reply {
		if n <= 2 {
			return reply{honorRange: true, writeBytes: 1000} // two mid-body aborts
		}
		return reply{honorRange: true}
	})
	d := h.downloader(t, int64(len(data)))
	if err := downloadOne(t, d); err != nil {
		t.Fatalf("downloadFile: %v", err)
	}
	want := []string{"bytes=0-2999", "bytes=1000-2999", "bytes=2000-2999"}
	if got := h.ranges(); !reflect.DeepEqual(got, want) {
		t.Errorf("Range sequence = %q, want %q", got, want)
	}
	final := filepath.Join(d.localDir, testFile)
	if got := readOrDie(t, final); !bytes.Equal(got, data) {
		t.Errorf("file content differs from the served body (%d bytes)", len(got))
	}
	if _, err := os.Stat(final + ".part"); !os.IsNotExist(err) {
		t.Errorf(".part left behind after a completed file: %v", err)
	}
	if _, err := os.Stat(final + ".part.json"); !os.IsNotExist(err) {
		t.Errorf("sidecar left behind after a completed file: %v", err)
	}
}

// Case 2: a server that answers a ranged request with an unranged 200 must never have
// its prefix skipped over the wire. Two ignored ranges in a row switch the file to one
// contiguous stream from byte 0, and the result is byte-exact.
func TestRangeIgnoredFallsBackToSequential(t *testing.T) {
	data := testBody(3000)
	// The server always ignores Range. The first segment request starts at 500, so a
	// 200 body is useless: that is the case the fallback exists for.
	h := newHub(t, data, func(int, string) reply { return reply{} })
	d := h.downloader(t, int64(len(data)))
	seedResume(t, d, data, 500)
	if err := downloadOne(t, d); err != nil {
		t.Fatalf("downloadFile: %v", err)
	}
	want := []string{"bytes=500-2999", "bytes=500-2999", ""}
	if got := h.ranges(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Range sequence = %q, want %q (two ignored ranges, then a whole-file GET with no Range at all)", got, want)
	}
	if body := readOrDie(t, filepath.Join(d.localDir, testFile)); !bytes.Equal(body, data) {
		t.Error("the sequential fallback produced a file that is not byte-exact")
	}
	if got := h.probeCount(); got != 2 {
		t.Errorf("resolve requests = %d, want 2 (the fallback re-resolves once)", got)
	}
	// The fallback rewrote the 500 resumed bytes on purpose; the byte counter must
	// still show exactly the file size, not size plus the rewritten prefix.
	if n := d.progress.doneBytes.Load(); n != int64(len(data)) {
		t.Errorf("doneBytes = %d, want %d", n, len(data))
	}
	// Every segment ended up Done, which is what finalize then verifies.
	if sc := loadSidecarIfExists(t, d); len(sc.Segs) == 1 && sc.Segs[0].Done != sc.Segs[0].End+1 {
		t.Errorf("segment Done = %d, want %d", sc.Segs[0].Done, sc.Segs[0].End+1)
	}
}

func loadSidecarIfExists(t *testing.T, d *downloader) sidecar {
	t.Helper()
	final := filepath.Join(d.localDir, testFile)
	if _, err := os.Stat(final + ".part.json"); err != nil {
		return sidecar{} // finalize removed it, which is the expected outcome
	}
	return loadSidecarFile(t, final+".part.json")
}

// Case 3: a body shorter than the announced length is a retryable failure, never a
// silently short file.
func TestShortBodyIsRetriedNotAccepted(t *testing.T) {
	cases := []struct {
		name  string
		write int64 // body bytes the server sends before the connection dies
	}{
		{"aborts early", 1000},
		{"one byte short", 2999},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			data := testBody(3000)
			h := newHub(t, data, func(n int, _ string) reply {
				if n == 1 {
					return reply{honorRange: true, writeBytes: c.write}
				}
				return reply{honorRange: true}
			})
			d := h.downloader(t, int64(len(data)))
			if err := downloadOne(t, d); err != nil {
				t.Fatalf("downloadFile: %v", err)
			}
			got := h.ranges()
			if len(got) != 2 {
				t.Fatalf("expected the truncated answer to be retried, got requests %q", got)
			}
			if got[0] != "bytes=0-2999" {
				t.Errorf("first request = %q", got[0])
			}
			if want := fmt.Sprintf("bytes=%d-2999", c.write); got[1] != want {
				t.Errorf("retry request = %q, want it to resume at the %d bytes written", got[1], c.write)
			}
			body := readOrDie(t, filepath.Join(d.localDir, testFile))
			if !bytes.Equal(body, data) {
				t.Errorf("final file is %d bytes and not byte-exact", len(body))
			}
		})
	}
}

// Case 4: the retry budget. Nine consecutive no-progress failures followed by a good
// attempt must succeed; ten in a row must fail the file (and never promote it).
func TestNoProgressRetryBudget(t *testing.T) {
	cases := []struct {
		name     string
		fails    int
		wantErr  bool
		wantReqs int
	}{
		{"nine fails then success", 9, false, 10},
		{"ten consecutive fails", maxNoProgress, true, maxNoProgress},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			data := testBody(3000)
			// 410 is the "signed URL expired" answer, which retries without backoff:
			// what is under test is the budget, not the waiting.
			h := newHub(t, data, func(n int, _ string) reply {
				if n <= c.fails {
					return reply{status: http.StatusRequestedRangeNotSatisfiable}
				}
				return reply{honorRange: true}
			})
			d := h.downloader(t, int64(len(data)))
			err := downloadOne(t, d)
			if c.wantErr {
				if err == nil {
					t.Fatal("ten no-progress attempts must fail the file")
				}
				if want := fmt.Sprintf("after %d attempts (%d without progress)", maxNoProgress, maxNoProgress); !strings.Contains(err.Error(), want) {
					t.Errorf("error should report the no-progress budget %q, got %v", want, err)
				}
			} else if err != nil {
				t.Fatalf("a link that recovered must not fail: %v", err)
			}
			if got := len(h.ranges()); got != c.wantReqs {
				t.Errorf("segment requests = %d, want %d (%q)", got, c.wantReqs, h.ranges())
			}
			body, readErr := os.ReadFile(filepath.Join(d.localDir, testFile))
			if c.wantErr {
				if readErr == nil {
					t.Error("a failed file must never be promoted to its final name")
				}
				return
			}
			if readErr != nil {
				t.Fatalf("read result: %v", readErr)
			}
			if !bytes.Equal(body, data) {
				t.Error("the recovered download is not byte-exact")
			}
			if n := d.progress.doneBytes.Load(); n != int64(len(data)) {
				t.Errorf("doneBytes = %d, want %d", n, len(data))
			}
		})
	}
}

// Case 4b: the budget counts *consecutive* no-progress attempts. Twelve attempts is
// more than the old fixed budget of ten, but only three in a row wrote nothing, so the
// file has to finish — and each writing attempt must have moved the resume point.
func TestProgressResetsTheRetryBudget(t *testing.T) {
	data := testBody(300)
	fail := map[int]bool{1: true, 2: true, 3: true, 5: true, 6: true, 7: true, 9: true, 10: true, 11: true}
	h := newHub(t, data, func(n int, _ string) reply {
		if fail[n] {
			return reply{status: http.StatusRequestedRangeNotSatisfiable}
		}
		if n <= 11 {
			return reply{honorRange: true, writeBytes: 100} // trickle, then abort
		}
		return reply{honorRange: true}
	})
	d := h.downloader(t, int64(len(data)))
	if err := downloadOne(t, d); err != nil {
		t.Fatalf("an attempt that wrote bytes resets the budget; downloadFile: %v", err)
	}
	want := []string{
		"bytes=0-299", "bytes=0-299", "bytes=0-299", "bytes=0-299",
		"bytes=100-299", "bytes=100-299", "bytes=100-299", "bytes=100-299",
		"bytes=200-299", "bytes=200-299", "bytes=200-299", "bytes=200-299",
	}
	if got := h.ranges(); !reflect.DeepEqual(got, want) {
		t.Errorf("Range sequence = %q, want %q", got, want)
	}
	if body := readOrDie(t, filepath.Join(d.localDir, testFile)); !bytes.Equal(body, data) {
		t.Error("the trickle download is not byte-exact")
	}
}

// A busy answer must park the workers for what the server asked, then resume: this is
// the end-to-end path that serverPauseSeconds feeds into pauseAll.
func TestServerBusyAnswerPausesThenRetries(t *testing.T) {
	data := testBody(2000)
	h := newHub(t, data, func(n int, _ string) reply {
		if n <= 2 {
			return reply{status: http.StatusServiceUnavailable, retryAfter: "1"}
		}
		return reply{honorRange: true}
	})
	d := h.downloader(t, int64(len(data)))
	if err := downloadOne(t, d); err != nil {
		t.Fatalf("downloadFile: %v", err)
	}
	if got := h.ranges(); len(got) != 3 {
		t.Fatalf("requests = %q, want the two 503s to be retried", got)
	}
	if left := d.pausedFor(); left < 0 || left > time.Second {
		t.Errorf("the 1 s pause should be over by now, got %v", left)
	}
	if body := readOrDie(t, filepath.Join(d.localDir, testFile)); !bytes.Equal(body, data) {
		t.Error("the retried download is not byte-exact")
	}
}

// Case 3b: an error exit must persist the bookkeeping, so an interrupt costs ~0
// re-downloaded bytes instead of up to saveInterval per in-flight file — and a later
// process must resume from exactly there.
func TestBookkeepingSurvivesErrorExit(t *testing.T) {
	data := testBody(3000)
	dir := t.TempDir()
	// First attempt writes 1000 bytes (far below saveInterval) and aborts; everything
	// after that fails without progress, so the file is given up on with 1000 bytes on
	// disk that no periodic save would ever have recorded.
	h := newHub(t, data, func(n int, _ string) reply {
		if n == 1 {
			return reply{honorRange: true, writeBytes: 1000}
		}
		return reply{status: http.StatusRequestedRangeNotSatisfiable}
	})
	d := h.downloaderIn(t, dir, int64(len(data)))
	if err := downloadOne(t, d); err == nil {
		t.Fatal("expected the file to fail")
	}
	sc := loadSidecarFile(t, filepath.Join(dir, testFile+".part.json"))
	if len(sc.Segs) != 1 || sc.Segs[0].Done != 1000 {
		t.Fatalf("sidecar after the error exit = %+v, want segment 0 Done=1000", sc.Segs)
	}

	// The next "run" must resume at 1000, not at 0.
	h2 := newHub(t, data, func(int, string) reply { return reply{honorRange: true} })
	d2 := h2.downloaderIn(t, dir, int64(len(data)))
	if err := downloadOne(t, d2); err != nil {
		t.Fatalf("resumed downloadFile: %v", err)
	}
	if got := h2.ranges(); len(got) == 0 || got[0] != "bytes=1000-2999" {
		t.Errorf("first resumed request = %q, want bytes=1000-2999", got)
	}
	if body := readOrDie(t, filepath.Join(dir, testFile)); !bytes.Equal(body, data) {
		t.Error("the resumed download is not byte-exact")
	}
}

// Case 6: resume across processes. A .part + sidecar made by hand must be honoured: the
// first request starts at Done, not at 0.
func TestFirstRequestStartsAtSidecarDone(t *testing.T) {
	data := testBody(3000)
	h := newHub(t, data, func(int, string) reply { return reply{honorRange: true} })
	d := h.downloader(t, int64(len(data)))
	seedResume(t, d, data, 500)
	if err := downloadOne(t, d); err != nil {
		t.Fatalf("downloadFile: %v", err)
	}
	got := h.ranges()
	if len(got) == 0 {
		t.Fatal("no segment request was made")
	}
	if got[0] != "bytes=500-2999" {
		t.Errorf("first segment request = %q, want it to resume at Done=500", got[0])
	}
	if body := readOrDie(t, filepath.Join(d.localDir, testFile)); !bytes.Equal(body, data) {
		t.Error("the resumed file is not byte-exact")
	}
}

// Case 7 (BUG-4): a completed file leaves doneBytes equal to the file size, never the
// size plus the bytes already counted incrementally.
func TestDoneBytesCountedOnce(t *testing.T) {
	cases := []struct {
		name  string
		seed  int64 // bytes pre-seeded through .part + sidecar (0 = fresh download)
		abort bool  // inject one mid-body abort, so addBytes runs more than once
	}{
		{"fresh download", 0, false},
		{"with a mid-body abort", 0, true},
		{"resumed from a sidecar", 500, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			data := testBody(3000)
			h := newHub(t, data, func(n int, _ string) reply {
				if c.abort && n == 1 {
					return reply{honorRange: true, writeBytes: 1000}
				}
				return reply{honorRange: true}
			})
			d := h.downloader(t, int64(len(data)))
			if c.seed > 0 {
				seedResume(t, d, data, c.seed)
			}
			if err := downloadOne(t, d); err != nil {
				t.Fatalf("downloadFile: %v", err)
			}
			if got := d.progress.doneBytes.Load(); got != int64(len(data)) {
				t.Errorf("doneBytes = %d, want exactly the file size %d", got, len(data))
			}
			if got := d.progress.doneFiles.Load(); got != 1 {
				t.Errorf("doneFiles = %d, want 1", got)
			}
			if got, want := d.progress.resumedBytes.Load(), c.seed; got != want {
				t.Errorf("resumedBytes = %d, want %d", got, want)
			}
			if d.progress.doneBytes.Load() > d.progress.totalSize.Load() {
				t.Error("the byte counter exceeded the total, which is the BUG-4 symptom")
			}
		})
	}
}

// Case 5 (second half): the epoch-seconds reset headers and the precedence between
// them and Retry-After. The delay-seconds and HTTP-date forms of Retry-After are
// covered by TestRetryAfterSeconds in util_test.go.
func TestServerPauseSeconds(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	inSecs := func(d time.Duration) string {
		return strconv.FormatInt(now.Add(d).Unix(), 10)
	}
	cases := []struct {
		name   string
		header http.Header
		want   int
	}{
		{"no headers at all", http.Header{}, 0},
		{"empty Retry-After", http.Header{"Retry-After": {""}}, 0},
		{"delay seconds", http.Header{"Retry-After": {"30"}}, 30},
		{"http-date", http.Header{"Retry-After": {now.Add(70 * time.Second).UTC().Format(http.TimeFormat)}}, 70},
		{"Retry-After wins over the reset headers", http.Header{
			"Retry-After":       {"20"},
			"X-Ratelimit-Reset": {inSecs(time.Hour)},
		}, 20},
		{"X-RateLimit-Reset epoch", http.Header{"X-Ratelimit-Reset": {inSecs(90 * time.Second)}}, 90},
		{"RateLimit-Reset epoch", http.Header{"Ratelimit-Reset": {inSecs(120 * time.Second)}}, 120},
		{"reset already in the past", http.Header{"X-Ratelimit-Reset": {inSecs(-time.Minute)}}, 0},
		{"reset far ahead is clamped", http.Header{"X-Ratelimit-Reset": {inSecs(24 * time.Hour)}}, maxServerPause},
		{"junk Retry-After falls through to the reset", http.Header{
			"Retry-After":       {"later"},
			"X-Ratelimit-Reset": {inSecs(45 * time.Second)},
		}, 45},
	}
	for _, c := range cases {
		if got := serverPauseSeconds(c.header, now); got != c.want {
			t.Errorf("%s: serverPauseSeconds = %d, want %d", c.name, got, c.want)
		}
	}
}

// The epoch form on its own: epoch seconds, past, junk, sub-second.
func TestRateLimitResetSeconds(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		in   string
		want int
	}{
		{strconv.FormatInt(now.Add(60*time.Second).Unix(), 10), 60},
		{strconv.FormatInt(now.Add(1500*time.Millisecond).Unix(), 10), 1}, // a real future wait is never 0
		{strconv.FormatInt(now.Add(-time.Hour).Unix(), 10), 0},
		{"0", 0},
		{"", 0},
		{"not-a-number", 0},
		{strconv.FormatInt(now.Add(48*time.Hour).Unix(), 10), maxServerPause},
	}
	for _, c := range cases {
		if got := rateLimitResetSeconds(c.in, now); got != c.want {
			t.Errorf("rateLimitResetSeconds(%q) = %d, want %d", c.in, got, c.want)
		}
	}
}

// Only a wait the server asked for may park the workers; the 5xx default stays short.
func TestPauseAllKeepsTheMaximum(t *testing.T) {
	d := &downloader{}
	if got := d.pausedFor(); got != 0 {
		t.Fatalf("a fresh downloader should not be paused, got %v", got)
	}
	d.pauseAll(0) // no server guidance is not a pause
	if got := d.pausedFor(); got != 0 {
		t.Errorf("pauseAll(0) paused for %v", got)
	}
	d.pauseAll(5) // our own 5xx default
	if got := d.pausedFor(); got <= 0 || got > 5*time.Second {
		t.Errorf("pauseAll(5) paused for %v, want (0,5s]", got)
	}
	d.pauseAll(300) // a wait the server actually asked for
	if got := d.pausedFor(); got <= 299*time.Second || got > 300*time.Second {
		t.Errorf("pauseAll(300) paused for %v, want ~300s", got)
	}
	d.pauseAll(10) // max wins: a shorter wait must not shorten the pause
	if got := d.pausedFor(); got < 200*time.Second {
		t.Errorf("a shorter wait must not shorten the pause, got %v", got)
	}
}

// Case 3e: credentials follow a redirect only when it stays on the endpoint origin.
func TestRedirectKeepsTokenOnlySameOrigin(t *testing.T) {
	const token = "secret-repo-token"
	data := testBody(512)

	t.Run("relative location keeps the token", func(t *testing.T) {
		h := newHub(t, data, func(int, string) reply { return reply{honorRange: true} })
		h.location = func(*http.Request) string { return "/cdn/" + testFile }
		d := h.downloader(t, int64(len(data)))
		d.opts.token = token
		if err := downloadOne(t, d); err != nil {
			t.Fatalf("downloadFile: %v", err)
		}
		assertAllBearer(t, h.authHeaders(), token)
	})

	t.Run("same-host absolute location keeps the token", func(t *testing.T) {
		h := newHub(t, data, func(int, string) reply { return reply{honorRange: true} })
		h.location = func(*http.Request) string { return h.srv.URL + "/cdn/" + testFile }
		d := h.downloader(t, int64(len(data)))
		d.opts.token = token
		if err := downloadOne(t, d); err != nil {
			t.Fatalf("downloadFile: %v", err)
		}
		assertAllBearer(t, h.authHeaders(), token)
	})

	t.Run("foreign host drops the token", func(t *testing.T) {
		var mu sync.Mutex
		var sawAuth string
		cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			sawAuth = r.Header.Get("Authorization")
			mu.Unlock()
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.WriteHeader(http.StatusOK)
			w.Write(data)
		}))
		t.Cleanup(cdn.Close)

		h := newHub(t, data, func(int, string) reply { return reply{honorRange: true} })
		h.location = func(*http.Request) string { return cdn.URL + "/cdn/" + testFile }
		d := h.downloader(t, int64(len(data)))
		d.opts.token = token
		if err := downloadOne(t, d); err != nil {
			t.Fatalf("download via the foreign host: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if sawAuth != "" {
			t.Errorf("the repo token leaked to the redirect target: %q", sawAuth)
		}
		if got := h.authHeaders(); len(got) != 0 {
			t.Errorf("segment requests went to the origin after all: %q", got)
		}
		if body := readOrDie(t, filepath.Join(d.localDir, testFile)); !bytes.Equal(body, data) {
			t.Error("the cross-host download did not produce the served bytes")
		}
	})
}

func assertAllBearer(t *testing.T, got []string, token string) {
	t.Helper()
	if len(got) == 0 {
		t.Fatal("no segment request reached the server")
	}
	for i, h := range got {
		if want := "Bearer " + token; h != want {
			t.Errorf("segment request %d Authorization = %q, want %q", i, h, want)
		}
	}
}

// The default-deny rule itself, including the known-foreign hosts.
func TestKeepAuthOnRedirect(t *testing.T) {
	const endpoint = "https://huggingface.co"
	cases := []struct {
		target string
		want   bool
	}{
		{"/cdn/config.json", true},                       // relative Location
		{"https://huggingface.co/resolve/x", true},       // same origin
		{"https://HUGGINGFACE.CO/resolve/x", true},       // host comparison ignores case
		{"https://huggingface.co:443/resolve/x", true},   // the scheme default spelled out
		{"https://cdn-lfs.hf.co/x/y", false},             // LFS CDN
		{"https://cdn-lfs-us-1.hf.co/x/y", false},        // LFS CDN, another region
		{"https://d1234.cloudfront.net/x", false},        // CloudFront
		{"https://bucket.s3.amazonaws.com/x", false},     // S3
		{"https://huggingface.co.evil.example/x", false}, // the suffix trick
		{"https://huggingface.co:8443/resolve/x", false}, // another port is another origin
		{"http://huggingface.co/resolve/x", false},       // a downgrade is not the same origin
		{"https://mirror.example/resolve/x", false},      // a different mirror is a different origin
	}
	for _, c := range cases {
		u, err := url.Parse(c.target)
		if err != nil {
			t.Fatalf("bad test target %q: %v", c.target, err)
		}
		if got := keepAuthOnRedirect(endpoint, u); got != c.want {
			t.Errorf("keepAuthOnRedirect(%q) = %v, want %v", c.target, got, c.want)
		}
	}
	if keepAuthOnRedirect(endpoint, nil) {
		t.Error("a nil target must never get the token")
	}
	if keepAuthOnRedirect("::not a url::", mustParse(t, "https://huggingface.co/x")) {
		t.Error("an unparsable endpoint must default to deny")
	}
}

func mustParse(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse %q: %v", raw, err)
	}
	return u
}

// --- WP5: correctness fixes found by review of WP1-WP3 -------------------------------

// fileHub is the multi-file sibling of hub: one server, several repo paths, each with its
// own body and its own per-file request counter. The single-file hub cannot express a
// concurrent run, which is exactly the gap that let finding 1 survive the WP3 suite.
type fileHub struct {
	t      *testing.T
	srv    *httptest.Server
	data   map[string][]byte
	script func(path string, req int, rangeHeader string) reply

	mu       sync.Mutex
	reqs     map[string]int
	byFile   map[string][]string // Range header of every /cdn request, per file
	probes   int
	aborts   int // responses deliberately cut short
	expired  int // 410 answers, i.e. forced re-resolves
	inflight int // body requests being served right now
	peak     int // highest number of simultaneous body requests
}

func newFileHub(t *testing.T, data map[string][]byte, script func(string, int, string) reply) *fileHub {
	t.Helper()
	fh := &fileHub{t: t, data: data, script: script, reqs: map[string]int{}, byFile: map[string][]string{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/cdn/", fh.serveBody)
	mux.HandleFunc("/", fh.serveResolve)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	fh.srv = srv
	return fh
}

// name maps both URL shapes back to the repo path: /cdn/<path> for body requests and
// /<org>/<repo>/resolve/<pinned-revision>/<path> for the identity probe.
func (fh *fileHub) name(r *http.Request) string {
	if p, ok := strings.CutPrefix(r.URL.Path, "/cdn/"); ok {
		return p
	}
	if _, rest, ok := strings.Cut(r.URL.Path, "/resolve/"); ok {
		rev, file, _ := strings.Cut(rest, "/")
		if isFullSHA(rev) {
			return file // the engine asks for the commit it pinned
		}
		return rest
	}
	return r.URL.Path
}

func (fh *fileHub) serveResolve(w http.ResponseWriter, r *http.Request) {
	name := fh.name(r)
	fh.mu.Lock()
	fh.probes++
	fh.mu.Unlock()
	data, ok := fh.data[name]
	if !ok {
		// Loudly, so a name mismatch cannot masquerade as a zero-byte file.
		http.NotFound(w, r)
		return
	}
	w.Header().Set("X-Repo-Commit", testCommit)
	w.Header().Set("X-Linked-Etag", testEtagFor(data))
	w.Header().Set("X-Linked-Size", strconv.Itoa(len(data)))
	w.Header().Set("Location", "/cdn/"+name)
	w.WriteHeader(http.StatusFound)
}

func (fh *fileHub) serveBody(w http.ResponseWriter, r *http.Request) {
	name := fh.name(r)
	whole, ok := fh.data[name]
	if !ok {
		http.NotFound(w, r)
		w.Write([]byte("unknown file " + name))
		return
	}
	rg := r.Header.Get("Range")
	fh.mu.Lock()
	fh.reqs[name]++
	n := fh.reqs[name]
	fh.byFile[name] = append(fh.byFile[name], rg)
	rep := fh.script(name, n, rg)
	fh.inflight++
	if fh.inflight > fh.peak {
		fh.peak = fh.inflight
	}
	fh.mu.Unlock()

	if rep.status != 0 {
		fh.count(&fh.expired)
		w.WriteHeader(rep.status)
		fmt.Fprint(w, "scripted failure")
		return
	}
	defer func() {
		fh.mu.Lock()
		fh.inflight--
		fh.mu.Unlock()
	}()
	body, status := whole, http.StatusOK
	if rg != "" && rep.honorRange {
		lo, hi, ok := parseTestRange(rg, int64(len(whole)))
		if !ok {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		body = whole[lo : hi+1]
		status = http.StatusPartialContent
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", lo, hi, len(whole)))
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	keep := len(body)
	if rep.writeBytes > 0 && rep.writeBytes < int64(keep) {
		keep = int(rep.writeBytes)
		fh.count(&fh.aborts)
	}
	w.Write(body[:keep])
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

func (fh *fileHub) count(field *int) {
	fh.mu.Lock()
	*field++
	fh.mu.Unlock()
}

func (fh *fileHub) counts() (probes, aborts, expired, peak int) {
	fh.mu.Lock()
	defer fh.mu.Unlock()
	return fh.probes, fh.aborts, fh.expired, fh.peak
}

func (fh *fileHub) fileRanges(name string) []string {
	fh.mu.Lock()
	defer fh.mu.Unlock()
	return append([]string(nil), fh.byFile[name]...)
}

// downloader builds an engine for the whole file set, with the -x/-j the caller wants.
func (fh *fileHub) downloader(t *testing.T, threads, jobs int) *downloader {
	t.Helper()
	names := make([]string, 0, len(fh.data))
	for n := range fh.data {
		names = append(names, n)
	}
	sort.Strings(names)
	m := &manifest{TotalFiles: len(names)}
	var total int64
	for _, n := range names {
		m.Files = append(m.Files, manifestFile{Path: n, Size: int64(len(fh.data[n]))})
		total += int64(len(fh.data[n]))
	}
	m.TotalSize = total
	o := &options{
		repoID:     "test/repo",
		revision:   testCommit,
		endpoint:   fh.srv.URL,
		threads:    threads,
		concurrent: jobs,
	}
	c := newClient(o, t.TempDir())
	c.setCommit(testCommit)
	c.manifest = m // loadOrWalk does this in a real run; patchSize needs the link
	return newDownloader(o, c, t.TempDir(), 0, m)
}

// captureStdout runs fn with os.Stdout redirected to a pipe and returns what was written.
// The pipe is drained by the caller after the writer is closed: reading it from a
// goroutine that may not have started yet is a race that returns an empty capture.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	fn()
	os.Stdout = old
	if err := w.Close(); err != nil {
		t.Fatalf("close capture pipe: %v", err)
	}
	defer r.Close()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read capture pipe: %v", err)
	}
	return string(out)
}

// Finding 1 (CRITICAL). A 200 answer to a ranged request carries the file from absolute
// byte 0, so it may only be streamed into offset 0. The WP3 condition (`off ==
// seg.Start`) accepted it for any segment whose Start > 0, wrote the file's opening bytes
// into the middle of the file, reported success (which cleared the ignored-Range counter,
// so the sequential fallback never ran) and promoted a corrupt file.
func TestUnrangedBodyNeverWrittenIntoMidFile(t *testing.T) {
	withSegmentSizes(t, 1000, 1000) // 3000 bytes -> segments [0,999] [1000,1999] [2000,2999]
	data := testBody(3000)
	// The server ignores Range on every request and answers with the whole body.
	h := newHub(t, data, func(int, string) reply { return reply{} })
	d := h.downloader(t, int64(len(data))) // threads:1, so the segment order is deterministic
	if err := downloadOne(t, d); err != nil {
		t.Fatalf("downloadFile: %v", err)
	}
	got := readOrDie(t, filepath.Join(d.localDir, testFile))
	if !bytes.Equal(got, data) {
		t.Fatalf("the promoted file is not byte-exact: it holds %q at offset 1000, want %q", got[1000:1010], data[1000:1010])
	}
	// Segment 0 (off == 0) may legitimately take the unranged body; segment 1 must not,
	// and the second refusal is what switches the file to one contiguous stream.
	want := []string{"bytes=0-999", "bytes=1000-1999", "bytes=1000-1999", ""}
	if rq := h.ranges(); !reflect.DeepEqual(rq, want) {
		t.Errorf("Range sequence = %q, want %q", rq, want)
	}
	// The fallback rewrote segment 0's bytes; only fresh bytes may be credited.
	if n := d.progress.doneBytes.Load(); n != int64(len(data)) {
		t.Errorf("doneBytes = %d, want %d", n, len(data))
	}
}

// Finding 2 (HIGH). A sidecar is only evidence about bytes that are *in* the .part. Here
// the user deleted the .part but not the sidecar: the engine must not resume a file it
// cannot find, and above all must not promote the all-zero file O_CREATE produces.
func TestSidecarWithoutItsPartFileIsDiscarded(t *testing.T) {
	data := testBody(3000)
	h := newHub(t, data, func(int, string) reply { return reply{honorRange: true} })
	d := h.downloader(t, int64(len(data)))
	final, err := d.finalPath(testFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(final), 0o755); err != nil {
		t.Fatal(err)
	}
	// "Everything is already on disk" — and no .part at all.
	writeSidecar(t, final+".part.json", sidecar{
		Version: sidecarVersion, Commit: testCommit, Etag: testEtagFor(data), Size: int64(len(data)),
		Segs: []segState{{Start: 0, End: int64(len(data)) - 1, Done: int64(len(data))}},
	})
	if err := downloadOne(t, d); err != nil {
		t.Fatalf("downloadFile: %v", err)
	}
	if got := h.ranges(); len(got) == 0 || got[0] != "bytes=0-2999" {
		t.Errorf("Range sequence = %q, want a full fetch from 0", got)
	}
	if body := readOrDie(t, final); !bytes.Equal(body, data) {
		t.Errorf("a zero-filled file was promoted (%d bytes, first diff at %d)", len(body), firstDiff(body, data))
	}
}

// Finding 2, second case: the .part is shorter than the size the sidecar was written
// for. Extending it with a hole and keeping the stored Done is what turns the resume into
// a corrupt promote.
func TestShortPartFileIsNotTrusted(t *testing.T) {
	data := testBody(3000)
	h := newHub(t, data, func(int, string) reply { return reply{honorRange: true} })
	d := h.downloader(t, int64(len(data)))
	final, err := d.finalPath(testFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(final+".part", data[:1000], 0o644); err != nil {
		t.Fatal(err)
	}
	writeSidecar(t, final+".part.json", sidecar{
		Version: sidecarVersion, Commit: testCommit, Etag: testEtagFor(data), Size: int64(len(data)),
		Segs: []segState{{Start: 0, End: int64(len(data)) - 1, Done: int64(len(data))}},
	})
	if err := downloadOne(t, d); err != nil {
		t.Fatalf("downloadFile: %v", err)
	}
	if got := h.ranges(); len(got) == 0 || got[0] != "bytes=0-2999" {
		t.Errorf("Range sequence = %q, want the short .part to restart from 0", got)
	}
	if body := readOrDie(t, final); !bytes.Equal(body, data) {
		t.Errorf("the short .part was kept and promoted; first diff at %d", firstDiff(body, data))
	}
}

// A .part of exactly the right length whose sidecar says a segment is short must NOT be
// promoted: the length check alone can never fail, so the Σ Done gate (finding 4) is what
// stands between a half-written file and the final name.
func TestFinalizeRefusesWhenASegmentIsShort(t *testing.T) {
	withSegmentSizes(t, 1000, 1000)
	data := testBody(2500) // three segments; the last one is 500 bytes
	h := newHub(t, data, func(int, string) reply { return reply{honorRange: true} })
	d := h.downloader(t, int64(len(data)))
	final, err := d.finalPath(testFile)
	if err != nil {
		t.Fatal(err)
	}
	// The file is complete in *length* and even in content — only the bookkeeping knows
	// that the last 100 bytes were never written by anyone.
	if err := os.WriteFile(final+".part", data, 0o644); err != nil {
		t.Fatal(err)
	}
	writeSidecar(t, final+".part.json", sidecar{
		Version: sidecarVersion, Commit: testCommit, Etag: testEtagFor(data), Size: int64(len(data)),
		Segs: []segState{{Start: 0, End: 999, Done: 1000}, {Start: 1000, End: 1999, Done: 1000}, {Start: 2000, End: 2499, Done: 400}},
	})
	info := &fileInfo{commit: testCommit, etag: testEtagFor(data), size: int64(len(data))}
	store, err := openFileStore(final+".part", final+".part.json", info, computeSegments(int64(len(data))))
	if err != nil {
		t.Fatal(err)
	}
	defer store.close()
	if done, short := store.segmentsComplete(); done != 2400 || short != 100 {
		t.Fatalf("segmentsComplete = (%d,%d), want (2400,100) — the sidecar was not trusted", done, short)
	}
	err = d.finalize(context.Background(), store, final, int64(len(data)))
	if err == nil {
		t.Fatal("finalize promoted a file whose segment bookkeeping is short")
	}
	if !strings.Contains(err.Error(), "2400/2500") {
		t.Errorf("finalize error = %v, want it to quote the accounted bytes", err)
	}
	if _, err := os.Stat(final); !os.IsNotExist(err) {
		t.Error("the .part must not be renamed while a segment is short")
	}
	// Still resumable: the sidecar survives, and says exactly what is missing.
	if sc := loadSidecarFile(t, final+".part.json"); sc.Segs[2].Done != 400 {
		t.Errorf("sidecar after the refused finalize = %+v", sc.Segs)
	}
	// And the gate does not fire on an honest, complete store.
	store2, err := openFileStore(final+".part", final+".part.json", info, computeSegments(int64(len(data))))
	if err != nil {
		t.Fatal(err)
	}
	defer store2.close()
	store2.side.Segs[2].Done = 500 // the missing bytes arrive
	if err := d.finalize(context.Background(), store2, final, int64(len(data))); err != nil {
		t.Errorf("finalize refused a complete file: %v", err)
	}
}

// Finding 5 (belt and braces): a resolve answering a different commit than the run is
// pinned to must fail the file instead of mixing two revisions into one .part.
func TestResolveCommitMustMatchThePin(t *testing.T) {
	data := testBody(2000)
	h := newHub(t, data, func(int, string) reply { return reply{honorRange: true} })
	h.commitHeader = shaB // the branch moved between pinning and this resolve
	d := h.downloader(t, int64(len(data)))
	err := downloadOne(t, d)
	if !errors.Is(err, errChanged) {
		t.Fatalf("downloadFile error = %v, want errChanged", err)
	}
	if got := h.ranges(); len(got) != 0 {
		t.Errorf("segment requests after a commit mismatch = %q, want none", got)
	}
	final := filepath.Join(d.localDir, testFile)
	if _, err := os.Stat(final); !os.IsNotExist(err) {
		t.Error("no file may be created for a revision mismatch")
	}
	if _, err := os.Stat(final + ".part"); !os.IsNotExist(err) {
		t.Error("no .part may be created for a revision mismatch")
	}
}

// Finding 6: the free-space pre-check must charge the bytes a resume still needs, not the
// whole file. WP6/4 tightened it to agree with the engine: a `.part` whose length is not
// the file's size, or a sidecar from another commit, is bookkeeping openFileStore/loadSidecar
// would throw away, so it credits nothing.
func TestResumeCredit(t *testing.T) {
	dir := t.TempDir()
	final := filepath.Join(dir, "model.bin")
	part, side := final+".part", final+".part.json"
	const size = 3000

	if got := resumeCredit(part, side, size, testCommit); got != 0 {
		t.Errorf("without a .part the credit must be 0, got %d", got)
	}
	// A .part with no sidecar: nobody can say what is real in it.
	if err := os.WriteFile(part, testBody(size), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := resumeCredit(part, side, size, testCommit); got != 0 {
		t.Errorf("without a sidecar the credit must be 0, got %d", got)
	}
	writeSidecar(t, side, sidecar{
		Version: sidecarVersion, Commit: testCommit, Etag: testEtag, Size: size,
		Segs: []segState{{Start: 0, End: 1999, Done: 1000}, {Start: 2000, End: 2999, Done: 200}},
	})
	if got := resumeCredit(part, side, size, testCommit); got != 1200 {
		t.Errorf("resumeCredit = %d, want 1200", got)
	}
	// An unpinned run (no commit to agree with) trusts the commit the sidecar carries.
	if got := resumeCredit(part, side, size, ""); got != 1200 {
		t.Errorf("unpinned credit = %d, want 1200", got)
	}
	// A sidecar belonging to another size (the file changed upstream) credits nothing.
	writeSidecar(t, side, sidecar{
		Version: sidecarVersion, Commit: testCommit, Etag: testEtag, Size: 4000,
		Segs: []segState{{Start: 0, End: 3999, Done: 4000}},
	})
	if got := resumeCredit(part, side, size, testCommit); got != 0 {
		t.Errorf("a foreign-size sidecar credited %d bytes, want 0", got)
	}
	// WP6/4: a sidecar from another commit is refused by loadSidecar, so crediting any of
	// its bytes would under-charge the pre-check for a download that restarts at 0.
	writeSidecar(t, side, sidecar{
		Version: sidecarVersion, Commit: shaB, Etag: testEtag, Size: size,
		Segs: []segState{{Start: 0, End: size - 1, Done: size}},
	})
	if got := resumeCredit(part, side, size, testCommit); got != 0 {
		t.Errorf("a sidecar of commit %s credited %d in a run pinned to %s, want 0", shortSHA(shaB), got, shortSHA(testCommit))
	}
	// WP6/4: a .part of the wrong length is the case openFileStore truncates and restarts,
	// so an over-claiming sidecar no longer gets to keep a partial credit.
	writeSidecar(t, side, sidecar{
		Version: sidecarVersion, Commit: testCommit, Etag: testEtag, Size: size,
		Segs: []segState{{Start: 0, End: size - 1, Done: size}},
	})
	if err := os.Truncate(part, 500); err != nil {
		t.Fatal(err)
	}
	if got := resumeCredit(part, side, size, testCommit); got != 0 {
		t.Errorf("a 500-byte .part for a %d-byte file credited %d, want 0", size, got)
	}
	// Junk is not fatal, it is just no credit.
	if err := os.WriteFile(side, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := resumeCredit(part, side, size, testCommit); got != 0 {
		t.Errorf("an unparsable sidecar credited %d, want 0", got)
	}
}

// The scenario finding 6 describes: a 10 GiB file 8 GiB resumed, 2.5 GiB free. Charged in
// full it is a hard abort; charged as the remaining 2 GiB it is (at most) a warning.
func TestFreeSpaceCheckUsesResumeCredit(t *testing.T) {
	dir := t.TempDir()
	final := filepath.Join(dir, "huge.safetensors")
	const size = int64(10 << 30)
	if err := os.WriteFile(final+".part", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// The engine pre-truncates a .part to the file's full length and fills it in place, so
	// "8 of 10 GiB done" is a 10 GiB sparse file whose sidecar accounts for 8 GiB.
	if err := os.Truncate(final+".part", size); err != nil {
		t.Skipf("no sparse 10 GiB file here: %v", err)
	}
	t.Cleanup(func() { os.Remove(final + ".part") })
	writeSidecar(t, final+".part.json", sidecar{
		Version: sidecarVersion, Commit: testCommit, Etag: testEtag, Size: size,
		Segs: []segState{{Start: 0, End: size/2 - 1, Done: 4 << 30}, {Start: size / 2, End: size - 1, Done: 4 << 30}},
	})
	credit := resumeCredit(final+".part", final+".part.json", size, testCommit)
	if credit != 8<<30 {
		t.Fatalf("resume credit = %d, want 8 GiB", credit)
	}
	free := int64(25 << 30 / 10) // 2.5 GiB
	if _, abort := freeSpacePolicy(free, size, size, "huge.safetensors"); !abort {
		t.Error("the unhealed check should abort: that is the bug being fixed")
	}
	remaining := size - credit
	msg, abort := freeSpacePolicy(free, remaining, remaining, "huge.safetensors")
	if abort {
		t.Errorf("resuming must not abort when the remainder fits: %s", msg)
	}
}

// The concurrency the WP3 suite never exercised: runAll over several files, several
// segments each, several segment threads and several files at once, with mid-body aborts
// and expired-URL re-resolves injected throughout. Under -race this is the test that keeps
// the shared fileStore, sidecar and progress counters honest.
func TestRunAllStressConcurrentSegments(t *testing.T) {
	withSegmentSizes(t, 1000, 1000) // every fixture below gets at least two segments
	files := map[string][]byte{
		"alpha.json":     testBody(2500),
		"beta.json":      testBody(3000),
		"sub/gamma.json": testBody(1500),
	}
	h := newFileHub(t, files, func(name string, n int, _ string) reply {
		switch n % 5 {
		case 2:
			return reply{honorRange: true, writeBytes: 300} // mid-body abort
		case 3:
			return reply{status: http.StatusRequestedRangeNotSatisfiable} // signed URL expired
		default:
			return reply{honorRange: true}
		}
	})
	d := h.downloader(t, 4, 3) // -x 4 x -j 3
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if err := d.runAll(ctx); err != nil {
		t.Fatalf("runAll: %v", err)
	}
	var total int64
	for name, want := range files {
		total += int64(len(want))
		got := readOrDie(t, filepath.Join(d.localDir, filepath.FromSlash(name)))
		if !bytes.Equal(got, want) {
			t.Errorf("%s is not byte-exact (%d bytes, first diff at %d)", name, len(got), firstDiff(got, want))
		}
		// Every segment request of a resumed attempt must start where bytes left off.
		if rq := h.fileRanges(name); len(rq) < 2 {
			t.Errorf("%s: only %d segment requests (%q): the injected faults did not reach this file", name, len(rq), rq)
		}
	}
	if got := d.progress.doneBytes.Load(); got != total {
		t.Errorf("doneBytes = %d, want %d (every byte exactly once)", got, total)
	}
	if got, want := d.progress.doneFiles.Load(), int64(len(files)); got != want {
		t.Errorf("doneFiles = %d, want %d", got, want)
	}
	if got := d.progress.totalSize.Load(); got != total {
		t.Errorf("totalSize = %d, want %d", got, total)
	}
	// The faults really were injected, or the stress proved nothing.
	probes, aborts, expired, peak := h.counts()
	if probes < len(files)+3 || aborts < 3 || expired < 3 {
		t.Errorf("injected faults: %d resolves, %d mid-body aborts, %d expired URLs; want >=3 of each", probes, aborts, expired)
	}
	// -x 4 x -j 3 has to mean *simultaneous* requests, or the test is not the
	// concurrency test the WP5 coverage requirement asks for.
	t.Logf("concurrency: peak simultaneous segment requests = %d, resolves = %d, mid-body aborts = %d, expired URLs = %d", peak, probes, aborts, expired)
	if peak < 2 {
		t.Errorf("the peak number of simultaneous segment requests was %d: the run never went concurrent", peak)
	}
	// Nothing may survive a completed run: no .part, no sidecar, no tmp.
	var leftovers []string
	err := filepath.WalkDir(d.localDir, func(p string, de os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !de.IsDir() && (strings.HasSuffix(p, ".part") || strings.HasSuffix(p, ".part.json") || strings.HasSuffix(p, ".part.json.tmp")) {
			leftovers = append(leftovers, p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(leftovers) != 0 {
		t.Errorf("a completed run left bookkeeping behind: %q", leftovers)
	}
}

// Findings 3 and 12 end to end: a size discovered at resolve time heals the manifest
// entry, the manifest total, the manifest file on disk and the run's progress total.
func TestPatchedSizeHealsManifestAndProgressTotal(t *testing.T) {
	data := testBody(3000)
	h := newHub(t, data, func(int, string) reply { return reply{honorRange: true} })
	// The listing says 2000; the resolve answers X-Linked-Size: 3000.
	d := h.downloader(t, 2000)
	if err := downloadOne(t, d); err != nil {
		t.Fatalf("downloadFile: %v", err)
	}
	if got := d.progress.totalSize.Load(); got != 3000 {
		t.Errorf("progress total = %d, want the corrected 3000", got)
	}
	if got := d.client.manifest.Files[0].Size; got != 3000 {
		t.Errorf("manifest entry size = %d, want 3000", got)
	}
	if got := d.client.manifest.TotalSize; got != 3000 {
		t.Errorf("manifest TotalSize = %d, want 3000 (finding 12 heals it too)", got)
	}
	saved := &manifest{}
	raw, err := os.ReadFile(filepath.Join(d.client.stateDir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, saved); err != nil {
		t.Fatalf("manifest.json is not valid JSON: %v", err)
	}
	if saved.TotalSize != 3000 || saved.Files[0].Size != 3000 {
		t.Errorf("manifest.json on disk = %+v total %d, want the healed values", saved.Files, saved.TotalSize)
	}
	// doneBytes must equal the bytes actually transferred, and now fits the total.
	if got := d.progress.doneBytes.Load(); got != 3000 || got > d.progress.totalSize.Load() {
		t.Errorf("doneBytes = %d, want 3000 and <= total", got)
	}
	if body := readOrDie(t, filepath.Join(d.localDir, testFile)); !bytes.Equal(body, data) {
		t.Error("the file is not byte-exact after a size patch")
	}
}

// Finding 11: the pause announcement is claimed with a CAS, so N workers hitting a 429 at
// the same instant print one line, and a shorter pause never prints another.
func TestPauseAnnouncementIsClaimedOnce(t *testing.T) {
	d := &downloader{}
	until := time.Now().Add(120 * time.Second).UnixNano()
	// Sixteen workers released at the same instant: the claim is made with a CAS, so
	// exactly one of them prints. (The old load-then-store form is not deterministically
	// reproducible in a test — the window is nanoseconds — but the CAS makes the
	// "exactly one" contract structural rather than a matter of luck.)
	out := captureStdout(t, func() {
		const callers = 16
		var wg sync.WaitGroup
		var won atomic.Int64
		start := make(chan struct{})
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start // all callers are released at the same instant
				if d.announcePause(until, 120) {
					won.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()
		if got := won.Load(); got != 1 {
			t.Errorf("%d callers announced the same pause, want exactly 1", got)
		}
	})
	if n := strings.Count(out, "server asked us to wait"); n != 1 {
		t.Errorf("the pause was announced %d times: %q", n, out)
	}
	if d.announcePause(until-int64(time.Second), 61) {
		t.Error("a pause shorter than one already announced must not be announced again")
	}
	if !d.announcePause(until+int64(180*time.Second), 300) {
		t.Error("a genuinely longer pause must be announced")
	}
	// pauseAll keeps the same rule: a shorter second pause does not move the deadline, so
	// it must not print a second line.
	out = captureStdout(t, func() {
		d.pauseAll(400)
		d.pauseAll(300)
	})
	if n := strings.Count(out, "server asked us to wait"); n != 1 {
		t.Errorf("pauseAll pair printed %d lines, want 1: %q", n, out)
	}
}

// firstDiff returns the index of the first byte where got and want differ, or -1.
func firstDiff(got, want []byte) int {
	for i := 0; i < len(got) && i < len(want); i++ {
		if got[i] != want[i] {
			return i
		}
	}
	if len(got) != len(want) {
		return min(len(got), len(want))
	}
	return -1
}
