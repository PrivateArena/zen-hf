# PLAN: close the gaps where zen-hf trails `huggingface_hub`

Source of truth for delegated implementation work. Gap IDs (G1-G13) and all evidence are in
`STUDY_PROJECT_huggingface_hub.md`; this file only says *how* we fix them.
Read the study file's §3/§4 for the "why" before touching a work package.

## Non-negotiable invariants (every work package)

1. **Standard library only, no cgo, no new module requires.** `go.mod` must stay empty of requires.
   OS-specific syscalls go behind build tags; on Windows use `syscall.NewLazyDLL` (no `x/sys`).
2. **Write ordering is data-then-sidecar.** `fileStore.maybeSave` syncs the `.part` fd *before* the
   sidecar is written (`download.go:255-278`). Nothing may write the sidecar without a preceding sync.
3. **Credentials never leave the Hub origin.** Any change to `fileInfo.auth` must keep that true for
   CDN/S3 hosts; same-host (mirror) exceptions are the only relaxation allowed.
4. **Every network byte is charged to the rate limiter.** Discarding bytes with `io.CopyN(io.Discard,…)`
   without charging is a bug (`-l` is a product promise). The ≤4 KiB resolve probe is the only exemption.
5. **Cancellation must always leave `.part` + `.part.json` resumable** — no half-written sidecar, no
   lost bookkeeping beyond what the plan explicitly fixes.
6. **hfd CLI compatibility**: existing flags keep their names and semantics (`--include/--exclude`
   unanchored wildcard, `-x`, `-j`, `-l`, `--dataset`, `--local-dir`, `--revision`, `--hf_username`).
   New flags are additive and optional; the default behavior must stay "just work".
7. **Exit codes**: 0 ok · 1 error · 130 interrupted. Progress line stays one in-place line.
8. HTTP/1.1 stays pinned on the segment transport (`download.go:108`) — segmented ranges need
   per-connection isolation.
9. Verified facts to rely on (do not re-litigate):
   - `GET /api/<kind>/<id>?blobs=true` response **contains `sha`** (40-hex commit) — confirmed live 2026-12-12.
   - For **regular** files the resolve `ETag` **is the git blob sha1** — confirmed live:
     `git hash-object config.json == 10c66461e4c109db5a2196bff4bb59be30396ed8 ==` the `ETag` HF returned.
   - For **LFS/Xet** files `X-Linked-Etag` **is the sha256** — confirmed by the live run in `README.md`
     (`kokoro-v1_0.pth`).
   - Go's transport never adds `Accept-Encoding: gzip` when a `Range` header is set
     (`net/http/transport.go:3000-3001`), so segment bytes are never transparently decompressed.
   - Go's `os` applies `fixLongPath` (`os/path_windows.go:100`) on Windows file ops, so long paths work
     as long as we keep handing `os` normal paths.
   - Tree API `?expand=true` costs 50 entries/page vs 1000 → **no `expand=true`**; hashes come from
     etags, not from the tree.

---

## WP1 — Input safety and authentication (G1, G5, BUG-1)

### 1a. Reject unsafe repo paths — new file `repopath.go`

`func repoPathProblem(rel string) error` — returns non-nil for a path that must never be materialized.
Semantics mirror `huggingface_hub/_local_folder.py:196-228` (dual POSIX+Windows evaluation on *every*
platform, so a repo pulled on Linux cannot become an escape when the directory is later opened on Windows):

- split on both `/` and `\`; reject if any segment equals `..`;
- reject if the raw name starts with `/` or `\` (absolute / rooted);
- reject if it starts with `\\` (UNC — on Windows this makes the client authenticate to an attacker SMB
  share and leak a NetNTLMv2 hash);
- reject if any segment has a Windows drive prefix: a single ASCII letter followed by `:` (so `C:foo`,
  `c:/x` die, but `v1.0:pytorch/model.bin` — two-letter prefix — stays legal on POSIX and must NOT be
  rejected, real repos use it);
- reject a segment containing NUL;
- only when `runtime.GOOS == "windows"`, additionally reject reserved device names (`CON PRN AUX NUL
  COM1-9 LPT1-9`, case-insensitive, including the `name.ext` form), a trailing dot or trailing space,
  and any embedded `< > : " | ? *` character.

