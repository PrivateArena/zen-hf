package main

// Download engine: per-file resolve (identity + signed CDN URL), sparse .part file with a
// JSON sidecar tracking segment progress, parallel segment workers, retry with backoff,
// 429 pause, stall watchdog, and one global token-bucket rate limiter.

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// segSize and singleFileMax are variables, not constants: they are the seam the tests
// use to make a few-kilobyte fixture exercise the multi-segment code paths (WP5 test
// requirement). Production never writes them; a test that changes them restores the
// value with a defer, and the suite runs tests sequentially (no t.Parallel anywhere).
var (
	segSize       = int64(32 << 20) // segments larger than this are split; fast connections steal work
	singleFileMax = int64(16 << 20) // files up to this size download as one segment
)

const (
	saveInterval = 8 << 20 // persist the sidecar every this many bytes per file
	stallTimeout = 30 * time.Second
	readChunk    = 32 << 10 // rate limiter granularity

	// maxNoProgress is the retry budget proper: consecutive attempts that
	// wrote not a single byte (WP3a). An attempt that wrote ≥1 byte resets it, so a
	// slow-but-winning link is never abandoned.
	maxNoProgress = 10
	// maxTotalAttempts is the absolute per-segment loop guard: a server that trickles
	// one byte per response would otherwise keep a segment alive forever.
	maxTotalAttempts = 200
	// rangeIgnoredFallback is how many consecutive "200 to a ranged request" answers
	// one file tolerates before it stops asking for ranges (WP3c).
	rangeIgnoredFallback = 2
)

// Retry classifiers.
var (
	errURLExpired   = errors.New("CDN URL expired")       // re-resolve and retry at once
	errServerBusy   = errors.New("server busy")           // waitPause honors Retry-After/backoff
	errStall        = errors.New("stalled")               // idle watchdog fired; retry promptly
	errChanged      = errors.New("file changed upstream") // identity/size drift; fail fast, re-run
	errRangeIgnored = errors.New("server ignored Range")  // 200 to a ranged request; after a few, stream the file whole
)

const sidecarVersion = 1

type fileInfo struct {
	commit string
	etag   string
	size   int64
	url    string // CDN URL, or the resolve URL when served directly
	auth   bool   // send the Bearer header on segment requests (same-host case)
}

// segTarget wraps the per-file resolve result; segment workers share it and may replace
// it when a signed URL expires, so all access is mutex-guarded.
type segTarget struct {
	mu   sync.Mutex
	info fileInfo
	// rangeIgnored counts consecutive "200 to a ranged request" answers for this
	// file (WP3c). Any byte streamed on a 206 resets it.
	rangeIgnored int
}

func (t *segTarget) get() fileInfo {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.info
}

func (t *segTarget) set(i fileInfo) {
	t.mu.Lock()
	t.info = i
	t.mu.Unlock()
}

// noteRangeIgnored records one ignored Range and returns how many ran in a row.
func (t *segTarget) noteRangeIgnored() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.rangeIgnored++
	return t.rangeIgnored
}

// rangeIgnoredCount returns how many ignored Ranges ran in a row for this file.
func (t *segTarget) rangeIgnoredCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.rangeIgnored
}

// clearRangeIgnored forgets the ignored ranges: the server just served a real 206.
func (t *segTarget) clearRangeIgnored() {
	t.mu.Lock()
	t.rangeIgnored = 0
	t.mu.Unlock()
}

type segState struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"` // inclusive
	Done  int64 `json:"done"`
}

type sidecar struct {
	Version int        `json:"v"`
	Commit  string     `json:"commit"`
	Etag    string     `json:"etag"`
	Size    int64      `json:"size"`
	Segs    []segState `json:"segs"`
}

type downloader struct {
	opts     *options
	client   *client
	localDir string
	limit    *limiter
	http     *http.Client // segment GETs: HTTP/1.1, follows redirects
	headHTTP *http.Client // resolve: stops at the first response (the redirect)
	manifest *manifest
	progress *progress
	// verifier is --verify's policy and its counters (WP4a): the run's files are hashed
	// once each, at finalize, and --verify=all adds the already-complete ones.
	verifier *verifier
	// Scratch naming for this run (WP6/11): normally ".part"/".part.json", switched to
	// ".zen.part"/".zen.part.json" when the listing itself contains a path that would
	// collide with the defaults. Decided once, from the manifest, so every file of a run
	// uses the same suffix and a resume of the same listing picks the same names.
	partSuffix string
	sideSuffix string
	// refetches names the files --verify=all refused to trust (WP6/1). They stay on disk
	// exactly where they are until a verified replacement exists, so the engine must not
	// treat "the size matches" as "done" for them. Written by planWork, read by the
	// workers it scheduled: planWork finishes before any worker starts.
	refetches map[string]bool
	// forceErrors records a --force removal that failed, keyed by repo path, so the file
	// is reported as a per-file failure instead of the run dying at os.Rename (WP6/7).
	forceErrors map[string]error
	sem         chan struct{} // -j file semaphore
	pauseUntil  atomic.Int64
	// pauseAnnounced is the pause deadline (unix nanos) already reported to the user,
	// so one long server-imposed wait prints one line instead of one per worker.
	pauseAnnounced atomic.Int64
}

