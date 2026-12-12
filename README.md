# zen-hf

Hugging Face CLI downloader in Go: excellent resume, bandwidth limiting, content
verification, one static binary.
Standard library only — no dependencies, no cgo. Replaces the deprecated bash hfd
(same CLI surface).

## Build

```
go build -trimpath -ldflags="-s -w" -o zen-hf .
```

Cross-compile (no toolchain files needed, pure Go):

```
GOOS=linux   GOARCH=arm64  go build -trimpath -ldflags="-s -w" -o dist/zen-hf-linux-arm64  .
GOOS=darwin  GOARCH=arm64  go build -trimpath -ldflags="-s -w" -o dist/zen-hf-darwin-arm64 .
GOOS=windows GOARCH=amd64  go build -trimpath -ldflags="-s -w" -o dist/zen-hf-windows.exe  .
```

Result: ~7 MB static binaries for linux/darwin/windows on amd64/arm64.

## Usage

```
zen-hf <REPO_ID> [--include pat1 pat2 ...] [--exclude pat1 ...] [--hf_username u] [--hf_token t]
          [-x segments] [-j parallel-files] [-l 6M] [--dataset] [--local-dir path] [--revision rev]
          [--verify off|new|all] [--dry-run] [--force] [--no-color]
zen-hf install | uninstall | --version
```

`-l` caps the TOTAL speed across all files and segments (K/M/G suffixes, decimals).
Env: `HF_ENDPOINT`, `HF_TOKEN`, `HF_TOKEN_PATH`, `HF_HOME`, `NO_COLOR`, `ZENHF_DEBUG`,
`ZENHF_LIMIT_RATE` (legacy `HFD_LIMIT_RATE` also read). `zen-hf --help` documents every
flag.

### Authentication

`--hf_token` is optional. A token is looked for, in this order, and the first hit wins:

1. `--hf_token` (a one-line warning reminds you that argv is visible in `ps`)
2. `$HF_TOKEN`
3. the file in `$HF_TOKEN_PATH`
4. `$HF_HOME/token`
5. `~/.cache/huggingface/token` (what `hf auth login` writes)

The source is printed (`auth: token from $HF_TOKEN`), never the value. A token file's
first non-blank line is used; a line that cannot be sent as a header (control character,
non-ASCII) is an error naming the file, not a 401 on every request. `--hf_username` is
accepted for hfd compatibility and ignored: the Hub authenticates with the token alone.

### Planning: `--dry-run` and `--force`

`--dry-run` pins the revision, lists the repo, looks at the disk and prints the plan, then
exits 0. It makes no request for file content and writes no data files, but it is not
side-effect free: like every run it creates the `.zen-hf` state directory and refreshes the
metadata and manifest caches inside it — which is what makes the next real run cheap:

```
hexgrad/Kokoro-82M@f3ff357  (revision main)
will download   0 files · 0B
already done    0 files · 0B
resuming        1 file · 43.03MB/327.21MB
total           1 file · 327.21MB  ->  /tmp/zenhf-wp4
bandwidth cap  none · -j 2 x -x 4 · segments 33.55MB
free space     22.66GB (needed 284.19MB)
    284.19MB  kokoro-v1_0.pth (resuming from 43.03MB)
```

The pending list is capped at 50 paths (`… and N more`). Combined with `--force` it prints
what *would* be discarded.

`--force` is the "I suspect this file" hatch: files the listing says are complete are
deleted and re-downloaded from byte 0, and any `.part`/sidecar for a listed file is thrown
away first. It prints what it discards, and it only ever touches files the listing names —
your own files in the directory are left alone.

## How it works

- **Revision pinning**: the repo metadata is fetched on every run and its `sha` pins the
  whole job — listing, treesize and every `/resolve/<commit>/…` URL. The header says what
  a branch name meant at that moment: `hexgrad/Kokoro-82M (main → f3ff357)`. A branch that
  moves mid-download can otherwise mix two revisions into one `.part`; a resolve whose
  `X-Repo-Commit` disagrees with the pin is an error, not a resume. If the endpoint gives
  no `sha`, the first resolve's `X-Repo-Commit` is adopted and said out loud. A mirror that
  refuses `/revision/<name>` answers the credential check from the repo default but does
  **not** get to choose the commit: the name stays in every URL, so a typo in `--revision`
  fails in the file listing instead of quietly downloading the default branch.