Wire it in at three places (defense in depth, cheap):
1. `walkTree` (`hf.go`) — skip the entry, count it, and after listing print one dim line
   `skipped N unsafe path(s): <first offender>`; the run continues.
2. `loadOrWalk` when a **cached** manifest is reused — filter its entries with the same function (an old
   manifest may already contain a bad path) and warn the same way.
3. `finalPath` (`download.go:125`) — change the signature to `(string, error)` and return
   `errUnsafePath`; callers surface it as a per-file error. `downloadFile` must not create any file
   before this check passes.

### 1b. Token discovery — `main.go` (or `auth.go`, new file, domain-named)

`func resolveToken(flagValue string) (token, source string)`; precedence:
`--hf_token` → `$HF_TOKEN` → `$HF_TOKEN_PATH` (file) → `$HF_HOME/token` → `~/.cache/huggingface/token`.
Read with `os.ReadFile`, `strings.TrimSpace`, tolerate a trailing newline, ignore unreadable candidates.
Set `o.token` once at the start of `download()`. Print `auth: token from $HF_TOKEN` (dim) so users know
who they are. When the token came from argv, print a one-line dim warning that argv is visible in `ps`
(theirs does this, `cli/_cli_utils.py:845-857`).

### 1c. BUG-1 — gated check demands a username it does not need

`hf.go:154` refuses gated repos unless *both* `--hf_token` and `--hf_username` are set; HF authenticates
with the token alone, so today a correct `--hf_token` run on a gated repo aborts with a false error.
Require only a token (after 1b, so env tokens count). Keep `--hf_username` parsed for hfd compatibility,
reworded in `--help` as legacy/ignored. Keep the existing "gated is false/true/manual" handling.

### Tests (WP1)
Table tests in a new `repopath_test.go`: `../../x`, `a/../../b`, `/etc/passwd`, `\\host\share\x`,
`C:Windows/x`, `c:/x`, `nul.txt` (windows-only expectation), `v1.0:pytorch/model.bin` (must pass),
`a/../b` vs `a/..b` (must pass), unicode paths (must pass).
`auth_test.go`: precedence order, trimming, missing file tolerated.

Verify: `go build ./... && go vet ./... && go test -race ./...`

---

## WP2 — Revision pinning and free space (G2, G3, BUG-3)

### 2a. Pin the commit for the whole run

- `ensureMetadata` already fetches the repo JSON that contains `sha`; parse it into the client
  (`client.commit string`) and persist it in the metadata cache file (see 2c).
- **Fetch metadata on every run.** Today the cache file short-circuits the request forever
  (`hf.go:108-111`); once `sha` becomes the pin, a permanently reused cache would freeze the resolved
  commit and re-introduce exactly the staleness 2a removes. New contract: try the network first; on
  success rewrite the cache; on network failure fall back to the cached copy with a dim
  `using cached metadata (resolved <short-sha>, <age> old)` note, so a dropped connection still lets a
  run proceed but never silently. One small JSON request per run is a cheap price for a correct pin; the
  tree listing stays cached as today (the new `Commit` fingerprint makes staleness visible).
- `resolveURL` (`download.go:130`) must use the pinned commit, not `o.revision`.
- If `--revision` is already 40-hex, use it directly without trusting the API.
- If the metadata response has no `sha` (older mirror): fall back to the `X-Repo-Commit` of the first
  successful `resolve` (`download.go:161`), pin it, and from then on treat a differing `X-Repo-Commit` as
  it is treated today. Log once, dim: `pinned <repo>@<short-sha>` vs `revision <name> not resolvable`.
- The manifest gains a `Commit` field used for reuse decisions: a cached list is only reusable when the
  resolved commit matches, so a force-push to `main` triggers a re-walk instead of a stale "Up to date".
- Sidecar behavior is unchanged (it already stores the commit from resolve, which now always matches).

Pure helper to keep this testable: `func pickPinnedRevision(requested, fromMetadata, fromResolve string) string`
(40-hex wins; precedence requested-if-hex → metadata → resolve).

Consequence to handle explicitly: `hasLocalData`/"Resuming" wording and the `Up to date` message must
print the pinned short sha so users can tell what they got.

### 2b. Free-space pre-check