func newDownloader(o *options, c *client, localDir string, limitBytes int64, m *manifest) *downloader {
	tr := &http.Transport{
		MaxIdleConns:          o.concurrent*o.threads + 16,
		MaxConnsPerHost:       o.concurrent*o.threads + 16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
		// HTTP/1.1 only: HTTP/2 would multiplex all segments onto one TCP connection,
		// defeating per-segment parallelism and retry isolation.
		TLSClientConfig: &tls.Config{NextProtos: []string{"http/1.1"}},
	}
	d := &downloader{
		opts:     o,
		client:   c,
		localDir: localDir,
		limit:    newLimiter(limitBytes),
		http:     &http.Client{Transport: tr},
		headHTTP: &http.Client{
			Transport:     tr,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		manifest:    m,
		progress:    newProgress(int64(m.TotalFiles), m.TotalSize),
		verifier:    newVerifier(o.verify),
		refetches:   map[string]bool{},
		forceErrors: map[string]error{},
	}
	d.partSuffix, d.sideSuffix = scratchSuffixes(m)
	d.verifier.partSuffix = d.partSuffix // so a `.zen.part` hash is booked against `x` (WP6/11)
	d.progress.pausedFor = d.pausedFor   // so the live line can say "paused 45s"
	return d
}

// The two scratch-name sets of WP6/11. A repo that legitimately lists `weights.part` (a
// split archive) would otherwise have that file overwritten by — or race with — our own
// scratch file for `weights`, so the run picks names no listed file can have.
const (
	suffixPart       = ".part"      // scratch data file of a normal run
	suffixSidecar    = ".part.json" // scratch bookkeeping of a normal run
	suffixZenPart    = ".zen.part"
	suffixZenSidecar = ".zen.part.json"

	// suffixCorrupt is what a copy the listing disproves is moved to instead of being
	// deleted (WP6/1): the bytes stay recoverable, and the name says why.
	suffixCorrupt = ".corrupt"
)

// scratchSuffixes decides the run's scratch suffixes from the listing alone, which makes
// the choice deterministic: the same manifest always produces the same names, so a resume
// picks up the `.part` files the interrupted run left behind instead of starting over.
func scratchSuffixes(m *manifest) (part, side string) {
	part, side = suffixPart, suffixSidecar
	if m == nil {
		return part, side
	}
	listed := make(map[string]bool, len(m.Files))
	for _, f := range m.Files {
		listed[filepath.ToSlash(filepath.Clean(f.Path))] = true
	}
	for _, f := range m.Files {
		p := filepath.ToSlash(filepath.Clean(f.Path))
		if listed[p+suffixPart] || listed[p+suffixSidecar] {
			return suffixZenPart, suffixZenSidecar
		}
	}
	return part, side
}

// partPath / sidePath are the only places the run's scratch names for a destination are
// spelled out.
func (d *downloader) partPath(final string) string { return final + d.partSuffix }
func (d *downloader) sidePath(final string) string { return final + d.sideSuffix }

// finalPath maps a repo path to its destination under localDir. It refuses
// (see repoPathProblem) any path that must not be materialized, so callers get a
// per-file error instead of a write outside localDir. No file or directory may
// be created before this check passes.
func (d *downloader) finalPath(rel string) (string, error) {
	if err := repoPathProblem(rel); err != nil {
		return "", err
	}
	return filepath.Join(d.localDir, filepath.FromSlash(rel)), nil
}

// resolveURL builds the /resolve/ download URL for a repo file, escaping every path
// segment (file names may contain spaces or unicode). It uses the revision the run
// is pinned to (WP2a), not the branch name the user asked for, so every file of a
// run comes from the same commit even if the branch moves mid-flight.
func (d *downloader) resolveURL(path string) string {
	parts := strings.Split(d.client.apiRevision(), "/")
	parts = append(parts, strings.Split(path, "/")...)
	escaped := make([]string, len(parts))
	for i, p := range parts {
		escaped[i] = url.PathEscape(p)
	}
	return d.opts.endpoint + "/" + escapeRepo(d.opts.repoID) + "/resolve/" + strings.Join(escaped, "/")
}

// resolve performs a 1-byte ranged GET that stops at the first response, collecting the
// file identity (commit/etag/size) and the CDN location when the file redirects.
func (d *downloader) resolve(ctx context.Context, f manifestFile) (*fileInfo, error) {
	u := d.resolveURL(f.Path)
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return nil, err
	}
	setUserAgent(req)
	if f.Size > 0 {
		// A 0-byte file must not be probed with `Range: bytes=0-0`: that range is
		// unsatisfiable by definition, and a strict server (or mirror) answers 416, which
		// used to make every repo containing an empty file unresolvable (WP6/10). With no
		// Range header the answer is a plain 200 with an empty body, which says the same
		// thing without the failure mode.
		req.Header.Set("Range", "bytes=0-0")
	}
	if d.opts.token != "" {
		req.Header.Set("Authorization", "Bearer "+d.opts.token)
	}
	resp, err := d.headHTTP.Do(req)
	if err != nil {
		debugFailedRequest(req, 0, err)
		return nil, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 400 {
		debugFailedRequest(req, resp.StatusCode, nil)
	}

	info := &fileInfo{
		commit: resp.Header.Get("X-Repo-Commit"),
		etag:   resp.Header.Get("X-Linked-Etag"),
		size:   f.Size,
		url:    u,
		auth:   true,
	}
	// Best-effort pin (WP2a): when the metadata API gave no "sha" the first
	// resolve still tells us which commit it served, and every later file is
	// fetched from that commit. The tree listing above necessarily used the
	// branch name — an endpoint without "sha" cannot do better.
	d.client.pinFromResolve(info.commit)
	if info.etag == "" {
		info.etag = resp.Header.Get("ETag")
	}
	if s := resp.Header.Get("X-Linked-Size"); s != "" {
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			info.size = n
		}
	} else if cr := resp.Header.Get("Content-Range"); cr != "" {
		if _, rest, ok := strings.Cut(cr, "/"); ok {
			if n, err := strconv.ParseInt(rest, 10, 64); err == nil {
				info.size = n
			}
		}
	} else if f.Size == 0 && resp.StatusCode == 200 {
		// The size-less probe (an empty file, WP6/10): if the answer carries a body after
		// all, the listing was wrong and the real length is what was announced. Without
		// this the run would promote an empty file where the endpoint has content.
		if cl := resp.Header.Get("Content-Length"); cl != "" {
			if n, err := strconv.ParseInt(cl, 10, 64); err == nil && n > 0 {
				info.size = n
			}
		}
	}
	switch resp.StatusCode {
	case 200, 206:
		return info, nil
	case 301, 302, 307, 308:
		loc := resp.Header.Get("Location")
		if loc == "" {
			return nil, fmt.Errorf("resolve %s: HTTP %d without Location", f.Path, resp.StatusCode)
		}
		parsed, err := resp.Request.URL.Parse(loc)
		if err != nil {
			return nil, fmt.Errorf("resolve %s: bad Location %q", f.Path, loc)
		}
		info.url = parsed.String()
		// Signed/CDN URLs must never see the repo token; a redirect that stays on the
		// endpoint host may keep it (WP3e, see keepAuthOnRedirect).
		info.auth = keepAuthOnRedirect(d.opts.endpoint, parsed)
		return info, nil
	case 401, 403:
		return nil, fmt.Errorf("access denied for %s (HTTP %d); check --hf_username/--hf_token", f.Path, resp.StatusCode)
	case 416:
		// "Range not satisfiable" on a file the listing says is empty is a server that
		// agrees with us and nothing else: the object exists, it has no bytes. Treat it as
		// "empty, verified by size" instead of a fatal resolve error (WP6/10). We only get
		// here if some other code path (a mirror rewriting requests, a stale probe) still
		// sent a Range, so the answer is worth handling rather than unreachable.
		if f.Size == 0 {
			return info, nil
		}
		return nil, fmt.Errorf("resolve %s: HTTP %d", f.Path, resp.StatusCode)
	default:
		return nil, fmt.Errorf("resolve %s: HTTP %d", f.Path, resp.StatusCode)
	}
}

// keepAuthOnRedirect decides whether the Bearer token may follow a resolve redirect
// (WP3e). The default is DENY: only a target whose host equals the endpoint's host
// apart from case — same origin, same port once the scheme default is filled in — or a
// relative Location (whose host is empty and which therefore cannot leave the origin)
// keeps the Authorization header.
//
// Everything else loses the credentials, which is exactly what the known-foreign
// hosts need: cdn-lfs.hf.co, cdn-lfs-us-1.hf.co, *.cloudfront.net and
// *.s3.amazonaws.com are signed on our behalf and must never see a repo token — a
// token that leaked there would still be usable on the Hub itself. The rule is written
// as "host != endpoint host means no" rather than as a list of known CDNs, so a new
// CDN domain cannot leak by omission. Same-origin redirects are the one relaxation, and
// they exist for `HF_ENDPOINT` mirrors that answer a /resolve/ request with a 307 to
// their own canonical path; without it a gated repo behind such a mirror cannot
// download at all.
func keepAuthOnRedirect(endpoint string, target *url.URL) bool {
	if target == nil {
		return false
	}
	if target.Host == "" {
		return true // relative Location: same origin by construction
	}
	base, err := url.Parse(endpoint)
	if err != nil || base.Host == "" {
		return false // an endpoint we cannot vouch for must not get the token
	}
	if !strings.EqualFold(base.Hostname(), target.Hostname()) {
		return false
	}
	// The port is part of the origin: "mirror:8443" is not "mirror". An omitted port
	// means the scheme's default, so a mirror that spells its own 443 out stays same-origin.
	bp, tp := defaultPort(base), defaultPort(target)
	return bp == "" || tp == "" || bp == tp
}