- **Path safety**: a repo path is never materialized if it escapes `--local-dir` on POSIX
  *or* on Windows (`..`, absolute/UNC, `C:` drive prefixes, NUL; on Windows also `NUL.txt`,
  trailing dots/spaces and `< > : " | ? *`). Offenders are skipped when listing and
  re-checked before any write.
- **Listing**: HF tree API (paginated, resumable), include/exclude wildcard filters,
  cached in `.zen-hf/manifest.json` with an options *and commit* fingerprint; `treesize`
  gives the total.
- **Identity**: each file is resolved with a 1-byte ranged GET; `(X-Repo-Commit,
  X-Linked-Etag/ETag, size)` identifies the content. Signed CDN URLs are re-resolved
  when they expire (403/400/410/416); repo credentials are never sent to a foreign host
  (a redirect that stays on the endpoint origin keeps them, so `HF_ENDPOINT` mirrors work).
- **Verification** (`--verify`, default `new`): after the last byte of a file is synced and
  before it is renamed, the `.part` is hashed once and compared with the identity header —
  `X-Linked-Etag` is the file's sha256 for LFS/Xet objects, and a regular file's `ETag` is
  its git blob sha1 (`sha1("blob <size>\0" + content)`, i.e. what `git hash-object`
  prints). A mismatch is not renamed: the `.part` *and its sidecar* are discarded — and so
  are their bytes in the progress counter, so a discarded attempt never inflates the
  percentage — and the file is fetched once more; a second mismatch fails the run, naming
  the file and both hashes. Etags that are not hashes (weak validators, odd mirrors) are
  counted as `unverifiable`, never as verified. The run ends with
  `verified N files · M corrected · K unverifiable`, naming the files it healed; when
  `M > 0` that line is a warning, not a footnote, because "there was corrupt data here" is
  not news to bury in dim grey.
  - Cost: one extra sequential read per file this run writes. `--verify=off` drops it
    (size + segment-bookkeeping gates only), for NFS/FUSE mounts. A hash is cancellable:
    Ctrl+C during one stops within a 1 MiB chunk, and a hash that never finished says
    nothing about the file — it is neither counted as verified nor thrown away.
  - `--verify=all` additionally hashes every file the "already complete by size" check
    would have trusted — the audit for content that hfd, aria2 or an older zen-hf put
    there. It costs one 1-byte identity probe (the expected hash is not on disk: the
    sidecar is deleted when a file is promoted) plus one full read per such file, so it is
    opt-in. **An audit never deletes what it is auditing.** A file it does not trust is
    marked for re-fetch and left exactly where it is; the replacement lands in the scratch
    file and is renamed over the old one only once its own hash agrees. That matters
    because the identity is an assumption: a mirror whose 40-hex `ETag` is a plain sha1 of
    the content (not a git blob sha1) makes *every* regular file look corrupt, and an audit
    that deleted first would have emptied the repository before failing to re-verify it.
- **Resume**: sparse `.part` file + `.part.json` sidecar tracking per-segment progress.
  Data is synced before the sidecar is written, so a crash can never claim unwritten bytes;
  an interrupt flushes the bookkeeping, so it costs ~0 re-downloaded bytes. A sidecar whose
  `.part` is gone, or whose `.part` is not the expected length, is discarded rather than
  trusted — and the free-space pre-check follows the same rule, so it can never be
  optimistic about bytes the engine is about to re-download. Completed files are size-checked
  and skipped; a copy whose length the listing disproves is moved to `<name>.corrupt` (said
  out loud, never deleted) and re-fetched, because the verified bytes arrive under their
  real name by rename.
- **Speed**: `-x` segment workers per file over a 32 MB-segment work queue, `-j` files in
  parallel, HTTP/1.1 only (HTTP/2 would defeat segmenting), one shared token-bucket limiter
  that every transferred byte is charged to.