New `freespace.go` (common: `freeBytes(dir string) (int64, bool)`) plus `freespace_unix.go`
(`syscall.Statfs`, `f_bavail * f_bsize`, resolve the *existing* parent if the target does not exist yet),
`freespace_windows.go` (`kernel32!GetDiskFreeSpaceExW` through `syscall.NewLazyDLL`), and a fallback
file returning `(0,false)` for other platforms so the package still builds.

Policy, evaluated once after the skip/needed pass in `main.go:245-260` (where `needed` bytes are known):
- unknown → say nothing;
- `free < neededRemaining + 1 GiB` → dim warning with both numbers, continue;
- `free < largest pending file` → hard error before touching the network (`exit 1`), message names the
  file, the required size and the free size;
- re-check before each file only if a previous check was within 2× of the boundary — do **not** statfs
  per file in the hot path.
Note in the message that `.part` files are pre-allocated sparse (`download.go:220`) and consume real
space on filesystems without sparse support.

### 2c. BUG-3 — metadata cache is not keyed by revision

`.zen-hf/repo_metadata.json` is reused purely on existence (`hf.go:108-111`), so `--revision v2` reuses
`main`'s cached metadata (wrong gated check, and after 2a a wrong pinned commit). Store the same kind of
fingerprint the manifest already uses (repoID, revision, endpoint, dataset, authSet) and re-fetch on
mismatch. Keep the file mode 0600 and the state dir 0700.

### Tests (WP2)
`pickPinnedRevision` table test; manifest/metadata fingerprint match-vs-renew tests (pure functions,
temp dirs); `freeBytes` smoke test on the temp dir (skip unless linux/darwin, assert `ok` and
`0 < free < 1 EiB`); a test that a manifest whose `Commit` differs forces a re-walk.

Verify: `go build ./... && go vet ./... && go test -race ./...`

---

## WP3 — Transfer resilience (G6, G7, G8, G10, G13)

### 3a. Retry budget keyed on progress (their best idea, `file_download.py:467-468`)
`fetchOnce` and `streamSeg` return the byte count written. In `fetchSeg` (`download.go:430-469`) replace
the fixed `maxAttempts=10` with: `noProgressFails` counter, reset to 0 whenever an attempt wrote ≥1 byte,
capped at 10 consecutive no-progress attempts; keep an absolute `maxTotalAttempts = 200` per segment so a
pathological server cannot loop forever. Backoff index follows the no-progress counter (cap 60 s, jitter
stays). `errChanged` still fails fast; `ctx` cancellation still wins.

### 3b. Persist bookkeeping on interrupt/error
In `downloadFile`, on every error return path call `store.maybeSave(true)` best-effort (once, ignore the
error) so Ctrl+C costs ~0 re-downloaded bytes instead of up to `saveInterval` (8 MiB) per in-flight file.
Must not resurrect a sidecar after `finalize` renamed the file away, and must not run after a rename.

### 3c. Server that ignores `Range` (their `file_download.py:403-418`, our `download.go:497-501`)
Delete the `io.CopyN(io.Discard, resp.Body, off)` approach (it is O(offset) and unthrottled).
New sentinel `errRangeIgnored`. On a 200 response to a ranged request: if `off == 0` just stream
the segment (**absolute 0, not the segment start** — an unranged body always begins at byte 0 of the
file, see WP5/1); otherwise close and return `errRangeIgnored`. Two consecutive `errRangeIgnored` on the same
file switch that file to `downloadSequential(ctx, store, f, target, size)`:
- re-resolve, then one stream from byte 0 to EOF,
- `WriteAt` every byte at its true offset (segments already `Done` get rewritten — identical content,
  and it guarantees one contiguous verified pass),
- advance each segment's `Done` as boundaries are crossed, charge the limiter for everything,
- honor the watchdog and the same retry rules, then go through the normal `finalize`.

### 3d. Rate-limit headers (`utils/_http.py:86-143` vs `download.go:670-676`)
`retryAfterSeconds`: integer seconds, else HTTP-date via `http.ParseTime`, else the
`X-RateLimit-Reset`/`RateLimit-Reset` epoch-seconds form. Raise the clamp from 120 s to 900 s; when the
resulting pause exceeds 60 s print one line `server asked us to wait <dur>, pausing all workers` so a
long pause never looks like a hang, and reflect the pause in the progress line suffix `(paused Ns)`.

