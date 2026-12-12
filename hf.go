package main

// Hugging Face API client: metadata + gated check, tree size, recursive tree walk,
// and the on-disk manifest (cached file list with an options fingerprint).

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

type manifestFile struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

// manifest is persisted to <stateDir>/manifest.json. The fingerprint fields decide
// whether a cached file list can be reused; changing any option forces a re-walk.
type manifest struct {
	RepoID   string `json:"repo_id"`
	Revision string `json:"revision"`
	Endpoint string `json:"endpoint"`
	Dataset  bool   `json:"dataset"`
	Includes []string
	Excludes []string
	AuthSet  bool `json:"auth_set"`
	// Commit is the pinned revision the listing was taken from (WP2a). It is
	// additive: an older manifest has "" and is only reused by an unpinned run.
	Commit string `json:"commit"`

	Files      []manifestFile `json:"files"`
	TotalFiles int            `json:"total_files"`
	TotalSize  int64          `json:"total_size"`
}

type treeEntry struct {
	Type string `json:"type"`
	Path string `json:"path"`
	Size int64  `json:"size"`
}

type client struct {
	opts     *options
	http     *http.Client
	stateDir string
	manifest *manifest
	mu       sync.Mutex // serializes manifest writes (patchSize runs in worker goroutines)

	commitMu sync.Mutex // guards commit, which workers read while resolving
	commit   string     // 40-hex revision the whole run is pinned to; "" while unpinned

	// metaUnscoped records that the metadata body came from the *unscoped* endpoint
	// form, i.e. it describes the repo's default branch and not the revision this run
	// asked for. Such a body may answer the gated check but must never become the pin.
	metaUnscoped bool
}

// setCommit pins the run to sha unless it is not a full commit hash.
func (c *client) setCommit(sha string) {
	pin := pickPinnedRevision("", sha, "")
	if pin == "" {
		return
	}
	c.commitMu.Lock()
	c.commit = pin
	c.commitMu.Unlock()
}

// pinned returns the commit this run is downloading from, or "" when unpinned.
func (c *client) pinned() string {
	c.commitMu.Lock()
	defer c.commitMu.Unlock()
	return c.commit
}

// pinFromResolve adopts the X-Repo-Commit of a resolve as the run's pin. It only
// wins while the run is still unpinned, i.e. when the metadata API gave us no
// "sha" (older mirror, self-hosted gateway), and says so once. From then on the
// per-file X-Repo-Commit comparison in fetchOnce keeps guarding the identity.
func (c *client) pinFromResolve(sha string) {
	pin := pickPinnedRevision("", "", sha)
	if pin == "" {
		return
	}
	c.commitMu.Lock()
	if c.commit == "" {
		c.commit = pin
		fmt.Printf("%srevision %s not resolvable to a commit; pinned %s (best-effort)%s\n",
			colorDim, c.opts.revision, shortSHA(pin), colorNC)
	}
	c.commitMu.Unlock()
}

// apiRevision is the revision to put in API and /resolve/ URLs: the pinned commit
// once the run has one, otherwise the name the user asked for. When the pin only
// arrives late (no metadata "sha", so it comes from the first resolve) the tree
// listing and treesize above it have already run against the branch name — that
// is the best such an endpoint allows, and the per-file commit header check in
// fetchOnce still catches a move between listing and download.
func (c *client) apiRevision() string {
	if p := c.pinned(); p != "" {
		return p
	}
	return c.opts.revision
}

func newClient(o *options, stateDir string) *client {
	tr := &http.Transport{
		MaxIdleConns:        16,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 15 * time.Second,
	}
	return &client{
		opts:     o,
		http:     &http.Client{Transport: tr, Timeout: 120 * time.Second},
		stateDir: stateDir,
	}
}

// repoAPIPath is the models/... or datasets/... prefix used by the metadata APIs.
func (c *client) repoAPIPath() string {
	kind := "models"
	if c.opts.dataset {
		kind = "datasets"
	}
	return kind + "/" + escapeRepo(c.opts.repoID)
}