// defaultPort returns u's port with the scheme default filled in, "" for schemes whose
// default we do not know (then any port is accepted, host identity is the guard).
func defaultPort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	}
	return ""
}

// fileStore owns the .part file and its sidecar; all segment mutations go through it.
type fileStore struct {
	mu        sync.Mutex
	part      *os.File
	side      *sidecar
	partPath  string
	sidePath  string
	sinceSave int64
	// finalized is set once the .part has been renamed away: after that the byte
	// bookkeeping no longer exists to persist, and writing a sidecar would describe
	// a file that is gone (WP3b).
	finalized bool
}

// openFileStore prepares the .part (sparse, exactly info.size bytes) and the bookkeeping
// for one file. The sidecar is only consulted once the .part has been *stat*ed: a valid
// sidecar whose file is gone, or whose file is shorter/longer than info.size, describes
// bytes that are not on disk, and trusting it would let a later finalize promote a
// zero-filled file that cost nothing to download (WP5/2). A .part of the wrong length is
// resized and the download restarts from 0 — never extended and kept as "done".
func openFileStore(partPath, sidePath string, info *fileInfo, segs []segState) (*fileStore, error) {
	sc := &sidecar{Version: sidecarVersion, Commit: info.commit, Etag: info.etag, Size: info.size, Segs: segs}
	if st, err := os.Stat(partPath); err == nil && st.Size() == info.size {
		sc = loadSidecar(sidePath, info, segs)
	}
	f, err := os.OpenFile(partPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if st, err := f.Stat(); err != nil || st.Size() != info.size {
		if err := f.Truncate(info.size); err != nil { // sparse preallocation
			f.Close()
			return nil, err
		}
	}
	return &fileStore{part: f, side: sc, partPath: partPath, sidePath: sidePath}, nil
}

// loadSidecar resumes the stored segment state only when its identity (commit/etag/size)
// and segment layout still match; anything else starts a fresh download. The caller has
// already established that the .part itself is present with the expected length.
func loadSidecar(sidePath string, info *fileInfo, segs []segState) *sidecar {
	data, err := os.ReadFile(sidePath)
	if err == nil {
		var loaded sidecar
		if json.Unmarshal(data, &loaded) == nil && loaded.Version == sidecarVersion &&
			loaded.Commit == info.commit && loaded.Etag == info.etag && loaded.Size == info.size &&
			len(loaded.Segs) == len(segs) {
			same := true
			for i := range segs {
				l := loaded.Segs[i]
				if l.Start != segs[i].Start || l.End != segs[i].End ||
					l.Done < 0 || l.Done > segs[i].End-segs[i].Start+1 {
					same = false
					break
				}
			}
			if same {
				return &loaded
			}
		}
	}
	return &sidecar{Version: sidecarVersion, Commit: info.commit, Etag: info.etag, Size: info.size, Segs: segs}
}

func (s *fileStore) addDone(idx int, n int64) {
	s.mu.Lock()
	s.side.Segs[idx].Done += n
	s.sinceSave += n
	s.mu.Unlock()
}

// seg copies the current state of one segment. Readers never touch side.Segs directly
// from more than the owning goroutine; the copy keeps that true for the sequential
// pass, which advances every segment.
func (s *fileStore) seg(idx int) segState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.side.Segs[idx]
}

// size reports the total file length this bookkeeping belongs to. Every read of the
// sidecar state goes through a mutex-guarded accessor (WP5/8), so the locking discipline
// never depends on "I know no other goroutine is running right now".
func (s *fileStore) size() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.side.Size
}

// etag is the identity header the file was resolved with (quoted for a regular blob,
// bare for an LFS one), which is what the content check of WP4a classifies.
func (s *fileStore) etag() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.side.Etag
}

// segsSnapshot copies the whole segment table for a caller that wants to look at all of
// it without holding the lock across its own loop.
func (s *fileStore) segsSnapshot() []segState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]segState(nil), s.side.Segs...)
}

// segmentsComplete adds up the accounted bytes and returns how many are still missing.
// It is the honest completeness gate (WP5/4): the .part file was pre-truncated to the
// expected length when it was opened, so "the file is the right size" can never fail and
// says nothing about the bytes inside it — only the per-segment bookkeeping does.
func (s *fileStore) segmentsComplete() (done, short int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, sg := range s.side.Segs {
		want := sg.End - sg.Start + 1
		if sg.Done < 0 {
			sg.Done = 0 // defensive: a corrupt sidecar cannot make a segment look full
		}
		if sg.Done > want {
			sg.Done = want
		}
		done += sg.Done
		short += want - sg.Done
	}
	return done, short
}

// advanceSegs marks the absolute byte range [p, p+n) as present on disk in every
// segment it touches, never lowering an existing Done. It returns the number of bytes
// that had not been accounted for yet, which is what progress may credit: the
// sequential pass (WP3c) rewrites bytes a segment worker already counted, and those
// must not appear in the byte counter twice.
func (s *fileStore) advanceSegs(p, n int64) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	end := p + n
	fresh := int64(0)
	for i := range s.side.Segs {
		sg := &s.side.Segs[i]
		lo, hi := max(p, sg.Start), min(end, sg.End+1)
		if hi <= lo {
			continue
		}
		if upto := hi - sg.Start; upto > sg.Done {
			fresh += upto - sg.Done
			s.sinceSave += upto - sg.Done
			sg.Done = upto
		}
	}
	return fresh
}

// maybeSave persists data-then-sidecar (tmp file + rename); the order matters so a crash
// can never leave the sidecar claiming bytes that are not on disk. Without an open
// .part there is nothing to sync, so a closed or finalized store is left alone: the
// invariant is never traded for a bookkeeping write.
func (s *fileStore) maybeSave(force bool) error {
	s.mu.Lock()
	if s.finalized || s.part == nil {
		s.mu.Unlock()
		return nil
	}
	if !force && s.sinceSave < saveInterval {
		s.mu.Unlock()
		return nil
	}
	data, err := json.Marshal(s.side)
	s.sinceSave = 0
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if err := s.part.Sync(); err != nil {
		return err
	}
	tmp := s.sidePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	// No fsync of the tmp file (or of its directory) before the rename. After a power cut
	// the renamed sidecar could therefore come back empty or missing, which is the safe
	// direction: the .part itself was synced above, and a stale or absent sidecar only
	// costs re-downloaded bytes — it can never claim bytes the data file lacks. Chasing
	// the durability of *bookkeeping* through three fsyncs per save would cost more than it
	// protects (WP5/13, accepted knowingly).
	return os.Rename(tmp, s.sidePath)
}