Only count *server* waits toward the pause; do not let a 5xx without `Retry-After` push a 900 s pause
(keep the 5 s default).

### 3e. Keep credentials on same-origin redirects (`utils/_http.py:786-790` vs `download.go:194`)
In `resolve`, set `auth = false` only when the redirect target's host differs (case-insensitive) from the
endpoint host; keep the `Bearer` header for same-host redirects (mirrors that self-redirect, e.g. a
`HF_ENDPOINT` mirror answering 307 to a canonical path). Preserve today's behavior for CDN/S3 hosts — that
is the whole point, so add a comment saying which hosts are known-foreign (`cdn-lfs.hf.co`,
`cdn-lfs-us-1.hf.co`, `*.cloudfront.net`, `*.s3.amazonaws.com`) and treat "host != endpoint host" as the
default deny.

### 3f. BUG-4 — every downloaded file is counted twice in the progress line (found live, 2026-12-12)
`streamSeg` charges every byte to `progress.addBytes`, and then `finalize` calls
`progress.doneFile(size)` (`download.go:419`) which adds `size` to `doneBytes` **again**
(`progress.go:64-68`). Observed live: an 11-file, 5.31 MB pull (files verified to sum to exactly
5.31 MB) rendered `8.34MB/5.31MB` at 10/11 files and hit 100% early. Fix: `doneFile` increments
`doneFiles` only; byte accounting stays incremental (`addBytes` for this run's bytes, `credit` for
resumed bytes, `creditFile` for files completed before this run — those three already cover every byte
exactly once). Add a regression test that a completed download leaves `doneBytes` equal to the bytes
written, not double.

### Tests (WP3) — new `download_test.go` with `httptest.Server`
Adopt their case list (`tests/test_file_download.py:1324,1375,1231`):
1. server records the `Range` headers it receives; after two injected mid-body aborts, assert the exact
   sequence of requested ranges resumes from the written offset (our per-segment resume).
2. server answers 200 with the full body to a ranged request → assert the run completes via the
   sequential path and the file is byte-exact.
3. truncated body (Content-Length longer than body) → assert retry, not a silent short file.
4. `fetchSeg` budget: a handler that fails 9 times then succeeds must pass; 10 consecutive no-progress
   failures must fail the file.
5. `retryAfterSeconds` table: `120`, `"Wed, 21 Oct 2015 07:28:00 GMT"` (future/past), epoch reset, junk.
6. Resume-across-processes: create a `.part` + sidecar by hand, run the file, assert the first request
   starts at `Done`, not 0.
7. BUG-4: run one file to completion against a test server and assert `doneBytes == size` (and
   `doneFiles == 1`), plus a resumed-bytes case where `doneBytes == size` with a pre-seeded sidecar.

Verify: `go build ./... && go vet ./... && go test -race ./...`

---

## WP4 — Integrity, planning flags, console (G4, G9, G11)

### 4a. Verify what we wrote, for free (`_verification.py:84-140` equivalent)
New `verify.go`: `func expectedHash(etag string) (algo string, hex string, ok bool)` —
64-hex → `sha256` over file bytes; 40-hex → `git blob sha1` = `sha1("blob <size>\x00" + bytes)`; else
no verification. `func hashFile(path string, algo string) (string, error)` streams in 1 MiB chunks.
Both functions take an `io.WriterTo`/path, not a `*os.File` that workers are writing.

Hook into `finalize` (`download.go:370-421`): after the size check, before `os.Rename`, when
verification is enabled and the etag yields an algo — hash the `.part`, compare (case-insensitive).
On mismatch: do **not** rename; log `checksum mismatch (want … got …)`; truncate the `.part`, reset all
segment `Done` to 0, save, and mark the file for **one** full re-download attempt in this run; a second
mismatch is a hard error. This is also our guard against a corrupted pre-existing `.part`.

`--verify=off|new|all` (default `new`): `off` = size check only (for NFS users who cannot afford the
extra read); `new` = verify files written by this run; `all` = additionally hash every size-matched file
that the skip pass would otherwise trust (this is the `hf cache verify` equivalent and the audit tool for
pulls done by hfd/aria2/zen-hf before this feature existed). Report `verified N files (M KiB/s)` at the
end, dim. Extra local read cost must be documented in `--help` and the README.

