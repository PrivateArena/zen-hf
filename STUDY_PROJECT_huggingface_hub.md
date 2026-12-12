# STUDY: huggingface_hub (`hf` CLI) vs zen-hf

Analyzed repo: `https://github.com/huggingface/huggingface_hub` → `/tmp/huggingface_hub`, HEAD `05091b9` ("[Download] Use cached files when the connection is dropped (#5589)"), depth-1 clone, ~81k LOC Python (3 files carry the download path: `file_download.py` 2223, `_snapshot_download.py` 719, `utils/_http.py` 1253).
Compared against zen-hf at `/media/jang/home/Deve/zen-hfd` (`main.go`, `hf.go`, `download.go`, `limiter.go`, `progress.go`).

All claims below carry a `file:line`. `[VERIFIED]` = read in source. Claims I could not confirm are labelled in §8.

---

## 1. Summary

`huggingface_hub` is the official HF Python client: a 16k-line API wrapper (`hf_api.py`), a Hub cache engine, an inference client, and a large `hf` Typer CLI whose subcommands cover download/upload/cache/auth/jobs/sandbox/buckets/extensions.
For the download path it is a **single-connection, sequential, per-file downloader** with **in-process** resume only: bytes stream into a process-unique temp file, the file is deleted on any failure, and there is no cross-process resume, no per-file multi-connection, and no client-side bandwidth throttle anywhere in the tree.
Its real engineering value is elsewhere: the *Hub cache* (content-addressed blobs keyed by etag, `refs/`, `snapshots/` symlinks, a per-commit tree cache, a cross-repo shared blob store), careful HTTP hygiene (manual redirect following so `Authorization` never leaves Hub origins, per-call timeouts, backoff that honors `Retry-After`/`ratelimit-reset`), a separate checksum verification engine (`hf cache verify`), and defensive filesystem code (path-traversal validation, disk-space probe, atomic rename that survives broken `flock` on Lustre/GPFS/NFS).
The failure the user reported — no resume after Ctrl+C or a drop — is structural, not a bug: the partial file is unlinked in a `finally` block, and the first per-file error aborts the whole snapshot.

---

## 2. Architecture comparison

### 2.1 huggingface_hub `hf download` (their flow) `[VERIFIED]`

```mermaid
flowchart TD
  A["hf download REPO"] --> B["repo_info → sha (commit pin)<br/>_snapshot_download.py:280-285"]
  B --> C{"tree cache hit?<br/>trees/&lt;commit&gt;.json :286"}
  C -- no --> D["list_repo_tree recursive<br/>1000/page (50 if expand)<br/>hf_api.py:4198-4202"] --> E["write_tree_cache :300"]
  C -- yes --> F["filter include/exclude"]
  E --> F
  D --> F
  F --> G["ThreadPoolExecutor max_workers=8<br/>_snapshot_download.py:141"]
  G --> H["per file: HEAD /resolve<br/>etag, size, xet hash :1651"]
  H --> I{"blob or pointer<br/>already exists?"}
  I -- yes --> J["return cached path"]
  I -- no --> K["tmp = etag.XXXXXXXX.incomplete<br/>file_download.py:2051"]
  K --> L{"xet available?"}
  L -- yes --> M["xet_get: Rust chunk<br/>download :499-604"]
  L -- no --> N["http_get: ONE connection,<br/>10 MiB chunks :460"]
  N --> O{"mid-body network error?"}
  O -- "yes, &lt;5 consecutive fails" --> P["recursive retry with<br/>Range: bytes=N- :469-486"] --> N
  O -- "exhausted / interrupt" --> Q["finally: tmp.unlink()<br/>ALL BYTES LOST :2090-2093"]
  M --> R["_chmod_and_move → blobs/&lt;etag&gt;<br/>+ symlink snapshots/&lt;commit&gt;/file"]
  N --> R
  G -. "any file raises" .-> S["cancel remaining futures<br/>snapshot aborts<br/>utils/tqdm.py:441-448"]
```

### 2.2 zen-hf (our flow)

```mermaid
flowchart TD
  A["zen-hf REPO"] --> B["repo metadata + gated check<br/>hf.go:108 (cached, not pinned)"]
  B --> C["treesize + recursive tree walk<br/>expand=false, Link-header pages"]
  C --> D[".zen-hf/manifest.json<br/>fingerprint: repo/rev/endpoint/filters"]
  D --> E["size-diff pass: completed files<br/>credited, not re-hashed"]
  E --> F["-j files in parallel"]
  F --> G["resolve: 1-byte Range GET<br/>X-Repo-Commit / X-Linked-Etag / size<br/>download.go:143"]
  G --> H["sparse .part (pre-truncate :220)<br/>+ .part.json sidecar (per-seg Done)"]
  H --> I["-x segment workers pull 32 MiB<br/>ranges from a per-file queue"]
  I --> J["global token-bucket limiter<br/>(-l) limiter.go, HTTP/1.1 only :108"]
  J --> K["sync-then-sidecar save every 8 MiB<br/>:255-278"]
  K --> L{"error?"}
  L -- "403/400/410/416" --> M["re-resolve signed URL,<br/>compare identity → errChanged"]
  L -- "429/5xx" --> N["global pause honors Retry-After"]
  L -- "30s idle" --> O["stall watchdog → retry"]
  L -- ok --> P["size check → rename → rm sidecar"]
  M --> Q["≤10 attempts/segment<br/>then: keep .part, exit 1"]
  O --> Q
  Q --> R["SIGINT: graceful cancel, exit 130,<br/>.part + sidecar KEPT"]
```