// persist is the best-effort bookkeeping flush every error path of downloadFile makes
// (WP3b), so Ctrl+C costs ~0 re-downloaded bytes instead of up to saveInterval per
// in-flight file. Errors are dropped on purpose: this runs while the run is already
// failing or ending, and a stale sidecar only costs bytes, never correctness.
func (s *fileStore) persist() {
	_ = s.maybeSave(true)
}

// markFinalized records that the .part is gone (renamed to its final name), after
// which no sidecar may ever be written again for this file.
func (s *fileStore) markFinalized() {
	s.mu.Lock()
	s.finalized = true
	s.mu.Unlock()
}

func (s *fileStore) close() error {
	if s.part == nil {
		return nil
	}
	err := s.part.Close()
	s.part = nil
	return err
}

// computeSegments splits a file size into inclusive [start,end] ranges.
func computeSegments(size int64) []segState {
	if size <= singleFileMax {
		return []segState{{Start: 0, End: size - 1}}
	}
	var segs []segState
	for s := int64(0); s < size; s += segSize {
		e := s + segSize - 1
		if e >= size {
			e = size - 1
		}
		segs = append(segs, segState{Start: s, End: e})
	}
	return segs
}

// resumeCreditFor is resumeCredit spelled with this run's scratch names for a destination
// (WP6/11: those names are chosen per run, not hardcoded) and with the run's pin.
func (d *downloader) resumeCreditFor(final string, size int64) int64 {
	return resumeCredit(d.partPath(final), d.sidePath(final), size, d.client.pinned())
}

// resumeCredit reports how many bytes of a file are already on disk according to the
// sidecar an earlier run left at sidePath, for the free-space pre-check (WP5/6): a 10 GiB
// file with 8 GiB in its .part needs 2 GiB more, not 10, and charging the whole size made
// resumable runs abort.
//
// It is deliberately pessimistic, and now agrees with the engine it is standing in for
// (WP6/4): `pin` is the commit this run is pinned to and, like loadSidecar, a sidecar from
// any other commit credits 0; like openFileStore, a `.part` whose length is not exactly
// `size` credits 0 (the engine discards that bookkeeping and re-downloads from byte 0, so
// crediting any of it would under-charge the pre-check by exactly the bytes about to be
// fetched again). No `.part`, an unparsable sidecar or a sidecar for another size also
// credit 0 — the only cost of under-crediting is a warning that is too cautious.
func resumeCredit(partPath, sidePath string, size int64, pin string) int64 {
	st, err := os.Stat(partPath)
	if err != nil || size <= 0 {
		return 0 // a sidecar without its .part describes bytes that are not on disk
	}
	if st.Size() != size {
		return 0 // openFileStore throws a wrong-length .part away and restarts at 0
	}
	data, err := os.ReadFile(sidePath)
	if err != nil {
		return 0
	}
	var sc sidecar
	if json.Unmarshal(data, &sc) != nil || sc.Version != sidecarVersion || sc.Size != size {
		return 0 // not our bookkeeping for this file
	}
	if pin != "" && sc.Commit != pin {
		return 0 // another revision's bookkeeping: loadSidecar would refuse it
	}
	var done int64
	for _, sg := range sc.Segs {
		want := sg.End - sg.Start + 1
		if sg.Done < 0 {
			sg.Done = 0
		}
		if sg.Done > want {
			sg.Done = want
		}
		done += sg.Done
	}
	return min(max(done, 0), size)
}

// downloadFile fetches one manifest file: fast-path completed files, else resolve,
// open/resume the .part store, run segment workers, then verify and rename.
//
// It never deletes a file the listing merely fails to confirm (WP6/1): the only copy that
// leaves the way is a stale one that is *moved* to `<name>.corrupt`, and a file the audit
// refused to trust is left in place until finalize's rename puts verified bytes on its name.
//
// A content check that fails (WP4a) is retried exactly once, from a clean slate: the
// mismatching .part and its sidecar are gone before the second attempt, so the retry
// cannot be poisoned by the bookkeeping that just lied. A second mismatch is a hard error
// naming the file and both hashes — two independent transfers that both disagreed with
// the identity header mean the endpoint, the mirror or the expectation is wrong, and
// looping at the user's bandwidth will not fix it.
func (d *downloader) downloadFile(ctx context.Context, f manifestFile) error {
	final, err := d.finalPath(f.Path) // checked first: nothing is created for an unsafe path
	if err != nil {
		return err
	}
	// A --force removal that failed is reported here, as this file's failure (WP6/7): the
	// plan already announced it as discarded, and letting the transfer run would only meet
	// a confusing os.Rename error at the end.
	if err := d.forceErrors[f.Path]; err != nil {
		return err
	}
	if st, err := os.Stat(final); err == nil {
		if st.Size() == f.Size && !d.opts.force && !d.refetches[f.Path] {
			return nil // already credited in the diff pass
		}
		if st.Size() != f.Size {
			// A stale copy of the object (the size moved, so this is not what the listing
			// describes). It is moved aside rather than deleted (WP6/1): an interrupted or
			// failing run must never cost the user bytes they still have, and a name that
			// says "corrupt" cannot be mistaken for the finished download. The verified
			// replacement lands on the real name by rename when it exists.
			moved, err := d.moveAsideStale(final)
			if err != nil {
				return err
			}
			if moved {
				fmt.Printf("%s%smoved the stale %s aside to %s%s\n", clearLine(), colorYellow,
					f.Path, filepath.Base(final)+suffixCorrupt, colorNC)
			}
		}
		// A size-matched file the audit refused to trust (or a --force one that survived,
		// which is handled above) is deliberately left exactly where it is: finalize's
		// os.Rename replaces it atomically once verified bytes exist.
	}
	if err := os.MkdirAll(filepath.Dir(final), 0o755); err != nil {
		return err
	}

	err = d.fetchFile(ctx, f, final)
	var ce *checksumError
	if errors.As(err, &ce) {
		if ctx.Err() != nil {
			return ctx.Err() // interrupted: the discarded .part is a fine place to resume
		}
		first := ce
		err = d.fetchFile(ctx, f, final)
		var again *checksumError
		if errors.As(err, &again) {
			return fmt.Errorf("%s: %w again on the re-download (want %s, got %s; first attempt got %s)",
				f.Path, errChecksumMismatch, again.want, again.got, first.got)
		}
	}
	return err
}

// moveAsideStale moves a copy whose length the listing disproves to `<name>.corrupt` and
// reports whether it did. It is a *move*, never a delete (WP6/1), and it never overwrites:
// `<name>.corrupt` may itself be a path the listing promises to bring back, and a tool that
// destroys a file it was about to re-create has lost the argument. When that name is taken
// the stale copy simply stays, and finalize's rename replaces it once verified bytes exist.
func (d *downloader) moveAsideStale(final string) (bool, error) {
	if _, err := os.Lstat(final + suffixCorrupt); err == nil {
		return false, nil // something already owns the name: leave both files alone
	}
	if err := os.Rename(final, final+suffixCorrupt); err != nil {
		return false, fmt.Errorf("could not move the stale copy of %s aside: %w", filepath.Base(final), err)
	}
	return true, nil
}