Do not hash the resumed prefix separately — one pass over the final file covers it.

### 4b. `--dry-run` and `--force`
`--dry-run`: after listing/pinning, print the plan and exit 0 without any GET/PUT to file content:
```
repo@commit · revision <name>
will download  <n> files · <size>
already done   <n> files · <size>
resuming       <n> files · <partial>/<size>
total          <n> files · <size>   ->  <local-dir>
bandwidth cap  <human>/s · segments <n> MiB · -j <jobs> x -x <threads>
free space     <human> (needed <human>)
```
Reuse the counters `main.go:245-260` already computes; list pending files one per line with sizes, and
cap the listing at 50 entries with `… and N more` (or `--dry-run=full`? no: keep it simple, one flag,
`-v` prints all).
`--force`: ignore `.part`/sidecar and the size-match skip for pending files — delete the sidecar, truncate
and refetch from 0, and re-download files that look complete. Never delete a file the manifest does not
list. Print what it is discarding (count + bytes) so it is never surprising.

### 4c. Console discipline
`colorOn()`: false when `--no-color`, `NO_COLOR` set, `TERM=dumb`, stdout is not a character device
(`os.Stdout.Stat() & os.ModeCharDevice`), or on Windows unless VT enablement succeeded
(`SetConsoleMode(h, ENABLE_VIRTUAL_TERMINAL_PROCESSING)` via `syscall.NewLazyDLL`, `GetStdHandle`
`-11`). Route every escape sequence through it — including `progress.render` and the `\r\033[K` clears.
Add `User-Agent: zen-hf/<version>` to all requests (one place: a small `roundTripper` or in
`client.get`/`resolve`/`fetchOnce`), and `ZENHF_DEBUG=1` printing `> GET <url> range=<…> status=<…>`
for failed requests plus a runnable `curl` line for the failing request *without* the token.

### Tests (WP4)
Known-vector tests: `expectedHash` on the live-verified `config.json` case (40-hex git sha1) and a
synthetic sha256 file; `hashFile` on a temp file; `--force` clears bookkeeping; `--dry-run` writes
nothing (assert no `.part` created); color gating with `NO_COLOR`/non-tty.

Verify: `go build ./... && go vet ./... && go test -race ./...`

---

## WP5 — Correctness fixes found by review of WP1-WP3 (do this BEFORE WP4)

The plan's own WP3c condition was wrong (finding 1 below): my text said a `200` may be streamed when
`off == seg.Start`; the reviewer reproduced a promoted corrupt file from that. Fix the code, keep the
reasoning here so the mistake is not re-introduced.