The two designs are not variants of one idea: they differ in the unit of transfer (whole file vs 32 MiB range), in failure granularity (snapshot vs segment) and in what survives a crash (nothing vs `.part` + sidecar).

---

## 3. Feature comparison

Legend: **=** we have it, comparable or better · **<** theirs is stronger · **missing** we lack it · **reject** not worth adopting.

### 3.1 Transfer engine

| # | Feature | State | Evidence / note |
|---|---|---|---|
| 1 | Cross-process resume of a partial file | **>** ours (theirs missing) | Theirs: unique temp name `file_download.py:2051`, `finally: tmp_path.unlink(missing_ok=True)` `:2090-2093`, and `_download_to_tmp_and_move` always calls `http_get` without `resume_size` `:2080-2086` — no code anywhere stats an existing partial to compute a start offset. Ours: `.part` + `.part.json` sidecar with per-segment `Done` validated against commit/etag/size/layout `download.go:213-256`. This is the root cause of the user's "Ctrl+C kills my download". |
| 2 | In-process resume after a dropped connection | **=** (both have it) | Theirs is genuinely good: catch `ConnectError/Timeout/RemoteProtocolError/ReadError` during *body iteration*, then recurse with `Range: bytes=<n>-` `_adjust_range_header` `:378-379`, `:469-486`; retry budget 5 **reset on every byte of progress** `:467-468`. Ours: per-segment retry `download.go:430-469`. Difference: theirs is capped at 5 *consecutive* no-progress attempts (better policy than ours — see gap G6); ours survives process death, theirs does not. |
| 3 | Per-file multi-connection (range) download | **>** ours | Theirs: exactly one `GET` per attempt; grep for `Range` in `src/` hits only the resume path, the error message and fsspec's single ranged read. No parallel ranges outside Xet. |
| 4 | Global bandwidth limit (`-l`) | **>** ours (theirs missing) | No throttle anywhere: grep `throttle|bytes_per_second|bandwidth|limit_rate` → only two prose comments and the retry `time.sleep(1)`. Our token bucket `limiter.go` is a differentiator, and it is what `-x`/`-j` need to stay predictable. |
| 5 | Connection count control | **=/**>** ours | `-j` × `-x` bounded 1-10, `MaxConnsPerHost = j*x+16` `download.go:104`. Theirs: httpx2 singleton client, no pool tuning, `max_workers` only. |
| 6 | Stall detection | **>** ours | 30 s idle watchdog resets on data `download.go:558-567`. Theirs: `HF_HUB_DOWNLOAD_TIMEOUT=10` is a per-read socket timeout — a server trickling 1 byte/9 s never trips it. |
| 7 | HTTP/1.1 pinning for range isolation | **>** ours | `TLSClientConfig{NextProtos: ["http/1.1"]}` `download.go:108`. Note the tradeoff: it costs us HTTP/2 multiplexing; it is correct for segmented ranges. |
| 8 | 200-instead-of-206 handling | **<** theirs | Both handle it, theirs is safer: truncate the file back to the resume point, restart from 0, roll the progress counter back `:403-418`. Ours: `io.CopyN(io.Discard, resp.Body, off)` `download.go:499-501` — on a 40 GiB file at offset 30 GiB that burns the entire prefix (and bypasses the limiter, since the discard is not a `limitedReader`). See gap G8. |
| 9 | Xet / chunk-dedup transport | **reject** (see §5) | `xet_get` `:499-604`, Rust `hf_xet` extension; content-addressed chunk cache `HF_XET_CACHE` (`constants.py:345`). Genuinely better throughput for near-duplicate checkpoints — and the Python layer passes only a path, so *its* resume lives entirely in Rust we cannot inspect; partial output at the unique temp path is unlinked on failure, so even they cannot resume Xet from the Python side. |
| 10 | Size>50 GB guard on plain HTTP | **=** ours N/A | `MAX_HTTP_DOWNLOAD_SIZE=50 GB` `constants.py:37`, `file_download.py:380-385` exists because their path is one stream; segmentation removes the constraint. Reject as a feature; our ranges are 32 MiB. |

### 3.2 Correctness / integrity

| # | Feature | State | Evidence / note |
|---|---|---|---|
| 11 | Post-download content verification | **<** theirs (as a capability), **missing** in ours | Their download path checks **size only** (`expected_size != new_resume_size` → `OSError`, `:489-495`); sha256 is computed in exactly one narrow case (metadata missing + etag is a 64-hex string, `:1470-1487`). But they ship a real verifier separately: `hf cache verify` → `utils/_verification.py:84-140` (sha256 for LFS entries, git-sha1 for regular blobs). Ours: size only, both at finalize `download.go:404-421` and on the skip path `download.go:305-311`. See gap G4. |
| 12 | Repo-path → local-path safety validation | **<** theirs, **missing** in ours | Theirs: `_validate_relative_filename` `_local_folder.py:196-228` rejects `..` segments, absolute paths, Windows drive-relative (`D:foo`), UNC (`\\host\share`) — the docstring explicitly names the **NetNTLMv2 hash leak via UNC path resolution** and evaluates both POSIX and Windows rules on every platform. Ours: `finalPath = filepath.Join(localDir, filepath.FromSlash(rel))` `download.go:125-127`, no check — `filepath.Join` cleans `..` and happily escapes `localDir`. See gap G1. |
| 13 | Commit pinning of the whole run | **<** theirs | Theirs resolves `repo_info.sha` once, validates it as 40-hex, then downloads everything from `resolve/<commit_hash>/` `_snapshot_download.py:280-285`, `:536`. Ours uses the branch name per file (`resolveURL` `download.go:130-140`); a push to `main` mid-run mixes files from two commits, and our per-file `X-Repo-Commit` `:161` only detects it *after* the fact. See gap G2. |
| 14 | Two-process safety on shared/network filesystems | **<** theirs (deliberate) | Theirs writes a process-unique temp and atomically renames; the comment at `file_download.py:2043-2049` explains the incident class: on Lustre/GPFS/some NFS, `flock(2)` succeeds for every caller, so a shared `<etag>.incomplete` gets interleaved appends from two processes. Locks are therefore *best-effort* and correctness never depends on them (`:1257-1261`). Ours shares one `.part` path — see gap G12 for the analysis (probably benign on local fs, racy on NFS). |
| 15 | Disk-space pre-check | **<** theirs (warning-only) | `_check_disk_space` walks up parents, `shutil.disk_usage`, warns `:771-795`, called for tmp + destination `:2057-2060`. Ours: no statfs anywhere (`grep Statfs|disk_usage` → 0 hits). ENOSPC after 200 GB is the worst possible time to learn. See gap G3. |
| 16 | Never send credentials to a CDN | **=** ours | Ours sets `auth=false` after any redirect `download.go:194`. Theirs is more precise: it *follows* redirects manually (max 20) and keeps the header while the target is a Hub origin, stopping before leaving it `utils/_http.py:741-800`. Our blunt version drops auth on a same-origin redirect, which can break gated repos behind a mirror that self-redirects. See gap G13. |
| 17 | Identity model (commit + etag + size) | **=** ours | `sidecar{Commit,Etag,Size,Segs}` `download.go:70-77`; equivalent strength to their `blob_path = blobs/<etag>` identity. Ours is actually better on one axis: we invalidate on segment-layout change, they invalidate only on etag. |
| 18 | Healing a stale size in the listing | **=** ours | `client.patchSize` `hf.go:216-227` vs their `expected_size` overwrite from `X-Linked-Size` `:1721-1725`. |
| 19 | Trust model for "already cached" | **=** both weak | Both trust a size/existence match. Their newest feature is exactly that: after #5589, a dropped/reset connection during the metadata HEAD is swallowed and the cached `snapshots/<commit>/<file>` is returned **if it exists** — existence only, no content check (`file_download.py:1148-1210`, `_snapshot_download.py:304-314`; PR body notes the test was removed in HEAD). We should not copy the "no content check" part (see G4). |
| 20 | UTF-8 / special-character filenames, long Windows paths | **~** theirs broader | They quote every URL segment (`hf_hub_url:275-281`) **and** wrap filesystem paths in `\\?\` extended form (`utils/_paths.py:40-64`) for deep/long Windows paths. We quote segments (`resolveURL`, `escapeRepo`); we do nothing Windows-long-path specific — see §8 open question. |

### 3.3 Orchestration / API usage

| # | Feature | State | Evidence / note |
|---|---|---|---|
| 21 | Parallel files | **=** ours | Theirs `max_workers=8` default, threads. Ours `-j` 1-10. |
| 22 | Per-file error isolation | **>** ours | Theirs: **one failed file aborts the whole snapshot** — `hf_thread_map` does `future.result()`, cancels remaining futures and re-raises (`utils/tqdm.py:441-448`); no failure summary, no end-of-run retry, no keep-going. Ours: per-file error, other files continue, exit 1 with "re-run to resume". Their behaviour is precisely the "connection dropped and now I must start over" complaint. |
| 23 | Tree listing cache | **=** ours | Theirs `trees/<commit>.json` keyed by commit hash (`_tree_cache.py:19,89-92`). Ours `manifest.json` keyed by `revision` **name** + filter fingerprint (`hf.go:161-186`) → after a force-push our cached list is stale (fix falls out of G2). |
| 24 | Pagination | **=** ours | They use cursor pages (1000/page, 50/page with `expand=True`, `hf_api.py:4198-4202`); we follow the `Link: rel="next"` header `hf.go:262-275`. Same result. The 1000→50 page-size cliff is important for G4's cost estimate. |
| 25 | `--dry-run` | **missing** in ours | `cli/download.py:40-92,193-226` prints "will download N files (out of M) totalling X" + a per-file table, without touching the network for content. Cheap and genuinely useful before a 700 GB pull. Gap G9. |
| 26 | `--force-download` | **missing** in ours | Theirs re-downloads regardless of cache. We have no escape hatch for "I suspect this file is corrupt but the size matches". Gap G9. |
| 27 | Rich machine-readable CLI output (`--format json`, `-q`) | **reject** | `cli/_cli_utils.py:404-407`. Nice for a general-purpose `hf`; zen-hf has one verb and a manifest file for scripting. |
| 28 | Offline modes (`HF_HUB_OFFLINE`, `local_files_only`) | **reject** (mostly) | Request hook raises on every call `utils/_http.py:291-294`, then the cache path is used. For a *downloader*, "pretend the network is gone" is a library concern (transformers), not a CLI one. The one fragment worth keeping is our existing manifest reuse — already there. |
| 29 | `hf://` URIs as repo arguments | **reject** | `cli/download.py:107-127`. Only makes sense because they have a filesystem abstraction. |
| 30 | Repo types model/dataset/space/kernel | **<** partially | They cover 4 types; we cover model + dataset (`--dataset`). Spaces are `models/`-shaped repos and work through our path today with `--dataset` absent — I did not verify a space download. Low impact; folded into G5 as an option, not a blocker. |

### 3.4 Auth / environment

| # | Feature | State | Evidence / note |
|---|---|---|---|
| 31 | Token from env / token file | **missing** in ours | They read `HF_TOKEN`, `HF_TOKEN_PATH`, and the `hf auth login` store (`constants.py:264-272`), warn when a token appears inline on argv (`cli/_cli_utils.py:845-857`). Ours: `--hf_token` only — `os.Getenv` appears exactly 4 times in the tree: `HF_ENDPOINT`, `ZENHF_LIMIT_RATE`, `HFD_LIMIT_RATE`, `PATH` (`main.go:84,183,186,421`). Gap G5. |
| 32 | Gated-repo early failure | **=** ours | `checkGated` `hf.go:144-158` (hfd parity). Theirs raises `GatedRepoError` from the HEAD and deliberately does not fall back to cache `:1999-2005`. |
| 33 | `--hf_username` | **reject (keep accepting)** | Their CLI has no username concept at all (grep: only repo-id parsing). Ours keeps it purely for hfd flag compatibility and only uses it in the gated check — that is honest legacy, do not extend it. |
| 34 | 429 / egress-limit handling | **=/**> ours for throughput | Ours: one global pause extended by `Retry-After`, honouring max-wins across workers `download.go:652-668`; that is better for many-segment clients than their per-call sleep. Theirs: `_DEFAULT_RETRY_ON_STATUS_CODES=(408,429,500,502,503,504)`, exponential 1→8 s `_http.py:462-467,574`, `Retry-After`/`ratelimit-reset` parsed incl. HTTP-date `_http.py:514-537,86-143`, plus a distinct `EgressLimitError`. Our `retryAfterSeconds` parses integer seconds only and clamps at 120 s `download.go:670-676`. Gap G10. |
| 35 | User-Agent / origin tagging, `X-Request-Id`, `HF_DEBUG` curl echo | **missing** (tiny) | `utils/_http.py:284-320`, `constants.py:321`. A `zen-hf/<ver>` UA costs one line and helps when HF support debugs a customer's egress. Also useful: a debug mode that prints the equivalent curl. Gap G11. |

### 3.5 Surface & packaging

| # | Feature | State | Evidence / note |
|---|---|---|---|
| 36 | Install / uninstall | **=** ours | `installSelf`/`uninstallSelf` `main.go:281-330` covers what `hf update`'s installer does for a single binary. |
| 37 | Self-update over network | **reject** | `cli/system.py:29-88` (`pip`/`brew`/standalone). Without signed artifacts this is a supply-chain liability, and `install` already covers the need. |
| 38 | Static, dependency-free cross-compiled binary | **>** ours | Theirs needs Python, `httpx2`, `filelock`, `tqdm`, `hf_xet` (binary wheel) (`setup.py:18-22`). Our `go build` matrix (linux/darwin/windows × amd64/arm64, ~6-7 MB) is the stated goal and it is met. |
| 39 | Progress UX | **=** different, ours fits resume | They render per-file tqdm + two aggregated bars (`_AggregatedTqdm`, `_snapshot_download.py:486-528`), with careful rollback on Range-ignored restarts `:415-417`. Ours: one line, atomic counters, resumed bytes excluded from the rate so a resume shows no fake spike (`progress.go:87-96`). No gap; their per-file bars would fight our segmented model. |
| 40 | Color/TTY discipline | **missing** in ours | We always emit ANSI (`main.go:16-22`, `progress.go:119`). Piping to a log gets escape spam; legacy Windows consoles show `[31m` garbage. `HF_HUB_DISABLE_PROGRESS_BARS` tri-state exists on their side (`constants.py:253-258`). Gap G11. |
| 41 | Upload / commit / scheduler | **reject** | `cli/upload.py:53-112`, `_upload_pipeline.py`, `_commit_scheduler.py`. Out of hfd's contract; large surface (LFS batch API, PR creation, `--every` cron). |
| 42 | Cache manager (`cache ls/rm/prune/verify`) | **split**: `verify` → G4; rest **reject** | `cli/cache.py:420-925`. `ls/rm/prune` are meaningful only for *their* blob/symlink/refs layout; our layout is the user's directory tree, which they can `rm` themselves. `prune` does have one idea worth stealing: it deletes every `*.incomplete` on demand `:793-799` — i.e. an explicit "throw away partial state" verb (covered by `--force`, G9). |
| 43 | Everything else in the CLI (jobs, sandbox, buckets, `cp`, `sync`, skills, extensions, inference, webhooks, billing, resource-groups, papers, discussions, collections) | **reject** | 100+ subcommands (`cli/hf.py:96-133`); `jobs.py` alone is 2264 lines. Each is a product surface, not a downloader concern. Notably `hf sync`/`buckets` is *their* resumable object-store transfer — a different problem than Hub→disk. |
| 44 | Test coverage of transfer edge cases | **<** theirs (test *cases*, not our infra) | They pin: exact re-issued `Range` header sequence after each injected mid-body failure (`tests/test_file_download.py:1324-1318`), 200-with-Range-request must not concatenate (`:1375`), short body must raise (`:1231`), missing Content-Length falls back to expected size (`:1540`), no `.incomplete` left behind (`:753`), lock file retained (`:759`), >50 GB guard (`:1669`), tree-cache/incomplete-snapshot (`test_snapshot_download.py:271`). Our 15 tests are unit-level (`limiter_test.go`, `progress_test.go`, `util_test.go`) — no HTTP-level test at all. Gap G7-adjacent; I recommend the same case list against `httptest.Server`. |

---

## 4. Prioritized gaps (impact ÷ effort)

Effort: S ≤ 1 h, M ≤ 1 day, L > 1 day.

| Rank | ID | Gap | Effort | Impact | Why it is real |
|---|---|---|---|---|---|
| 1 | G1 | Reject unsafe repo paths | S | High (security) | `_local_folder.py:196-228` documents the exact attack on the exact hole in `download.go:125`. |
| 2 | G2 | Pin the revision to a commit SHA for the whole run | S | High | `_snapshot_download.py:280-285`; without it a mid-run push yields a mixed-commit model. |
| 3 | G3 | Free-space pre-check + headroom | S | High | `file_download.py:771-795`; ENOSPC is the most expensive failure mode of a large pull. |
| 4 | G4 | Content verification (sha256/git-sha1) | M | High | `utils/_verification.py:84-140` proves the hashes are obtainable and that HF considers it necessary. |
| 5 | G5 | Token discovery (env/file) + inline-token warning | S | Med-High | `constants.py:264-272`, `cli/_cli_utils.py:845-857`; today CI must put the token on argv. |
| 6 | G6 | Retry budget keyed on progress, not on attempt count | S-M | Med-High | `file_download.py:467-468`; our `maxAttempts=10` gives up on a link that is *slowly winning*. |
| 7 | G7 | Sidecar force-save on interrupt | S | Medium | ≤8 MiB/file re-downloaded after every Ctrl+C (`saveInterval` `download.go:29`). |
| 8 | G8 | Fix the 200-instead-of-206 fallback | S | Medium | `download.go:499` can discard `off` bytes; theirs restarts `:403-418`. |
| 9 | G9 | `--dry-run` and `--force` | S-M | Medium | `cli/download.py:40-92`; preview + escape hatch for "size matches but content is suspect". |
| 10 | G10 | `Retry-After` HTTP-date + `ratelimit-reset`, raise the 120 s clamp | S | Low-Med | `_http.py:86-143` vs `download.go:670-676`. |
| 11 | G11 | TTY/`NO_COLOR` gating, `User-Agent`, optional curl echo | S | Low-Med | Small, but this is a CLI people pipe to logs and run on Windows. |
| 12 | G12 | Cross-process guard for `.part` (pid + `O_EXCL` lease) | M | Medium | Their unique-temp design (`file_download.py:2043-2049`) exists because `flock` silently succeeds on Lustre/GPFS/NFS. |
| 13 | G13 | Keep `Authorization` on same-origin redirects | S | Low-Med | `utils/_http.py:786-790` vs `download.go:194`; matters for `HF_ENDPOINT` mirrors. |

### G1 — Path traversal (P0) `[VERIFIED gap]`
Repo paths come straight from the tree API and are joined into `localDir`. `filepath.Join` cleans `..`, so a file named `../../.ssh/authorized_keys` (or on Windows `\\host\share\x`, which triggers SMB auth to the attacker host during resolution) writes outside the download directory.
Fix sketch, mirroring their dual-POSIX/Windows rule so a repo pulled on Linux cannot explode when later read on Windows:

```
for each manifest path:
    reject if any "\\"-normalized segment == ".."
    reject if path starts with "/" or contains ":", or a segment has a drive letter, or starts with "\\"
    reject empty segments and reserved Windows names (CON, NUL, ...) [optional]
    then join — and re-check the cleaned result is still under localDir
```
Counter-argument: the tree API is HF's own, so exploiting this needs a malicious/gated repo name — a real but non-ambient threat; and hfd/aria2 had the same hole, so users do not expect a change. It is ~20 lines and one test; do it.

### G2 — Commit pinning (P0)
Resolve the branch to a 40-hex commit once, then use it for (a) the manifest cache key, (b) every `resolveURL`, (c) the sidecar identity. Their model also lets them skip a network round-trip on the next run (`snapshots/<rev>/<file>` exists → return, no HEAD, `file_download.py:1113-1126`).
Note: the metadata response we already fetch may not include `sha` without `expand` (`sha` is an expandable property, `hf_api.py:203,229`), and we already receive `X-Repo-Commit` on the very first resolve `download.go:161` — cheapest correct source may be "pin from the first successful resolve, then re-issue any file whose `X-Repo-Commit` differs" (today that mismatch only triggers a re-resolve/`errChanged`). Pick one, verify against the live API.
Counter-argument: pinning means a branch update during a long pull is *silently* ignored; we would want `--follow`-free behaviour documented.

### G3 — Free-space pre-check (P0)
`syscall.Statfs` (linux/darwin) → `f_bavail * f_bsize`; on Windows `GetDiskFreeSpaceEx` via `syscall`, or skip with a note. Warn at start if `remaining_size + headroom > free`; the interesting design point is the `.part` is pre-truncated to full size (`download.go:220`) — on filesystems without sparse files that already consumes the space, so the pre-check also explains "why did it fail instantly". Their version warns and proceeds; I would warn and proceed too (users over-commit space on purpose), but *fail* if free < one segment.
Counter-argument: statfs on network mounts can be slow/wrong; must degrade to "unknown".

### G4 — Content verification (P1)
The strongest argument for this is our own design: the sidecar proves *offsets*, nothing proves *bytes*. A pre-truncated `.part` whose sidecar was written after `Sync()` is correct-by-construction for our writes, but a size-matched file skipped at `download.go:305-311` is trusted blind (their cache does the same, which is exactly why they shipped `hf cache verify`).
How the hashes are available: the recursive tree entry carries `blob_id` (git blob sha1) for **every** file and `lfs.sha256`/`xet_hash` for LFS/Xet files (`_tree_cache.py:58-62`, `_snapshot_download.py:287-299`). Our `treeEntry` currently decodes only `type/path/size` with `expand=false` (`hf.go:41-46`).
Plan:
```
walkTree: expand=true → store {size, blobID, sha256?} per file in the manifest
on finalize: read the .part once, hash it, compare → mismatch = retry segment (do NOT rename)
on skip path (file exists, size matches): verify only with --verify (full repo audit)
hash choice: sha256 for LFS files, git-sha1("blob <len>\0"+data) for regular files
```
Counter-arguments, all real: (a) `expand=true` drops page size 1000 → 50 (`hf_api.py:4198-4202`), i.e. 20× more listing calls for a big repo; (b) hashing a 700 GB pull adds one full sequential local read — on NFS or a spinning array that can add hours; (c) HF's non-LFS `blob_id` requires a git-framing prefix in the hash, easy to get subtly wrong; (d) sha256 is unavailable for some legacy/odd entries → must degrade to size. Recommendation: verify-by-default for files we downloaded this run, opt-in (`--verify`) for pre-existing files.

### G5 — Token discovery (P1)
Order: `--hf_token` → `HF_TOKEN` → `HF_TOKEN_PATH` → `~/.cache/huggingface/token` (their store location, `constants.py:264-272`), so a `hf auth login`ed user gets zen-hf working with zero flags. Also print a dim warning if the token is on argv ("visible in `ps`"). Keep `--hf_username` accepted but stop requiring it for the gated check when a token came from the environment (currently `hf.go:154` demands *both*).
Counter-argument: reading a token file silently changes who the CLI is authenticated as — surprising for multi-account users; mitigate by printing `auth: token from $HF_TOKEN_PATH` in dim text.

### G6 — Progress-based retry budget (P1)
Change `maxAttempts` from "10 tries per segment" to "N consecutive tries that wrote **zero** bytes", mirroring their `_nb_retries = 5` reset `file_download.py:467-468`, keeping our jittered backoff and adding a per-file wall-clock or per-error-class ceiling so a hard 404-class error still fails fast.
Counter-argument: unbounded retries can hang a scripted pull forever; the no-progress bound plus backoff cap (60 s) is what keeps it honest.

### G7 — Sidecar save on interrupt (P2)
On `ctx.Err()` in `downloadFile`'s error path, call `store.maybeSave(true)` before returning. Today only every 8 MiB is recorded (`download.go:29,265`), so each Ctrl+C costs up to 8 MiB × `-j` in re-downloaded bytes — precisely the "resume isn't quite free" complaint. Correctness is already fine (data is `Sync`ed before the sidecar `download.go:270-277`).
Counter-argument: an fsync per file on cancel adds a tail-latency blip on hard-mounted NFS; bounded and worth it.

### G8 — 200-instead-of-206 (P2)
`io.CopyN(io.Discard, resp.Body, off)` is O(offset). Replace with: treat "Range ignored" as a retryable condition (re-resolve, since a `200` on a signed CDN URL often means the CDN rewrote the request), and only after repeated ignores restart the whole *file* sequentially from 0 — their rule (`:403-418`). Also note this discard path currently bypasses the token bucket, so a Range-ignoring CDN breaks the `-l` guarantee (relevant to our headline feature).
Counter-argument: HF/CloudFront honour `Range` on `/resolve/`; this is defensive, not a live bug.

### G9 — `--dry-run` / `--force` (P2)
`--dry-run`: print resolved commit, file count, filtered bytes, and the skip/pend/resume breakdown (we already compute exactly this in `main.go:229-259` — it is a formatting job). `--force`: ignore manifest + `.part` + completed-file matches and refetch. `--prune-part` equivalent to their `cache prune` deleting `*.incomplete`.
Counter-argument: more flags means more combinations in `parseArgs` and more help text; small but not zero.

### G10 — Rate-limit header parsing (P2)
Support HTTP-date `Retry-After` and the `x-ratelimit-reset` family (`_http.py:86-143`), and reconsider the 120 s clamp for a Hub egress limit that says "wait 15 minutes".
Counter-argument: honouring long pauses makes an interactive run look hung — print the pause deadline in the progress line, not just "paused".

### G11 — Console discipline (P2)
Detect a TTY (`os.Stdout.Stat() & ModeCharDevice`) and honour `NO_COLOR`/`--no-color`; on Windows, enable virtual-terminal processing or drop colors; add `User-Agent: zen-hf/<version>`; optional `ZENHF_DEBUG=1` prints the equivalent curl for the failing request (their `HF_DEBUG` does this, `utils/_http.py:318-319`).
Counter-argument: ANSI-on-Windows-10 is usually fine, so this is polish; but "fully portable binary" is a stated product goal, and escape garbage in a `nohup` log is what makes people call a tool unpolished.

### G12 — Concurrent-run guard (P2)
Two zen-hf runs against the same `--local-dir` both open the same `.part` with independent sidecars. Because segment layout is a pure function of size (`computeSegments` `download.go:295`) the two writers target identical offsets with identical bytes, so the outcome is probably benign on a local filesystem — but the finalize `rename` + `Remove(sidecar)` from one run while the other still writes, and NFS `ESTALE` on a renamed open handle, are not benign.
Cheapest honest fix: write the pid + a nonce into the sidecar, refuse to start if a live pid owns a `.part` in this dir, and offer `--take-over`. (Do not copy their "unique temp per process": it is what destroyed cross-process resume for them.)
Counter-argument: a pid lease leaves stale locks that block legitimate re-runs after a container kill — must treat a dead pid as free, and never let the lock affect data correctness (their lesson, `file_download.py:1257-1261`).

---

## 5. Explicit rejections (each with the reason)

| Rejected | Rationale |
|---|---|
| Xet transport (`xet_get`, `hf_xet`) | Rust extension + Hub chunk protocol; breaks "standard library only, one static binary" and HF-side dedup is a storage optimisation, not a transfer one for one-shot pulls. |
| Hub cache layout (`blobs/<etag>` + `refs/` + `snapshots/` symlinks) and shared blob store | Different product: hfd's contract is a plain directory tree the user can `ls`/`mv`; symlinks also break Windows and `rsync` workflows. |
| `hf cache ls/rm/prune` | Meaningless without their cache layout; `--force` (G9) covers the useful 5% (`prune` deleting `*.incomplete`). |
| `hf://` URIs, fsspec filesystem, `hf_file_system.py` (1874 lines) | Streaming/FS semantics, not pull-to-disk. |
| Upload surface (`hf upload`, `_upload_pipeline.py`, `_commit_scheduler.py`, LFS batch, `--create-pr`, `--every`) | Out of hfd's scope; it is a second product with commit/PR semantics. |
| Self-update (`hf update`) | Needs signed artifacts; `install`/`uninstall` already exist. |
| Extensions/plugins, `_uv_script_header.py`, skills | Python-distribution mechanisms with no meaning for a Go binary. |
| jobs / sandbox / buckets / `cp` / `sync` / inference / webhooks / billing / collections / discussions / papers | Separate Hub products; scope creep of the highest order (`cli/jobs.py` = 2264 lines alone). |
| `--repo-type space|kernel` | Spaces are model-shaped repos and datasets are covered; add only on demand. |
| `HF_HUB_OFFLINE` / `local_files_only` | Library-level air-gap semantics; our manifest cache already gives the useful part. |
| 50 GB plain-HTTP size guard | Artifact of their single-stream path; our 32 MiB ranges have no such limit. |
| Per-file tqdm bars | They aggregate a single-file progress bar; with `-x` ranges per file our one-line aggregate is the right UI. |
| `--format json` / `-q` structured output | One verb, one manifest file; low value against flag-surface cost. |
| Their "dropped connection → trust cached file" (#5589) *as implemented* | Returning an unverified file on a network error is how you silently serve a corrupt model to 200 GPUs; our version must be G4 (verify, then trust). |

---

## 6. What zen-hf already does better (do not "fix" these)

1. Resume across processes with segment-level granularity — they removed/deleted this class entirely (`:2043-2049`, `:2090-2093`).
2. Bandwidth cap shared across all connections (`limiter.go`) — absent in theirs; note our cap is charged *after* the read, so it throttles but never trips the stall watchdog.
3. Failure granularity: one bad file does not abort the run; theirs does (`utils/tqdm.py:441-448`).
4. Multi-connection per file + range verification (`verifyContentRange`, `download.go:520-545`) — their `Range` handling never cross-checks the returned `Content-Range` against the expected total size.
5. Idle watchdog vs a per-read socket timeout.
6. Speed accounting that excludes resumed credits (`progress.go:87-96`) — their progress bar is rolled back by hand on Range-ignored restarts, which is the same problem seen from the other side.
7. Static, dependency-free cross-compilation.

---

## 7. Suggested work order

```
Phase 1 (safety, ~half a day):  G1 path validation · G2 commit pin · G3 free-space · G5 token discovery
Phase 2 (resume hardening):     G6 progress-based retry · G7 save-on-interrupt · G8 200-response fallback · G13 auth-on-same-origin
Phase 3 (integrity):            G4 sha256/git-sha1 verify (manifest expand=true + finalize hash + --verify audit)
Phase 4 (UX surface):           G9 --dry-run/--force · G11 TTY/UA/debug-curl · G10 retry-after dates
Phase 5 (evaluate on demand):   G12 concurrent-run lease
Parallel, cheap: port their edge-case test list (§3.5 #44) onto httptest.Server — Range-sequence, 200-vs-206, short-body, no-leftover.
```

---

## 8. Open questions / not fully confident

- **Does the base `/api/models/<id>?blobs=true` response include `sha`?** For G2 I need the commit hash; the client only documents `sha` as an *expandable* property (`hf_api.py:203,229`), so we may need `expand[]=sha`, a one-line resolve, or to pin from the first `X-Repo-Commit`. Not verified against the live API.
- **Go transport gzip/Range interaction.** I rely on Go not adding `Accept-Encoding: gzip` when a `Range` header is present, so our segment bytes stay raw. The code suggests this is guaranteed, but I did not verify the Go version in use, and the Hub *does* serve some text files gzip+chunked (`file_download.py:424-430`). Belt-and-braces: `Transport.DisableCompression = true` and refuse any response with `Content-Encoding`.
- **Windows long paths.** They wrap every path in `\\?\` (`utils/_paths.py:40-64`) because deep repo trees exceed `MAX_PATH`. I could not verify Go's behaviour for `os.OpenFile`/`MkdirAll` on long paths in our toolchain — needs a real Windows test with a >260-char nested dataset path.
- **Windows build actually works.** `syscall.SIGTERM` compiles on Windows but is not deliverable; `os.Chmod` is a no-op; ANSI colors need VT enablement. I did not run the windows/arm64 build or a Windows smoke test this session.
- **Concurrent zen-hf runs.** I reasoned that identical segment layout makes double-writers "probably benign"; I did not test it, and NFS rename/`ESTALE` behaviour is unverified.
- **Xet resumability.** Any resume inside `hf_xet` is a Rust-side property, unobservable from this repo (and `pyproject.toml:36-37` notes there are no stubs). Their Python layer definitively cannot resume Xet across runs (the temp file it hands over is unlinked on failure).
- **httpx2 default connection-pool limits.** Unverifiable here (package not installed), so I cannot state their real concurrency ceiling.
- **Was cross-process resume ever supported?** The `#4228` comment implies a shared `<etag>.incomplete` existed before; with a depth-1 clone I cannot check whether any code path ever *read* it back.
- **Space-type repos** and the `treesize` endpoint's behaviour for them: untested in our code.
- I did not execute their test suite (deps absent), so every behavioural claim about theirs is static-reading evidence, cited per line above.