// fetchFile is one full attempt at a file: resolve, resume or start the .part, run the
// segment workers (or the sequential fallback), then finalize. The named error result
// feeds one deferred bookkeeping flush (WP3b): every path that gives the file back
// unfinished — including cancellation — persists what was written, and nothing after a
// successful rename touches the sidecar again.
func (d *downloader) fetchFile(ctx context.Context, f manifestFile, final string) (retErr error) {
	info, err := d.resolve(ctx, f)
	if err != nil {
		return err
	}
	// Belt and braces on the revision pin (WP5/5): every URL of this run is built from the
	// pinned commit, so a resolve that reports a different X-Repo-Commit means the branch
	// moved under us (or the endpoint ignores the commit in the path). One .part holding
	// bytes from two revisions is not resumable in any meaningful sense, so refuse it.
	if pin := d.client.pinned(); pin != "" && info.commit != "" && !strings.EqualFold(pin, info.commit) {
		return fmt.Errorf("%w (%s: served from %s, this run is pinned to %s)",
			errChanged, f.Path, shortSHA(info.commit), shortSHA(pin))
	}
	if info.size != f.Size {
		// Upstream changed the size: heal the manifest, and the run's totals with it
		// (WP5/12), so the percentage and ETA follow the real work left to do.
		if delta := d.client.patchSize(f.Path, info.size); delta != 0 {
			d.progress.adjustTotal(delta)
		}
		f.Size = info.size
	}

	partPath := d.partPath(final)
	sidePath := d.sidePath(final)
	store, err := openFileStore(partPath, sidePath, info, computeSegments(info.size))
	if err != nil {
		return err
	}
	defer store.close()
	// Flush the byte bookkeeping on any error exit (WP3b). Defers run LIFO, so this
	// happens while the .part is still open: maybeSave syncs the data before the
	// sidecar, and a store finalized (renamed) above refuses the write outright.
	defer func() {
		if retErr != nil {
			store.persist()
		}
	}()

	var resumed int64
	for _, sg := range store.segsSnapshot() { // credit bytes already on disk (not this run's throughput)
		resumed += sg.Done
		d.progress.credit(sg.Done)
	}
	// An attempt that ends in a checksum mismatch is thrown away — the .part and its
	// sidecar with it — so none of the bytes it accounted for were ever progress (WP6/3).
	// Without this rollback the discarded transfer stayed in doneBytes and the run could
	// report more bytes than the repository has (the sibling of the fixed doneFile bug).
	defer func() {
		var ce *checksumError
		if errors.As(retErr, &ce) {
			d.progress.undone(info.size, resumed)
		}
	}()

	pending := []int{}
	for i, sg := range store.segsSnapshot() {
		if sg.Done < sg.End-sg.Start+1 {
			pending = append(pending, i)
		}
	}
	if len(pending) == 0 {
		return d.finalize(ctx, store, final, info.size)
	}

	target := &segTarget{info: *info}
	fctx, cancel := context.WithCancel(ctx)
	defer cancel()
	queue := make(chan int, len(pending))
	for _, i := range pending {
		queue <- i
	}
	close(queue)

	var (
		wg         sync.WaitGroup
		mu         sync.Mutex
		firstErr   error
		sequential bool // the server ignores Range: finish this file in one stream
	)
	workers := d.opts.threads
	if workers > len(pending) {
		workers = len(pending)
	}
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range queue {
				if err := d.fetchSeg(fctx, store, &f, idx, target); err != nil {
					if errors.Is(err, errRangeIgnored) && target.rangeIgnoredCount() >= rangeIgnoredFallback {
						// Two ignored ranges in a row: stop the queue, the caller
						// finishes the file sequentially (WP3c).
						mu.Lock()
						sequential = true
						mu.Unlock()
						cancel()
						return
					}
					if fctx.Err() == nil {
						mu.Lock()
						if firstErr == nil && !sequential {
							firstErr = fmt.Errorf("%s: %w", f.Path, err)
						}
						mu.Unlock()
						cancel() // stop this file's other segments; other files continue
					}
					return
				}
			}
		}()
	}
	wg.Wait()
	if sequential {
		if ctx.Err() != nil {
			return ctx.Err() // interrupted: do not start a fresh whole-file stream
		}
		if err := d.downloadSequential(ctx, store, &f, target, info.size); err != nil {
			return err
		}
		return d.finalize(ctx, store, final, info.size)
	}
	if firstErr != nil {
		return firstErr
	}
	if fctx.Err() != nil {
		return fctx.Err()
	}
	return d.finalize(ctx, store, final, info.size)
}

// finalize syncs and persists the last state, verifies that every byte the sidecar
// claims is really accounted for, checks the bytes against the identity header, and
// promotes .part to its final name.
//
// The gate is the segment bookkeeping, not the file length (WP5/4): the .part was
// pre-truncated to `size` when it was opened, so a length check can only ever catch
// damage done from outside. Σ Done == size (equivalently: no segment short) is what
// actually says "every byte was written by someone who then counted it"; the hash of
// WP4a sits on top of it and says the bytes are the bytes the Hub promised.
//
// ctx is the run's context, handed to the hash so a Ctrl+C during a verification read of a
// huge file stops within one 1 MiB chunk instead of after the whole read (WP6/2).
func (d *downloader) finalize(ctx context.Context, store *fileStore, final string, size int64) error {
	if done, short := store.segmentsComplete(); short > 0 || done != size {
		// Returned before the store is closed, so the deferred flush on this error path
		// can still persist the honest state for the next run.
		return fmt.Errorf("incomplete: %d/%d bytes accounted for (%d bytes missing across %d segments)",
			done, size, short, len(store.segsSnapshot()))
	}
	if err := store.maybeSave(true); err != nil {
		return err
	}
	if err := store.close(); err != nil {
		return err
	}
	// The length is an assertion, not the gate: anything other than `size` here means the
	// file was truncated or replaced from outside the engine.
	st, err := os.Stat(store.partPath)
	if err != nil || st.Size() != size {
		got := int64(-1)
		if err == nil {
			got = st.Size()
		}
		return fmt.Errorf("incomplete (%d/%d bytes)", got, size)
	}
	// Content verification (WP4a), after both gates and before the rename: the bytes are
	// all accounted for, synced and closed, so this is the one moment at which hashing the
	// .part describes exactly what would be promoted. It is one pass over the file — the
	// resumed prefix included, which is why the prefix is never hashed separately — and it
	// is the only hash a downloaded file ever gets (D2: once per file, not once per
	// segment).
	if err := d.verifyFinal(ctx, store, final, size); err != nil {
		// Only a *mismatch* throws the data away, so the retry the caller may attempt
		// starts from nothing — mismatching bytes and the bookkeeping that claimed they
		// were fine are both evidence against this object, not resumable state. An I/O
		// error on the way there is not: the file stays for the next run to look at.
		var ce *checksumError
		if errors.As(err, &ce) {
			// The store is closed at this point, so the deferred flush in fetchFile cannot
			// resurrect the sidecar (maybeSave refuses without an open .part).
			os.Remove(store.partPath)
			os.Remove(store.sidePath)
			os.Remove(store.sidePath + ".tmp")
		}
		return err
	}
	if err := os.Rename(store.partPath, final); err != nil {
		return err
	}
	// From here on the .part is gone: the store must never write a sidecar again,
	// whatever the caller's error path does (WP3b).
	store.markFinalized()
	os.Remove(store.sidePath)
	os.Remove(store.sidePath + ".tmp")
	d.progress.doneFile(size)
	return nil
}