- **Robustness**: exponential backoff keyed on *progress* (an attempt that wrote a byte
  resets the budget), `Retry-After`/rate-limit reset headers honoured via a global pause
  (announced once, shown in the progress line), 30 s network-idle watchdog that ignores
  throttling waits, a server that ignores `Range` is detected and the file is finished in
  one contiguous stream, `Content-Range` verified, truncated bodies retried.
- **Progress**: one in-place line (files, bytes, speed, ETA) from atomic counters, no disk
  scans. Bytes are counted exactly once: resumed bytes, this run's bytes and files that were
  already complete each have their own counter. Speed excludes resumed credits.
- **Console**: colour and the `\r`-erase sequences are emitted only when they are safe —
  no `--no-color`, no `NO_COLOR`, no `TERM=dumb`, a character-device stdout, and on Windows
  only after `ENABLE_VIRTUAL_TERMINAL_PROCESSING` actually succeeded on the console handle.
  Every request carries `User-Agent: zen-hf/<version>`. `ZENHF_DEBUG=1` prints one line per
  failed request plus the `curl` form of it — the `Authorization` header is never printed,
  and every query value that is not `filename`, `download`, `head` or `range` is masked, so
  the line is something to read rather than one to paste blindly. `--no-color` is honoured
  from the first line the program prints, including the help and an argument error.

## State directory

`.zen-hf/` (mode 700) inside the download dir holds `manifest.json` and `repo_metadata.json`
(both 0600: cached listings and metadata can name private files).
Files completed by the old bash hfd are reused (size check; `--verify=all` to prove them
out); in-progress aria2 `.aria2` downloads are not — they restart once under zen-hf.

**Scratch names.** An in-progress file is `<name>.part`, its bookkeeping `<name>.part.json`.
A repository is allowed to contain a file literally called `X.part` (a split archive is a
real thing), so the run decides once, from the listing, what its scratch suffixes are: if any
listed path is `<something>.part` or `<something>.part.json`, every file of that run uses
`<name>.zen.part` / `<name>.zen.part.json` instead. The choice is a function of the listing
alone, so a resumed run picks up the `.part` files the interrupted one left; a directory
containing both kinds of `X.part` is the one case where an interrupted download restarts.

## Exit codes

| code | meaning |
|-----:|---------|
| `0`  | everything listed is in place (including "already up to date", and `--dry-run`) |
| `1`  | an error: bad arguments, auth refused, revision mismatch, free space too small, a file that failed or mismatched twice |
| `130`| interrupted: Ctrl+C/SIGTERM, the first one or the second, during the listing or during a transfer. `.part` + sidecar are resumable, just re-run |

A second Ctrl+C stops waiting for the in-flight reads to unwind and leaves immediately — with
130 as well, because pressing it twice is still an interruption and not an error.

## Live test — hexgrad/Kokoro-82M (72 files, 363.32 MB), 2026-12-11

- **Bandwidth cap**: `-l 5M` measured 5001 / 5002 KB/s in consecutive 5-second windows
  (within 0.04% of the cap); a `-l 20M` run held 20.00–20.05 MB/s on every progress tick.
- **Abort + resume**: SIGINT at 33.2 MB (exit 130, `.part` + sidecar kept) → re-run
  resumed from the sidecar, progress continued 10% → 95%, finished exit 0.
- **Integrity**: sha256 of the aborted-and-resumed `kokoro-v1_0.pth` equals HF's
  `X-Linked-Etag` (`496dba11…`) exactly; all 72 file sizes match the API listing;
  re-run reports `Up to date`.
- **Speed display** excludes resumed credits, so a resume shows no fake throughput spike.

## Live test — WP4 verification, planning flags (`kokoro-v1_0.pth`, 327.21 MB), 2026-12-12

- **Pin**: `hexgrad/Kokoro-82M (main → f3ff357)`; every URL of the run was
  `/resolve/f3ff3571791e39611d31c381e3a41a3af07b4987/…`.
- **Verified download** (`-j 2 -x 4`): 327.21 MB in ~15 s, `verified 1 file ·
  0 skipped-unverifiable`, and the sha256 the tool compared is the sha256 on disk:
  `496dba118d1a58f5f3db2efc88dbdc216e0483fc89fe6e47ee1f2c53f18ad1e4`.