func escapeRepo(id string) string {
	parts := strings.Split(id, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return strings.Join(parts, "/")
}

func escapePath(p string) string {
	parts := strings.Split(p, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return strings.Join(parts, "/")
}

func (c *client) get(ctx context.Context, rawurl string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", rawurl, nil)
	if err != nil {
		return nil, err
	}
	setUserAgent(req)
	if c.opts.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.opts.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		debugFailedRequest(req, 0, err)
	} else if resp.StatusCode >= 400 {
		debugFailedRequest(req, resp.StatusCode, nil)
	}
	return resp, err
}

// metadataCache is the on-disk envelope of <stateDir>/repo_metadata.json. The
// first five fields are the fingerprint (BUG-3): the cached body may only be used
// for the same repo, revision *name*, endpoint, dataset flag and auth state, so
// `--revision v2` can never inherit main's gated answer or main's commit.
type metadataCache struct {
	RepoID    string    `json:"repo_id"`
	Revision  string    `json:"revision"`
	Endpoint  string    `json:"endpoint"`
	Dataset   bool      `json:"dataset"`
	AuthSet   bool      `json:"auth_set"`
	FetchedAt time.Time `json:"fetched_at"`
	SHA       string    `json:"sha,omitempty"`
	// Unscoped marks a cached body whose "sha" is the default branch's, not the
	// requested revision's (see client.metaUnscoped). Absent means scoped, which is
	// true of every envelope written before this field existed.
	Unscoped bool            `json:"unscoped,omitempty"`
	Raw      json.RawMessage `json:"raw,omitempty"`
}

func (mc *metadataCache) matches(o *options) bool {
	return mc.RepoID == o.repoID && mc.Revision == o.revision && mc.Endpoint == o.endpoint &&
		mc.Dataset == o.dataset && mc.AuthSet == (o.token != "")
}

// newMetadataCache builds the envelope to persist for the current options. now is
// a parameter so the fingerprint/age logic is testable without sleeping.
func newMetadataCache(o *options, data []byte, now time.Time) metadataCache {
	return metadataCache{
		RepoID:    o.repoID,
		Revision:  o.revision,
		Endpoint:  o.endpoint,
		Dataset:   o.dataset,
		AuthSet:   o.token != "",
		FetchedAt: now,
		SHA:       metaSHA(data),
		Raw:       json.RawMessage(data),
	}
}

// newMetadataCacheScoped is the envelope for a body that describes the revision the
// run asked for (scoped) or the repo default (unscoped).
func newMetadataCacheScoped(o *options, data []byte, now time.Time, unscoped bool) metadataCache {
	mc := newMetadataCache(o, data, now)
	mc.Unscoped = unscoped
	return mc
}

// metaSHA returns the 40-hex commit of a repo metadata response body, or "" when
// the endpoint does not report one (older mirrors).
func metaSHA(data []byte) string {
	var m struct {
		SHA string `json:"sha"`
	}
	if json.Unmarshal(data, &m) != nil {
		return ""
	}
	return pickPinnedRevision("", m.SHA, "") // "" unless it really is a full sha
}

// fetchMetadata GETs the repo metadata *scoped to the revision the run asked for*. The
// scoping is unconditional (WP5/5): the old code only added /revision/<name> for a name
// other than "main", so a `--revision main` run on a repo whose default branch is, say,
// `master` pinned the commit of the *default* branch while the tree listing came from
// `main` — file names and content from two different revisions.
//
// An endpoint that refuses the scoped path with a hard 4xx (a mirror without the
// revision form, an unknown revision) gets exactly one retry of the unscoped form, and a
// warning when the revision is a name whose commit we then cannot confirm.
//
// transient reports whether the failure is worth falling back to the cached copy for:
// transport errors and 5xx answers are, a 4xx answer (unknown repo, bad token) is not.
func (c *client) fetchMetadata(ctx context.Context) (data []byte, transient bool, err error) {
	requested := c.opts.revision
	base := c.opts.endpoint + "/api/" + c.repoAPIPath()
	scoped := base + "/revision/" + escapePath(requested) + "?blobs=true"
	data, status, rerr := c.getMetadata(ctx, scoped)
	if rerr == nil && status == 200 {
		return data, false, nil
	}
	if rerr == nil && status >= 400 && status < 500 {
		// The endpoint will not answer for that revision path: try the plain form once.
		udata, ustatus, uerr := c.getMetadata(ctx, base+"?blobs=true")
		if uerr == nil && ustatus == 200 {
			c.metaUnscoped = true
			if !isFullSHA(requested) {
				fmt.Printf("%smetadata for revision %q refused (HTTP %d); using the repo default for the credential check only%s\n",
					colorDim, requested, status, colorNC)
				if sha := metaSHA(udata); sha != "" {
					fmt.Printf("%swarning: %s is the endpoint's default commit; %q is not pinned and must resolve in the file listing%s\n",
						colorDim, shortSHA(sha), requested, colorNC)
				}
			}
			return udata, false, nil
		}
		if uerr != nil {
			return nil, false, fmt.Errorf("failed to fetch metadata from %s (HTTP %d) and from %s (%v)", scoped, status, base, uerr)
		}
		return nil, ustatus >= 500, metadataError(base, ustatus, udata)
	}
	if rerr != nil {
		return nil, true, rerr // transport failure: the cached copy may still be usable
	}
	return nil, status >= 500, metadataError(scoped, status, data)
}

// getMetadata performs one metadata GET. A non-200 is not an error here: the caller
// decides what a given status means, and the body is returned for the message.
func (c *client) getMetadata(ctx context.Context, rawurl string) (data []byte, status int, err error) {
	resp, err := c.get(ctx, rawurl)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	data, err = io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, 0, err
	}
	return data, resp.StatusCode, nil
}