| # | Sev | Defect (`file:line` at review time) | Required fix |
|---|---|---|---|
| 1 | CRIT | A `200` answer to a ranged request is accepted when `off == seg.Start`, so for any segment with `Start > 0` the **first bytes of the file** are written at a mid-file offset and the file is then promoted (and `clearRangeIgnored` means the sequential path never engages). `download.go:730` | Accept an unranged body only when `off == 0`; otherwise `errRangeIgnored`. Test must use a multi-segment file with `seg.Start > 0` and assert byte-exactness. |
| 2 | HIGH | A valid sidecar whose `.part` is gone is trusted: `loadSidecar` runs before the `.part` is opened, and `O_CREATE` then makes an all-zero file whose `Done` bytes were never written — worst case a zero-filled file promoted with **zero bytes transferred** (`download.go:325`) | In `openFileStore`, stat the `.part` **before** loading the sidecar; if it is missing, or its size != `info.size`, discard the sidecar and start fresh. Never extend a short `.part` and keep its `Done`. |
| 3 | MED | `patchSize` writes `c.manifest.Files[i].Size` unlocked while another worker's `saveManifest` marshals the same slice under `c.mu` — real `-race` data race and a lost-update on `manifest.json` (`hf.go:427-436`) | Hold `c.mu` across the whole read-modify-write; also update `TotalSize` (finding 12). |
| 4 | MED | `finalize`'s size check cannot fail: the `.part` was pre-truncated to exactly `size`, so the only gate is "the sparse file has the right length" (`download.go:604-619`) | Before renaming, assert `Σ Done == size` (no segment short) *and* the length; treat the length as an assertion and the sum as the gate. This is the interim integrity gate until WP4's hashes. |
| 5 | MED | Metadata is only scoped to the revision when `revision != "main"`, so for the default branch the pinned `sha` is the *default branch's* head while `walkTree` lists `main` — on a repo with both, file names and content come from two different revisions (`hf.go:211-214`) | Always request `/api/<kind>/<id>/revision/<requested>?blobs=true`; on a hard 4xx from the scoped call, retry the unscoped form once and warn if the returned `sha` does not correspond to the requested revision. Belt-and-braces: in `downloadFile`, if `pinned() != ""` and the resolve's `X-Repo-Commit` differs from the pin, return `errChanged` rather than mixing revisions. |
| 6 | MED | The free-space pre-check charges the **full** size of files that already have most bytes in a `.part`, so resuming a 10 GiB file with 8 GiB done and 2.5 GiB free aborts with exit 1 (`main.go:305-318`) | Subtract the on-disk resume credit (sum of sidecar `Done` for that file) from `neededBytes` and from `largestSize`. Compute it in the same pass that stats the final file; the sidecar read is tiny. |
| 7 | LOW-MED | The "already complete" fast path trusts a size match forever (`download.go:487-490`), so a wrong-content file of the right length is never re-fetched | Owned by WP4's `--verify=all`; leave the path, but do not make it worse. Note in `--help`/README that `--verify=all` is the audit. |
| 8 | LOW | `store.side.Size` read without the mutex (`download.go:718`, others at `:522,:527`) | Add `store.size()` and use it everywhere; keep the lock discipline uniform. |
| 9 | LOW | A token file containing an inner newline yields an invalid `Authorization` header and every request fails opaquely (`auth.go:52`) | Use the first non-empty line; on a header-invalid character, error naming the source path. |
| 10 | LOW | The 30 s stall watchdog is armed on the same context the rate limiter sleeps on, so below ~1.1 KB/s every 32 KiB read trips `errStall` and re-opens a request (`download.go:790`, `limiter.go:75`) | Reset the watchdog after a limiter wait (pass a `reset func()` into `limitedReader`) so the watchdog measures *network* idleness only. |
| 11 | LOW | Pause announcement is load-then-store, so two workers can print the notice twice, and a shorter new pause is never announced (`download.go:1043`) | CAS `pauseAnnounced` and announce only when the deadline actually moved. |
| 12 | LOW | `patchSize` never heals `manifest.TotalSize` or `progress.totalSize`, so `%`/ETA/the final `Done.` line go stale after an upstream size change (`hf.go:427`, `download.go:163`) | Keep totals in sync: adjust both by the delta (`progress.adjustTotal(delta)` on an atomic). |
| 13 | NIT | `.part.json.tmp` is renamed without `fsync` (safe failure direction); `freespace_windows.go` passes a UTF-16 buffer as a bare `uintptr` with no `runtime.KeepAlive` and bypasses `fixLongPath`; abandoning a `200` body lets Go drain ≤256 KiB uncharged; dead `if s < 1` branch in `pauseSuffix` | Fix the `KeepAlive` and the dead branch; document the other two as accepted in comments. |

**Test-coverage requirement (the reason finding 1 survived):** no existing test exercises concurrency
(`download_test.go` builds everything with `threads:1, concurrent:1`, and `runAll` is never called) or
the `200`-to-ranged branch for `seg.Start > 0`, `advanceSegs`' retry loop, `openFileStore`'s
missing-`.part` case, or `finalize`'s new `Σ Done` gate. Add:
- a `-race` stress test through `runAll`: ≥3 files × ≥2 segments × `-x 4` × `-j 3`, with injected
  mid-body aborts and `410` re-resolves, asserting `doneBytes == total` and byte-exact files;
- a patchSize/save race test under `-race` (two files drifting size at once);
- the four missing-path tests named above.

---

## Sequencing and cross-package contracts

Order: **WP1 → WP2 → WP3 → WP5 → WP4** (WP5 fixes the engine WP3 changed; WP4's verification hook sits
on top of `finalize`, so it must come after WP5/4 changed what `finalize` checks).