// verifyFinal is finalize's content check. A checksum mismatch is announced here (the
// caller decides whether it is worth a retry), and an I/O error reading the file is
// returned as-is: "could not look at it" must not be reported as "it is wrong" — and
// neither may a cancelled hash be, which is why finalize only discards the .part on a
// *checksumError* (WP6/2).
func (d *downloader) verifyFinal(ctx context.Context, store *fileStore, final string, size int64) error {
	err := d.verifier.verify(ctx, store.partPath, store.etag(), size)
	var ce *checksumError
	if errors.As(err, &ce) {
		fmt.Printf("%s%schecksum mismatch (want %s, got %s): %s%s\n",
			clearLine(), colorRed, ce.want, ce.got, filepath.Base(final), colorNC)
	}
	return err
}

// fetchSeg downloads one segment with retries: re-resolves expired CDN URLs, lets the
// global pause absorb 429/5xx Retry-After waits, and backs off with jitter otherwise.
//
// The budget is keyed on progress, not on the attempt count (WP3a, their
// file_download.py:467-468): `noProgress` counts attempts in a row that wrote not a
// single byte and is reset by any attempt that wrote ≥1, so a slow link that keeps
// winning is never abandoned. maxNoProgress of them in a row end the segment, and
// maxTotalAttempts is the absolute guard against a server that trickles one byte per
// response forever. The backoff exponent follows noProgress, so a genuine stall still
// backs off and a recovering one does not.
func (d *downloader) fetchSeg(ctx context.Context, store *fileStore, f *manifestFile, idx int, target *segTarget) error {
	var lastErr error
	noProgress, attempts := 0, 0
	for attempts < maxTotalAttempts {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := d.waitPause(ctx); err != nil {
			return err
		}
		seg := store.seg(idx)
		off := seg.Start + seg.Done
		if off > seg.End {
			return nil // completed by a previous attempt
		}
		attempts++
		wrote, err := d.fetchOnce(ctx, store, f, idx, off, seg.End, target)
		if err == nil {
			target.clearRangeIgnored() // the server served a real range again
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, errChanged) {
			return err // fail fast; the next run re-resolves from scratch
		}
		if errors.Is(err, errRangeIgnored) && target.noteRangeIgnored() >= rangeIgnoredFallback {
			return err // second ignored range: the file falls back to one stream
		}
		lastErr = err
		if wrote > 0 {
			noProgress = 0
		} else {
			noProgress++
		}
		if noProgress >= maxNoProgress {
			break
		}
		switch {
		case errors.Is(err, errURLExpired):
			// Fresh URL already resolved by fetchOnce; retry immediately, no backoff.
		case errors.Is(err, errServerBusy):
			continue // waitPause at the loop top absorbs the Retry-After pause
		default:
			wait := backoffSeconds(max(noProgress-1, 0))
			if err := sleepCtx(ctx, time.Duration(wait)*time.Second); err != nil {
				return err
			}
		}
	}
	return fmt.Errorf("%w after %d attempts (%d without progress)", lastErr, attempts, noProgress)
}