- **Interrupt + resume**: `-l 5M`, SIGINT at 53.34 MB (53,344,177 accounted bytes over 10
  segments, exit 130); the sidecar kept the raw quoted header
  `"496dba11…"`. The re-run credited the resume (first progress tick 22%, no throughput
  spike), finished in 7.8 s and printed `verified 1 file` — one hash for the whole file,
  not one per segment. Final sha256 identical to the above.
- **`--dry-run` after that**: `will download 0 · already done 1 file · 327.21MB`,
  exit 0, no request for content, nothing created.
- **`--dry-run` on the interrupted directory**: `resuming 1 file · 43.03MB/327.21MB`,
  `free space 22.66GB (needed 284.19MB)` — and the directory still held only the `.part`
  and its sidecar.
- **`--verify=all` audit**: on the completed file it cost 1.07 s vs 0.61 s for the default
  mode (one probe + one 327 MB read). Corrupting a single byte at offset 1,000,000 (same
  length, sha256 `9d1b4f9b…`) made it print
  `--verify=all: kokoro-v1_0.pth: checksum mismatch (want 496dba11…, got 9d1b4f9b…) —
  re-downloading`, and the file came back `496dba118d1a58f5…`.
- **`--force --dry-run`**: `--force would discard 1 file (327.21MB).` then
  `will download 1 file`, exit 0, file untouched on disk.
- **Debug echo**: `ZENHF_DEBUG=1` on an unknown revision printed
  `> GET https://huggingface.co/api/models/…/revision/nosuchbranch?blobs=true range=- -> HTTP 404`
  and `curl -X GET '…'`, with a token present in `$HF_TOKEN` and never printed.
  (Since WP6 the query values are masked by an allowlist, so that URL now reads
  `?blobs=<redacted>`.)

## Live test — WP6 audit, interrupt, empty file (`openai-community/gpt2 --include '*.json'`, 11 files, 5.31 MB), 2026-12-12

`zen-hf gpt2 --include '*.json' --local-dir /tmp/zenhf-wp6 --no-color -l 1M -j 2 -x 2`,
SIGINT 2.6 s into the transfer:

```
gpt2 (main → 607a30d)
Repository size: 5.63GB
Listed 11 files (5.31MB)
Downloading 11/11 files to /tmp/zenhf-wp6 @607a30d · Ctrl+C to stop, re-run to resume
Bandwidth limit: 1.00MB/s
[ 14%]  1/11 files |  745.60KB/   5.31MB |  745.60KB/s | ETA 00:06
Stopping download, please wait... (press Ctrl+C again to force stop)
verified 1 file · 0 corrected · 0 unverifiable
Interrupted. Re-run to resume.
exit code = 130
```

What it left behind is resumable bookkeeping, not hopeful padding — `vocab.json.part`
(1042301 bytes, of which the sidecar accounts for 778240) and
`onnx/tokenizer.json.part` (2107653, accounted 32768):

```
{"v":1,"commit":"607a30d783dfa663caf39e06633721c8d4cfcd7e","etag":"\"1f1d9aaca301414e7f6c9396df506798ff4eb9a6\"","size":1042301,"segs":[{"start":0,"end":1042300,"done":778240}]}
```

The re-run printed `Resuming 10/11 files … verified 10 files · 0 corrected · 0 unverifiable
· Done. 11 files, 5.31MB in /tmp/zenhf-wp6`, exit 0 — its first progress tick already read
1.10 MB of 5.31 MB, i.e. it started where the sidecar said, not at 0. `--verify=all` after
that printed `verified 11 files · 0 corrected · 0 unverifiable` / `Up to date. 11 files in
/tmp/zenhf-wp6 @607a30d`, and `--dry-run` reported `will download 0 files · 0B`,
`already done 11 files · 5.31MB`, exit 0.

The audit, on a real byte flipped 200 000 bytes into `vocab.json` (same length):