Shared contracts to preserve between packages:
- `sidecar` JSON: additive fields only, `sidecarVersion` bumps to 2 when segment state semantics change;
  an incompatible sidecar must fall back to a fresh download, never to a partial trust.
- `manifest`: additive fields only; fingerprint mismatch → re-walk.
- `fetchOnce`/`streamSeg` must keep returning bytes written (WP3) so later packages can reason about
  progress.
- New files are named after what they do: `repopath.go`, `auth.go`, `freespace.go`, `verify.go`,
  `download_test.go`. No `utils.go`/`helpers.go`/`misc/`.

## Acceptance (run at the end, on the merged result)

1. `go build -trimpath -ldflags="-s -w" -o zen-hf .` and the three cross builds succeed:
   `GOOS=linux GOARCH=arm64`, `GOOS=darwin GOARCH=arm64`, `GOOS=windows GOARCH=amd64`.
2. `go test -race ./...` green, `go vet ./...` clean, `grep -c require go.mod` still 0.
3. Live smoke on `hexgrad/Kokoro-82M` with `-l 5M -j 3 -x 2` into a temp dir: interrupt at ~30 MB,
   re-run, confirm resume starts near the interrupt point (not 0), final `sha256sum kokoro-v1_0.pth`
   starts `496dba11` as recorded in `README.md`, and `--dry-run` afterwards reports 0 pending.
4. `--dry-run` on a gated repo without a token fails with the auth message, not a tree error.
5. README updated: new flags (`-l` unchanged; `--verify`, `--dry-run`, `--force`, `--no-color`), token
   precedence, exit codes, and the "why we verify" note.

---

## WP6 — Fixes from the second review pass (verification, planning, CLI edge cases)

Same rules as WP5: `file:line` as of review, stdlib only, no new flags unless stated, tests pin each fix.

| # | Sev | Defect | Fix |
|---|---|---|---|
| 1 | MED (data safety) | `--verify=all` deletes a mismatching file **before** its replacement exists (`plan.go:214-221`). A mirror whose 40-hex etag is a plain content sha1 (not a git blob sha1) makes *every* regular file "mismatch" → audit deletes them all → re-download mismatches again → the repo is emptied and the run exits 1 | Never delete in the audit. Mark the file for refetch (`planFile.refetch`) and let the engine treat a size-matched file as pending; `finalize`'s `os.Rename` already replaces atomically, so the old bytes live until verified bytes replace them. If a name must be discarded, rename to `<name>.corrupt` (and say so), do not `os.Remove` |
| 2 | MED | `hashFile` is not cancellable (`verify.go:138-170`) → Ctrl+C during a hash of a huge file prints "please wait" and blocks for the whole read | `hashFile(ctx, …)`, check cancellation per 1 MiB chunk; a cancelled hash means "unknown", leave the file alone and do not count it as verified |
| 3 | MED-LOW | The mismatch re-download charges its discarded bytes to `progress` (`download.go:618-631`) → `doneBytes` can reach 2× size (sibling of the fixed `doneFile` bug) | Roll back (or never credit) the bytes of an attempt that ends in a checksum error; assert `doneBytes == size` in `TestMismatchRedownloadsOnceThenSucceeds` |
| 4 | LOW-MED | `resumeCredit` disagrees with the engine: it credits a wrong-length `.part` or a sidecar from another commit, both of which `openFileStore`/`loadSidecar` discard → the free-space pre-check becomes optimistic by exactly the bogus credit | `return 0` when the `.part` size != the file size; when the run is pinned, require `sc.Commit == pinned`; make the doc comment match the code |
| 5 | LOW | `--no-color` arrives too late: `run()` prints parse errors with the palette, `installSelf/uninstallSelf` never settle it (`main.go:71,261`) | Scan `os.Args` for `--no-color` in `run()` and call `applyColorPolicy` before the first print |
| 6 | LOW | A leading flag is eaten as the repo id (`main.go:109`): `zen-hf --no-color repo` fetches a repo named `--no-color` | Reject `args[0]` that starts with `-` (after the subcommand switch) with the help error |
| 7 | LOW | `--force` swallows the removal error (`download.go:612`) and `plan.go:136-140` has a no-op branch: on Windows/read-only dirs the plan announces a discard, the file survives, and the run dies at `os.Rename` | Report the removal error as a per-file failure; delete the dead branch |
| 8 | LOW | Verification counters `mismatched`/`bytes` are computed and never shown (`verify.go:176-183`) → "healed 2 corrupt files" prints the same line as "nothing wrong" | Print `verified N files · M corrected · K unverifiable` and make a corrected count > 0 impossible to miss |
| 9 | LOW | `redactSecrets` blocklist misses `sig`/`x-goog-signature` and the debug line promises a "runnable curl" it cannot keep after redaction (`console.go:184-217`) | Redact every query parameter except a small allowlist (`filename`, `download`, `head`, `range`) and reword help/README to "curl form with credentials removed" |
| 10 | LOW | A zero-length file is unresolvable in principle: `resolve` always sends `Range: bytes=0-0` and treats 416 as fatal, so a strict server (or mirror) makes any repo containing an empty file fail | Skip the `Range` header when the listed size is 0, and treat a `416` on a 0-byte file as "empty, verified by size" |
| 11 | LOW | A repo that legitimately lists `X.part`/`X.part.json` collides with our scratch naming for `X` | Compute the scratch suffix once per run from the manifest's path set: if `<final>.part` (or `.part.json`) is itself a listed file, use `<final>.zen.part` for every file in that run, so the choice is deterministic |
| 12 | COSMETIC | Second Ctrl+C force-exits 1 (`main.go:439`) while the README maps 130 to "interrupted"; unreachable `dryRun` guard in `auditComplete` (`plan.go:211`); `isHex`'s uppercase case is dead | Exit 130 on force-stop; drop the dead guard/dead case |
| 13 | DOC | `--dry-run` "creates nothing" is false: it creates the state dir and the metadata/manifest caches (`main.go:293-297`) | Keep the behavior (the caches are what make the next real run cheap) and fix the README/`--help` wording to "no content request, no data files written"; note the state dir is created |