// fetchOnce makes one ranged attempt and returns how many bytes it wrote into the
// segment (the caller's retry budget is keyed on that number, so every branch, not
// just the streaming ones, has to report honestly).
func (d *downloader) fetchOnce(ctx context.Context, store *fileStore, f *manifestFile, idx int, off, end int64, target *segTarget) (int64, error) {
	info := target.get()
	req, err := http.NewRequestWithContext(ctx, "GET", info.url, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", off, end))
	setUserAgent(req)
	if info.auth && d.opts.token != "" {
		req.Header.Set("Authorization", "Bearer "+d.opts.token)
	}
	resp, err := d.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		debugFailedRequest(req, 0, err)
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 && resp.StatusCode != 206 {
		debugFailedRequest(req, resp.StatusCode, nil)
	}

	switch {
	case resp.StatusCode == 206:
		if err := verifyContentRange(resp.Header.Get("Content-Range"), off, store.size()); err != nil {
			return 0, err
		}
		return d.streamSeg(ctx, store, idx, off, io.LimitReader(resp.Body, end-off+1))
	case resp.StatusCode == 200:
		// The server ignored our Range. An unranged body always begins at **absolute byte 0
		// of the file**, so it is only usable when this attempt also starts at 0; anything
		// else would write the file's first bytes into the middle of the .part (WP5/1 - the
		// condition this branch used to carry, `off == seg.Start`, promoted exactly such a
		// corrupt file, and did it as a *success*, so the sequential fallback below never
		// engaged). Off-by-one offsets are a no-progress attempt instead, and two of them
		// switch the file to one contiguous stream from byte 0 (WP3c).
		if off != 0 {
			// Accepted without reading: closing a response body makes Go's transport drain
			// up to 256 KiB of it (uncharged) to reuse the connection. That is a bounded,
			// one-off waste per ignored Range, and the alternative - charging the limiter for
			// bytes we throw away - would be worse. Accepted knowingly (WP5/13).
			return 0, errRangeIgnored
		}
		return d.streamSeg(ctx, store, idx, off, io.LimitReader(resp.Body, end-off+1))
	case resp.StatusCode == 403 || resp.StatusCode == 400 || resp.StatusCode == 410 || resp.StatusCode == 416:
		newInfo, rerr := d.resolve(ctx, *f)
		if rerr != nil {
			return 0, rerr
		}
		cur := target.get()
		if newInfo.commit != cur.commit || newInfo.etag != cur.etag || newInfo.size != cur.size {
			return 0, fmt.Errorf("%w (%s)", errChanged, f.Path)
		}
		target.set(*newInfo)
		return 0, errURLExpired
	case resp.StatusCode == 429 || resp.StatusCode >= 500:
		wait := serverPauseSeconds(resp.Header, time.Now())
		if wait <= 0 {
			wait = 5 // no server guidance: our own short default, never the 900 s clamp
		}
		d.pauseAll(wait)
		return 0, errServerBusy
	default:
		return 0, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
}

// verifyContentRange checks that a 206 response covers exactly the requested offset and
// the expected total size (guards against silent range confusion or server-side drift).
func verifyContentRange(cr string, off, size int64) error {
	rest, ok := strings.CutPrefix(cr, "bytes ")
	if !ok {
		return nil
	}
	dash := strings.Index(rest, "-")
	slash := strings.LastIndex(rest, "/")
	if dash < 0 || slash < dash {
		return nil
	}
	start, err1 := strconv.ParseInt(rest[:dash], 10, 64)
	total, err2 := strconv.ParseInt(rest[slash+1:], 10, 64)
	if err1 != nil || err2 != nil {
		return nil
	}
	if start != off {
		return fmt.Errorf("server returned range starting at %d, wanted %d", start, off)
	}
	if total != size {
		return fmt.Errorf("%w: server size %d, expected %d", errChanged, total, size)
	}
	return nil
}

// stallWatchdog cancels one request when its *network* reads have produced nothing for
// d. It is a type rather than a bare time.AfterFunc because the rate limiter needs to be
// able to take the timer out of the picture: a wait spent throttling is our own
// deliberate pacing, not an idle connection. Counting it (WP5/10) made a small -l value
// look like a stall — at 1 KB/s a 32 KiB read costs 32 s of limiter sleep, longer than
// the 30 s timeout, so every read tripped errStall and re-opened a request.
//
// The timer therefore runs only while a socket read (or a write) is outstanding:
// limitedReader disarms it around every limiter wait through unmeasured.
type stallWatchdog struct {
	mu      sync.Mutex
	timer   *time.Timer
	d       time.Duration
	stopped bool // after stop(): a finished stream never re-arms
}

// newStallWatchdog arms a watchdog that cancels through cancel when the network idles.
func newStallWatchdog(d time.Duration, cancel context.CancelFunc) *stallWatchdog {
	w := &stallWatchdog{d: d}
	w.timer = time.AfterFunc(d, cancel)
	return w
}

// reset starts a fresh idle window (bytes just arrived, or one is about to be asked for).
func (w *stallWatchdog) reset() {
	if w == nil {
		return
	}
	w.mu.Lock()
	if !w.stopped {
		w.timer.Reset(w.d)
	}
	w.mu.Unlock()
}

// unmeasured runs fn with the watchdog disarmed, then starts a fresh idle window. This is
// how a rate-limiter wait is kept out of the stall measurement (WP5/10).
func (w *stallWatchdog) unmeasured(fn func()) {
	if w == nil {
		fn()
		return
	}
	w.mu.Lock()
	if !w.stopped {
		w.timer.Stop()
	}
	w.mu.Unlock()
	fn()
	w.reset()
}

// stop disarms the watchdog for good (the stream is over).
func (w *stallWatchdog) stop() {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.stopped = true
	w.timer.Stop()
	w.mu.Unlock()
}

// streamSeg writes the response body into the .part file at the segment offset, feeding
// the global rate limiter, the progress counters, and the periodic sidecar save. A 30s
// idle watchdog cancels stalled reads so they can be retried. It returns the number of
// bytes written, which is the retry budget's notion of progress (WP3a).
func (d *downloader) streamSeg(ctx context.Context, store *fileStore, idx int, off int64, body io.Reader) (int64, error) {
	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	watchdog := newStallWatchdog(stallTimeout, cancel)
	defer watchdog.stop()

	r := &limitedReader{r: body, lim: d.limit, ctx: reqCtx, watch: watchdog}
	buf := make([]byte, 256<<10)
	var total int64
	for {
		n, err := r.Read(buf)
		if n > 0 {
			watchdog.reset()
			if _, werr := store.part.WriteAt(buf[:n], off+total); werr != nil {
				return total, werr
			}
			total += int64(n)
			d.progress.addBytes(int64(n))
			store.addDone(idx, int64(n))
			if serr := store.maybeSave(false); serr != nil {
				return total, serr
			}
		}
		if err == io.EOF {
			seg := store.seg(idx)
			if off+total >= seg.End+1 {
				return total, nil
			}
			return total, io.ErrUnexpectedEOF // truncated segment: retryable
		}
		if err != nil {
			if reqCtx.Err() != nil && ctx.Err() == nil {
				return total, errStall // idle watchdog fired
			}
			return total, err
		}
	}
}

// downloadSequential fetches one whole file in a single stream from byte 0 (WP3c), for
// servers that answer ranged requests with an unranged 200. It runs on the file's own
// -j slot after its segment workers have stopped, so it costs no extra concurrency and
// never touches another file's state. Every byte goes to its true offset, every byte
// is charged to the rate limiter, and each segment's Done grows as the stream crosses
// its boundaries — including segments already Done, whose bytes are deliberately
// rewritten so the pass is one contiguous verified read of the file. It sends no Range
// header at all: a server that ignores Range would answer a suffix request with the
// whole body anyway, and skipping the prefix over the wire is exactly what this
// function exists to stop doing. Retries follow the same budget as fetchSeg.
func (d *downloader) downloadSequential(ctx context.Context, store *fileStore, f *manifestFile, target *segTarget, size int64) error {
	info, err := d.resolve(ctx, *f)
	if err != nil {
		return err
	}
	cur := target.get()
	if info.size != size || info.commit != cur.commit || info.etag != cur.etag {
		// The .part is allocated to `size` and its bookkeeping belongs to one identity.
		return fmt.Errorf("%w (%s: %d bytes at resolve, %d on disk)", errChanged, f.Path, info.size, size)
	}
	target.set(*info)

	var lastErr error
	noProgress, attempts := 0, 0
	for attempts < maxTotalAttempts {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := d.waitPause(ctx); err != nil {
			return err
		}
		attempts++
		wrote, err := d.fetchWhole(ctx, store, f, size, target)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, errChanged) {
			return err
		}
		lastErr = err
		if wrote > 0 {
			noProgress = 0
		} else {
			noProgress++
		}
		if noProgress >= maxNoProgress {
			break
		}
		switch {
		case errors.Is(err, errURLExpired):
			// fetchWhole already re-resolved; go again immediately.
		case errors.Is(err, errServerBusy):
			continue // waitPause at the loop top absorbs the pause
		default:
			wait := backoffSeconds(max(noProgress-1, 0))
			if err := sleepCtx(ctx, time.Duration(wait)*time.Second); err != nil {
				return err
			}
		}
	}
	return fmt.Errorf("%w after %d attempts (%d without progress)", lastErr, attempts, noProgress)
}

// fetchWhole is downloadSequential's single attempt: one GET with no Range, streamed
// from offset 0. It reports the bytes it wrote, like fetchOnce.
func (d *downloader) fetchWhole(ctx context.Context, store *fileStore, f *manifestFile, size int64, target *segTarget) (int64, error) {
	info := target.get()
	req, err := http.NewRequestWithContext(ctx, "GET", info.url, nil)
	if err != nil {
		return 0, err
	}
	setUserAgent(req)
	if info.auth && d.opts.token != "" {
		req.Header.Set("Authorization", "Bearer "+d.opts.token)
	}
	resp, err := d.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		debugFailedRequest(req, 0, err)
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		debugFailedRequest(req, resp.StatusCode, nil)
	}

	switch {
	case resp.StatusCode == 200:
		// LimitReader keeps a chatty server from growing the .part past its size.
		return d.streamAll(ctx, store, io.LimitReader(resp.Body, size), size)
	case resp.StatusCode == 403 || resp.StatusCode == 400 || resp.StatusCode == 410 || resp.StatusCode == 416:
		newInfo, rerr := d.resolve(ctx, *f)
		if rerr != nil {
			return 0, rerr
		}
		cur := target.get()
		if newInfo.commit != cur.commit || newInfo.etag != cur.etag || newInfo.size != cur.size {
			return 0, fmt.Errorf("%w (%s)", errChanged, f.Path)
		}
		target.set(*newInfo)
		return 0, errURLExpired
	case resp.StatusCode == 429 || resp.StatusCode >= 500:
		wait := serverPauseSeconds(resp.Header, time.Now())
		if wait <= 0 {
			wait = 5
		}
		d.pauseAll(wait)
		return 0, errServerBusy
	default:
		return 0, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
}

// streamAll is streamSeg for the whole file: it writes from absolute offset 0 and
// advances every segment the write window crosses. Only the bytes that no counter knew
// about yet are credited, so a rewrite of resumed bytes cannot inflate the progress bar.
func (d *downloader) streamAll(ctx context.Context, store *fileStore, body io.Reader, size int64) (int64, error) {
	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	watchdog := newStallWatchdog(stallTimeout, cancel)
	defer watchdog.stop()

	r := &limitedReader{r: body, lim: d.limit, ctx: reqCtx, watch: watchdog}
	buf := make([]byte, 256<<10)
	var pos int64
	for {
		n, err := r.Read(buf)
		if n > 0 {
			watchdog.reset()
			if _, werr := store.part.WriteAt(buf[:n], pos); werr != nil {
				return pos, werr
			}
			pos += int64(n)
			d.progress.addBytes(store.advanceSegs(pos-int64(n), int64(n)))
			if serr := store.maybeSave(false); serr != nil {
				return pos, serr
			}
		}
		if err == io.EOF {
			if pos < size {
				return pos, io.ErrUnexpectedEOF // short body: retry, never a silent short file
			}
			return pos, nil // the caller capped the body at the file size
		}
		if err != nil {
			if reqCtx.Err() != nil && ctx.Err() == nil {
				return pos, errStall // idle watchdog fired
			}
			return pos, err
		}
	}
}

// runAll downloads every manifest file with at most -j files in parallel.
func (d *downloader) runAll(ctx context.Context) error {
	files := append([]manifestFile(nil), d.manifest.Files...) // snapshot: patchSize mutates the manifest concurrently
	d.sem = make(chan struct{}, d.opts.concurrent)
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
	)
	for _, f := range files {
		wg.Add(1)
		go func(f manifestFile) {
			defer wg.Done()
			d.sem <- struct{}{}
			defer func() { <-d.sem }()
			if ctx.Err() != nil {
				return
			}
			if err := d.downloadFile(ctx, f); err != nil {
				if ctx.Err() == nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					mu.Unlock()
				}
			}
		}(f)
	}
	wg.Wait()
	return firstErr
}