```
--verify=all: vocab.json: checksum mismatch (want 1f1d9aaca301414e7f6c9396df506798ff4eb9a6, got 8101d6f6849f3c5a514a4387b8aa0379a4f7f693) — re-downloading
Resuming 1/11 files to /tmp/zenhf-wp6 @607a30d · Ctrl+C to stop, re-run to resume
verified 11 files · 1 corrected · 0 unverifiable (healed: vocab.json)
Done. 11 files, 5.31MB in /tmp/zenhf-wp6
```

and `git hash-object vocab.json` afterwards is
`1f1d9aaca301414e7f6c9396df506798ff4eb9a6`, the identity the endpoint advertised — with the
bad copy still in place until that moment, never deleted to make room for it.

The redaction allowlist, live, with a token in the environment:

```
$ HF_TOKEN=hf_… ZENHF_DEBUG=1 zen-hf gpt2 --revision nosuchbranch --dry-run
> GET https://huggingface.co/api/models/gpt2/revision/nosuchbranch?blobs=%3Credacted%3E range=- -> HTTP 404
  curl -X GET 'https://huggingface.co/api/models/gpt2/revision/nosuchbranch?blobs=%3Credacted%3E'
```

The zero-length file (WP6/10), on a real one — `Qwen/Qwen3.8-27B-FP8` lists
`safetensors-md5sum.txt` with size 0. The Hub answers `HTTP/2 200`, `content-length: 0`,
`x-linked-size: 0` **both** with and without `Range: bytes=0-0`, so the real endpoint is
lenient and the `416` tolerance is the strict-mirror defence; zen-hf now never asks for the
impossible range at all:

```
Qwen/Qwen3.8-27B-FP8 (main → c3a462c)
Repository size: 30.89GB
Listed 1 files (0B)
Downloading 1/1 file to /tmp/zenhf-wp6-empty @c3a462c · Ctrl+C to stop, re-run to resume
verified 1 file · 0 corrected · 0 unverifiable
Done. 1 file, 0B in /tmp/zenhf-wp6-empty
```

with exit 0, a 0-byte file on disk, and `Up to date. 1 file` on the next run.

Final acceptance on the merged WP1-WP6 tree — one 327 MB LFS file, interrupted, resumed,
verified:

```
$ zen-hf hexgrad/Kokoro-82M --include kokoro-v1_0.pth --local-dir /tmp/zenhf-accept -l 5M -j 2 -x 3
Interrupted. Re-run to resume.                      # SIGINT at 6 s
# sidecar: done_total = 23,443,931 over 10 segments   # flushed by the interrupt, not by
#                                                        the 8 MiB periodic save
$ zen-hf hexgrad/Kokoro-82M --include kokoro-v1_0.pth --local-dir /tmp/zenhf-accept --dry-run
resuming        1 file · 23.44MB/327.21MB
$ zen-hf hexgrad/Kokoro-82M --include kokoro-v1_0.pth --local-dir /tmp/zenhf-accept -j 2 -x 4
verified 1 file · 0 corrected · 0 unverifiable        # 9.2 s from 23 MB, sha256 verified
$ sha256sum /tmp/zenhf-accept/kokoro-v1_0.pth
496dba118d1a58f5f3db2efc88dbdc216e0483fc89fe6e47ee1f2c53f18ad1e4   # == X-Linked-Etag
```

## Tests

```
go test -race ./...
```

Covers the rate limiter (accuracy, concurrency, cancellation, requests larger than the
bucket), rate/pattern parsing, segment computation, resume-credit speed accounting,
progress formatting, pagination, range verification, the retry budget and the sequential
fallback, the `.part`/sidecar pairing, revision pinning and metadata fingerprints, token
discovery, repo-path safety, the free-space policy, the verification vectors (the real
gpt2 `config.json` git blob sha1, sha256, quoted/`W/`/uppercase etags), the
mismatch-retry-once path and its progress rollback, `--dry-run`/`--force` against a fake
repo, the colour gate, the `User-Agent` and the debug echo, and the WP6 pass: an audit that
must not delete, a cancellable hash, resume-credit strictness, the empty file, the
scratch-name collision, the redaction allowlist, a flag in the repo-id position, and the
exit code of an interrupted run.