func metadataError(where string, status int, data []byte) error {
	snip := string(data)
	if len(snip) > 300 {
		snip = snip[:300]
	}
	return fmt.Errorf("failed to fetch metadata from %s. HTTP status code: %d.\n%s", where, status, snip)
}

// loadMetadataCache returns the cached metadata when the file exists *and* its
// fingerprint matches the current options; anything else (including the pre-WP2
// bare-body format) is a miss.
func (c *client) loadMetadataCache() (*metadataCache, bool) {
	data, err := os.ReadFile(filepath.Join(c.stateDir, "repo_metadata.json"))
	if err != nil {
		return nil, false
	}
	var mc metadataCache
	if json.Unmarshal(data, &mc) != nil || len(mc.Raw) == 0 || !mc.matches(c.opts) {
		return nil, false
	}
	return &mc, true
}

// saveMetadataCache persists the envelope (0600: the body can name private files). It
// records whether the body was scoped, because a later cached fallback must not pin a
// commit it only ever learned from the default branch.
func (c *client) saveMetadataCache(data []byte) error {
	out, err := json.Marshal(newMetadataCacheScoped(c.opts, data, time.Now().UTC(), c.metaUnscoped))
	if err != nil {
		return err
	}
	path := filepath.Join(c.stateDir, "repo_metadata.json")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, out, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ensureMetadata fetches the repo metadata on EVERY run, pins the commit it
// carries (WP2a) and enforces the gated-repo credential check. The cached copy is
// a fallback for an unreachable endpoint only — short-circuiting on file existence
// would freeze the pin forever — and only when its fingerprint matches (BUG-3).
func (c *client) ensureMetadata(ctx context.Context) error {
	data, transient, ferr := c.fetchMetadata(ctx)
	if ferr == nil {
		if err := c.saveMetadataCache(data); err != nil {
			return err
		}
		// An unscoped body describes the default branch, so its "sha" is not the commit
		// this run asked for. Pinning to it would turn a typo in --revision into a quiet
		// download of the default branch's tree; leaving the name in the URLs makes the
		// listing fail instead. The pin then comes from the first resolve (authoritative
		// for the bytes actually served) via client.pinFromResolve.
		if !c.metaUnscoped {
			c.setCommit(pickPinnedRevision(c.opts.revision, metaSHA(data), ""))
		}
		return c.checkGated(data)
	}
	// Cancellation and hard (4xx) refusals are never papered over with a cache.
	if !transient || ctx.Err() != nil {
		return ferr
	}
	cached, ok := c.loadMetadataCache()
	if !ok {
		return ferr
	}
	pin := pickPinnedRevision(c.opts.revision, cached.SHA, "")
	if cached.Unscoped {
		// The cached "sha" is the default branch's, not this revision's (see above).
		pin = pickPinnedRevision(c.opts.revision, "", "")
	}
	c.setCommit(pin)
	resolved := "unknown"
	if pin != "" {
		resolved = shortSHA(pin)
	}
	age := "unknown"
	if !cached.FetchedAt.IsZero() {
		age = agoString(time.Since(cached.FetchedAt))
	}
	fmt.Printf("%susing cached metadata (resolved %s, %s old)%s\n", colorDim, resolved, age, colorNC)
	return c.checkGated(cached.Raw)
}

// checkGated exits early for gated/private repos when credentials are missing,
// matching hfd's behavior (gated is false, true, or the string "manual").
func (c *client) checkGated(data []byte) error {
	var m struct {
		Gated json.RawMessage `json:"gated"`
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return nil // unparsable metadata: skip the gated check rather than block
	}
	g := strings.TrimSpace(string(m.Gated))
	// HF authenticates with the token alone; --hf_username is legacy hfd baggage
	// and is not needed here (BUG-1).
	if g != "" && g != "false" && g != "null" && c.opts.token == "" {
		return fmt.Errorf("the repository requires authentication, but no token was passed. " +
			"Use --hf_token or set HF_TOKEN (see https://huggingface.co/settings/tokens).")
	}
	return nil
}

// fetchTreeSize returns the total size of the revision (cheap, revision-specific).
// ok is false when the endpoint lacks this API; callers treat size as unknown.
func (c *client) fetchTreeSize(ctx context.Context) (size int64, ok bool) {
	apiPath := c.repoAPIPath() + "/treesize/" + escapePath(c.apiRevision())
	resp, err := c.get(ctx, c.opts.endpoint+"/api/"+apiPath)
	if err != nil {
		return 0, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return 0, false
	}
	var m struct {
		Size int64 `json:"size"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&m); err != nil {
		return 0, false
	}
	return m.Size, true
}

// loadOrWalk returns the cached manifest when its fingerprint matches the current
// options *and* the commit that listing was taken from, otherwise walks the repo
// tree and persists a fresh one.
func (c *client) loadOrWalk(ctx context.Context) (*manifest, error) {
	path := filepath.Join(c.stateDir, "manifest.json")
	if data, err := os.ReadFile(path); err == nil {
		var m manifest
		if json.Unmarshal(data, &m) == nil && m.matches(c.opts, c.pinned()) {
			// An old manifest may already contain an unsafe path (saved before the
			// check existed); filter it so reuse cannot smuggle one back in.
			if kept, n, first := filterUnsafe(m.Files); n > 0 {
				fmt.Printf("%sskipped %d unsafe path(s): %s%s\n", colorDim, n, first, colorNC)
				m.Files = kept
			}
			c.manifest = &m
			return &m, nil
		}
	}
	inc := patternsToRegex(c.opts.includes)
	exc := patternsToRegex(c.opts.excludes)
	if colorsOn { // a spinner nobody can clear is just a line in a log
		fmt.Printf("%sListing files...%s", colorDim, colorNC)
	}
	files, skippedUnsafe, firstUnsafe, err := c.walkTree(ctx, inc, exc)
	fmt.Print(clearLine())
	if err != nil {
		return nil, fmt.Errorf("failed to list repository files: %w (re-run to retry)", err)
	}
	if skippedUnsafe > 0 {
		fmt.Printf("%sskipped %d unsafe path(s): %s%s\n", colorDim, skippedUnsafe, firstUnsafe, colorNC)
	}
	m := &manifest{
		RepoID:   c.opts.repoID,
		Revision: c.opts.revision,
		Endpoint: c.opts.endpoint,
		Dataset:  c.opts.dataset,
		Includes: c.opts.includes,
		Excludes: c.opts.excludes,
		AuthSet:  c.opts.token != "",
		Commit:   c.pinned(),
		Files:    files,
	}
	sum := int64(0)
	for _, f := range files {
		sum += f.Size
	}
	fmt.Printf("%sListed %d files (%s)%s\n", colorDim, len(files), human(sum), colorNC)
	if err := c.saveManifest(m); err != nil {
		return nil, err
	}
	c.manifest = m
	return m, nil
}

func (m *manifest) matches(o *options, commit string) bool {
	return m.RepoID == o.repoID && m.Revision == o.revision && m.Endpoint == o.endpoint &&
		m.Dataset == o.dataset && m.AuthSet == (o.token != "") && m.Commit == commit &&
		eqStrings(m.Includes, o.includes) && eqStrings(m.Excludes, o.excludes)
}

func eqStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (c *client) saveManifest(m *manifest) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.saveManifestLocked(m)
}

// saveManifestLocked writes the manifest; c.mu must be held by the caller.
func (c *client) saveManifestLocked(m *manifest) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(c.stateDir, "manifest.json.tmp")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(c.stateDir, "manifest.json"))
}

// patchSize updates a manifest entry when the remote size differs from the listed one
// (force-push between listing and download), so the size-diff loop converges. It returns
// the delta it applied to the run's byte total, which the caller forwards to the progress
// monitor (WP5/12).
//
// The whole read-modify-write — the mutated Files slice included in the marshalled JSON —
// runs under c.mu (WP5/3). It used to touch c.manifest.Files[i].Size with no lock at all
// while another worker's saveManifest was marshalling the very same slice: a real data
// race, and a lost update whenever the two writes interleaved.
func (c *client) patchSize(path string, size int64) int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.manifest == nil {
		return 0
	}
	i := -1
	for j := range c.manifest.Files {
		if c.manifest.Files[j].Path == path {
			i = j
			break
		}
	}
	if i < 0 || c.manifest.Files[i].Size == size {
		return 0
	}
	delta := size - c.manifest.Files[i].Size
	c.manifest.Files[i].Size = size
	c.manifest.TotalSize += delta // heal the total too, not just the entry (WP5/12)
	_ = c.saveManifestLocked(c.manifest)
	return delta
}

// walkTree pages through the recursive tree API, keeping only files that match the
// include/exclude filters. Entries with unsafe repo paths (see repoPathProblem) are
// skipped, not listed; the count and first offender are returned for one summary line.
func (c *client) walkTree(ctx context.Context, inc, exc *regexp.Regexp) (files []manifestFile, unsafeSkipped int, firstUnsafe string, err error) {
	apiPath := c.repoAPIPath()
	u := fmt.Sprintf("%s/api/%s/tree/%s?recursive=true&expand=false",
		c.opts.endpoint, apiPath, escapePath(c.apiRevision()))
	for u != "" {
		resp, err := c.get(ctx, u)
		if err != nil {
			return nil, 0, "", err
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
		resp.Body.Close()
		if readErr != nil {
			return nil, 0, "", readErr
		}
		if resp.StatusCode != 200 {
			snip := string(data)
			if len(snip) > 300 {
				snip = snip[:300]
			}
			return nil, 0, "", fmt.Errorf("tree API returned HTTP %d: %s", resp.StatusCode, snip)
		}
		var entries []treeEntry
		if err := json.Unmarshal(data, &entries); err != nil {
			return nil, 0, "", fmt.Errorf("parsing tree page: %w", err)
		}
		for _, e := range entries {
			if e.Type != "file" || !keepPath(e.Path, inc, exc) {
				continue
			}
			if perr := repoPathProblem(e.Path); perr != nil {
				unsafeSkipped++
				if firstUnsafe == "" {
					firstUnsafe = e.Path
				}
				_ = perr // the run continues; offenders are summarized after listing
				continue
			}
			files = append(files, manifestFile{Path: e.Path, Size: e.Size})
		}
		u = nextPageLink(resp.Header.Get("Link"))
	}
	return files, unsafeSkipped, firstUnsafe, nil
}

// filterUnsafe drops manifest entries whose repo paths must not be materialized,
// returning the kept entries plus the skipped count and first offending path.
func filterUnsafe(files []manifestFile) (kept []manifestFile, n int, first string) {
	for _, f := range files {
		if err := repoPathProblem(f.Path); err != nil {
			n++
			if first == "" {
				first = f.Path
			}
			continue
		}
		kept = append(kept, f)
	}
	return kept, n, first
}

func keepPath(path string, inc, exc *regexp.Regexp) bool {
	if inc != nil && !inc.MatchString(path) {
		return false
	}
	if exc != nil && exc.MatchString(path) {
		return false
	}
	return true
}

// nextPageLink extracts the rel="next" URL from a pagination Link header.
func nextPageLink(link string) string {
	for _, part := range strings.Split(link, ",") {
		if !strings.Contains(part, `rel="next"`) {
			continue
		}
		start := strings.Index(part, "<")
		end := strings.Index(part, ">")
		if start >= 0 && end > start {
			return part[start+1 : end]
		}
	}
	return ""
}

// patternsToRegex turns wildcard patterns ('*' matches any run of characters, everything
// else literal) into one unanchored alternation regex, matching hfd's semantics.
func patternsToRegex(pats []string) *regexp.Regexp {
	if len(pats) == 0 {
		return nil
	}
	parts := make([]string, len(pats))
	for i, p := range pats {
		q := regexp.QuoteMeta(p)
		q = strings.ReplaceAll(q, `\*`, `.*`)
		parts[i] = q
	}
	return regexp.MustCompile(strings.Join(parts, "|"))
}

// human formats a byte count with decimal units, matching the HF UI and hfd.
func human(b int64) string {
	if b < 0 {
		b = 0
	}
	units := []string{"B", "KB", "MB", "GB", "TB", "PB"}
	v := float64(b)
	i := 0
	for v >= 1000 && i < len(units)-1 {
		v /= 1000
		i++
	}
	if i == 0 {
		return strconv.FormatInt(int64(v), 10) + "B"
	}
	return strconv.FormatFloat(v, 'f', 2, 64) + units[i]
}