// waitPause sleeps until the global 429/5xx pause expires.
func (d *downloader) waitPause(ctx context.Context) error {
	for {
		remaining := time.Until(time.Unix(0, d.pauseUntil.Load()))
		if remaining <= 0 {
			return nil
		}
		if err := sleepCtx(ctx, remaining); err != nil {
			return err
		}
	}
}

// pauseAll parks every worker until `seconds` have passed (max wins across workers) and
// says so out loud when the wait is long enough to look like a hang (WP3d). The
// announcement is printed once per pause deadline, so a flapping 429 that keeps
// promising the same window does not spam the terminal.
func (d *downloader) pauseAll(seconds int) {
	if seconds <= 0 {
		return
	}
	until := time.Now().Add(time.Duration(seconds) * time.Second).UnixNano()
	for {
		old := d.pauseUntil.Load()
		if old >= until {
			return // another worker already promised a longer wait
		}
		if d.pauseUntil.CompareAndSwap(old, until) {
			break
		}
	}
	if seconds > longPauseNotice {
		d.announcePause(until, seconds)
	}
}

// announcePause prints the "server asked us to wait" line for the pause ending at
// `until`, and only if that deadline had not been announced yet. It returns whether this
// caller got to print.
//
// The announcement is claimed with a compare-and-swap on the deadline (WP5/11), not with
// a load-then-store: two workers hitting a 429 at the same instant otherwise both read
// "not announced" and the user sees the line twice. It also means a *shorter* pause
// arriving while a long one is already promised stays quiet, which is the correct
// behaviour and was simply never reached by the old code.
func (d *downloader) announcePause(until int64, seconds int) bool {
	for {
		old := d.pauseAnnounced.Load()
		if old >= until {
			return false // this pause (or a longer one) is already on the record
		}
		if d.pauseAnnounced.CompareAndSwap(old, until) {
			fmt.Printf("%s%sserver asked us to wait %s, pausing all workers%s\n",
				clearLine(), colorDim, time.Duration(seconds)*time.Second, colorNC)
			return true
		}
	}
}

// pausedFor reports how much of the global pause is still ahead; the progress line
// shows it so a parked run cannot be mistaken for a stalled one.
func (d *downloader) pausedFor() time.Duration {
	if r := time.Until(time.Unix(0, d.pauseUntil.Load())); r > 0 {
		return r
	}
	return 0
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func backoffSeconds(attempt int) int {
	s := 1 << min(attempt, 6) // 1,2,4,...,64
	if s > 60 {
		s = 60
	}
	return s - rand.IntN(s/2+1) // 50%-100% of s; always >= 1
}

// maxServerPause is how long a wait the server actually asked for may park the
// workers: 15 minutes, a Hub egress limit's "come back in ten" included. It is a clamp
// on *requested* waits only — a bare 5xx still gets the 5 s default, so a broken
// server can never park a run for a quarter of an hour on its own.
const maxServerPause = 900

// longPauseNotice is the wait above which the pause is announced once and shown in the
// progress line, because anything longer starts to look like a hang.
const longPauseNotice = 60

// retryAfterSeconds parses a Retry-After value: either a delay in seconds or an
// HTTP-date. now is a parameter so the date form is testable without sleeping. A
// missing, unparsable, zero or already-past value yields 0, meaning "no server
// guidance" — the caller then uses its own short default.
func retryAfterSeconds(h string, now time.Time) int {
	h = strings.TrimSpace(h)
	if h == "" {
		return 0
	}
	if n, err := strconv.Atoi(h); err == nil {
		if n <= 0 {
			return 0
		}
		return min(n, maxServerPause)
	}
	if t, err := http.ParseTime(h); err == nil {
		return clampPause(t.Sub(now))
	}
	return 0
}

// rateLimitResetSeconds parses the `X-RateLimit-Reset` / `RateLimit-Reset` form: epoch
// seconds at which the window opens again.
func rateLimitResetSeconds(h string, now time.Time) int {
	n, err := strconv.ParseInt(strings.TrimSpace(h), 10, 64)
	if err != nil || n <= 0 {
		return 0
	}
	return clampPause(time.Unix(n, 0).Sub(now))
}

// serverPauseSeconds reports how long the server asked us to wait, honouring
// Retry-After first (it is the explicit instruction) and then the rate-limit reset
// headers. 0 means none of them said anything usable; the 900 s clamp applies to
// server-stated waits only, which is the whole point of parsing them.
func serverPauseSeconds(h http.Header, now time.Time) int {
	if w := retryAfterSeconds(h.Get("Retry-After"), now); w > 0 {
		return w
	}
	for _, name := range []string{"X-RateLimit-Reset", "RateLimit-Reset"} {
		if v := h.Get(name); v != "" {
			if w := rateLimitResetSeconds(v, now); w > 0 {
				return w
			}
		}
	}
	return 0
}

// clampPause turns a wait into whole seconds to wait, 0 for anything already past, and
// never more than maxServerPause. Sub-second future waits round to 1 s rather than
// being dropped, so a header that says "in 200ms" is honoured as a short pause.
func clampPause(d time.Duration) int {
	if d <= 0 {
		return 0
	}
	s := int(d / time.Second)
	if s < 1 {
		s = 1
	}
	return min(s, maxServerPause)
}