Explicitly **not** in this pass: the palette-as-`var`s design (no race today; revisit only if a caller starts changing it mid-run), `--help` exiting 1 (hfd parity, keep).

---

## Status after implementation (2026-12-12)

WP1-WP6 are implemented, reviewed twice, and green (`go test -race`, 129 tests; cross-builds
linux/amd64+arm64, darwin/amd64+arm64, windows/amd64+386; `go.mod` still has zero requires).

### WP7 — decided during final review, implemented inline (no work package)

A mirror (or a typo) that makes the **scoped** metadata call fail must not let the *unscoped*
body choose the commit. The unscoped response describes the repo default, so pinning to it turned
`--revision nosuchbranch` into a quiet download of the default branch's tree. Now:
`client.metaUnscoped` marks such a body, the envelope records `unscoped` so a later cached fallback
cannot pin either, and the revision name stays in every URL — a bad revision fails in the file
listing (`tree API returned HTTP 404: Invalid rev id`), which is the correct place. Pinned by
`TestUnscopedMetadataNeverBecomesThePin` and `TestCachedUnscopedEnvelopeDoesNotPin`.

### Still open on purpose

- **G12 — concurrent-run lease.** Two zen-hf processes on one `--local-dir` share the same
  `.part` path. Because the segment layout is a pure function of the file size, both write
  identical bytes at identical offsets, so the practical outcome on a local filesystem is wasted
  bandwidth; on NFS the second process's `rename`/writes can hit `ESTALE`, and one process can
  finalize while the other still holds the fd. This was left out because a wrong lease is worse
  than none (a stale `.lock` after a container kill would block legitimate resumes) — which is
  exactly the lesson from `huggingface_hub`'s `file_download.py:1257-1261`. Design if it is ever
  wanted: record pid+boot-id in the sidecar, treat a *dead* pid as free (never block on it), and
  let it warn rather than refuse (`--take-over` to force). Correctness of the data must stay
  independent of the lease.
- **Windows runtime verification.** Everything compiles and vets for Windows (VT colours,
  `GetDiskFreeSpaceExW`, `fixLongPath` on `os` calls), but nothing has been *executed* on a real
  Windows console/filesystem — the portability claim rests on compile-time evidence plus Go's own
  long-path handling.
- Palette-as-`vars` (`console.go`): no race today because every write precedes the worker and
  monitor goroutines; revisit only if a caller ever changes it mid-run.
