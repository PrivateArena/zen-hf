package main

// Content verification (WP4, gap G4): prove that the bytes we wrote are the bytes the
// Hub says they are, for free — the identity we already fetch at resolve time *is* a
// content hash.
//
// Two identities exist, and which one a file carries is decided by the header value, not
// by a flag (verified live, see PLAN_GAP_FIXES.md invariant 9):
//
//   - a regular (non-LFS) blob answers `ETag: "<40 hex>"`, and that value is the git blob
//     sha1 of the file, i.e. sha1("blob <size>\x00" + content). `git hash-object` agrees.
//   - an LFS/Xet file answers `X-Linked-Etag: <64 hex>`, which is the plain sha256 of the
//     file (the live Kokoro run in README.md records 496dba11… for kokoro-v1_0.pth).
//
// Anything else (a weak validator, an opaque etag, no header at all) is *unverifiable*:
// it is counted as such and never reported as a success.
//
// What is stored is unchanged: the sidecar and fileInfo.etag keep the raw header value
// including the quotes, so sidecars written by earlier versions still resume. Only the
// classification here normalizes (strip quotes, strip a leading W/, lowercase).
//
// Cost: one extra sequential read of every file this run writes, after the last byte has
// been synced and before the file is promoted. `--verify=off` trades that read away for
// NFS/FUSE users who cannot afford it; `--verify=all` additionally reads every file the
// "already complete by size" fast path would otherwise trust, which is the audit for pulls
// made by hfd, aria2 or an older zen-hf.

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// Verification modes (--verify).
const (
	verifyOff = "off" // size / Σ Done gates only (no extra read)
	verifyNew = "new" // hash every file this run writes (default)
	verifyAll = "all" // + hash every file the size-match skip would trust
)

// verifyChunk is the streaming read size for hashing: big enough to be efficient, small
// enough that verifying a 700 GB file never costs 700 GB of RAM.
const verifyChunk = 1 << 20

// errChecksumMismatch is the sentinel a failed content check carries, so the caller can
// tell "wrong bytes" (re-fetch once) from "could not look at the bytes" (give up).
var errChecksumMismatch = errors.New("checksum mismatch")

// checksumError names both hashes. Its text keeps the shape the plan
// asks for ("checksum mismatch (want …, got …)"); callers add the file name.
type checksumError struct {
	want string
	got  string
}

func (e *checksumError) Error() string {
	return fmt.Sprintf("checksum mismatch (want %s, got %s)", e.want, e.got)
}

// Unwrap lets errors.Is(err, errChecksumMismatch) see the retryable class.
func (e *checksumError) Unwrap() error { return errChecksumMismatch }

// parseVerifyMode validates a --verify value. "" means "not given", which is the default
// (new): the whole point is that verification is on unless somebody opts out.
func parseVerifyMode(s string) (string, error) {
	switch v := strings.ToLower(strings.TrimSpace(s)); v {
	case "":
		return verifyNew, nil
	case verifyOff, verifyNew, verifyAll:
		return v, nil
	default:
		return "", fmt.Errorf("invalid --verify %q: use off, new or all", s)
	}
}

// expectedHash classifies a stored etag header value into the hash the finished file must
// match. It accepts the raw header form (`"10c6…"`, `W/"10c6…"`), because that is what
// sidecars on disk contain. 64 hex digits are a sha256 of the file, 40 are the git blob
// sha1; nothing else can be verified.
func expectedHash(etag string) (algo string, hexStr string, ok bool) {
	s := strings.TrimSpace(etag)
	// Peel the validator decorations in any order/nesting: W/ outside the quotes is the
	// RFC form, but a mirror that quotes the whole thing has been seen.
	for i := 0; i < 4; i++ {
		if rest, found := strings.CutPrefix(s, "W/"); found {
			s = strings.TrimSpace(rest)
			continue
		}
		if rest, found := strings.CutPrefix(s, "w/"); found {
			s = strings.TrimSpace(rest)
			continue
		}
		if len(s) >= 2 && strings.HasPrefix(s, `"`) && strings.HasSuffix(s, `"`) {
			s = strings.TrimSpace(s[1 : len(s)-1])
			continue
		}
		break
	}
	s = strings.ToLower(s)
	switch {
	case len(s) == 64 && isHex(s):
		return "sha256", s, true
	case len(s) == 40 && isHex(s):
		return "git", s, true
	}
	return "", "", false
}

// isHex reports whether s is a non-empty run of [0-9a-f]. expectedHash lowercases before
// calling it, so an uppercase letter can never reach here (WP6/12: the uppercase case this
// function used to carry was dead code).
func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c >= '0' && c <= '9':
		case c >= 'a' && c <= 'f':
		default:
			return false
		}
	}
	return s != ""
}

// hashFile streams a file through the named algorithm and returns the lowercase hex
// digest. For `git` the blob header `blob <size>\0` is fed in first, which is the whole
// difference between a git blob sha1 and a plain sha1; size < 0 means "whatever the file
// is", which the caller normally knows exactly (the resolved size).
//
// It takes a path, not an *os.File: the file is hashed after its writer is done with it,
// and streaming in 1 MiB chunks keeps the cost at one extra read of the file.
//
// ctx is checked once per chunk (WP6/2): hashing a 100 GB file is not something a user
// should have to wait out after pressing Ctrl+C. A cancelled hash returns the context
// error and *nothing* about the file has been decided — the caller must treat that as
// "unknown" (leave the file alone, do not count it as verified), never as a mismatch.
func hashFile(ctx context.Context, path, algo string, size int64) (string, error) {
	var h hash.Hash
	switch algo {
	case "sha256":
		h = sha256.New()
	case "git":
		h = sha1.New()
	default:
		return "", fmt.Errorf("unknown hash algorithm %q", algo)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if algo == "git" {
		if size < 0 {
			st, err := f.Stat()
			if err != nil {
				return "", err
			}
			size = st.Size()
		}
		if _, err := h.Write([]byte("blob " + strconv.FormatInt(size, 10) + "\x00")); err != nil {
			return "", err
		}
	}
	// Plain read/write loop with our own buffer: os.File is not an io.WriterTo, so this is
	// the same thing CopyBuffer would do, plus the cancellation check between chunks.
	buf := make([]byte, verifyChunk)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, rerr := f.Read(buf)
		if n > 0 {
			if _, werr := h.Write(buf[:n]); werr != nil {
				return "", werr
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return "", rerr
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// verifyStats is what the run has to show for its reads at the end. A file whose etag
// carried no usable hash is *never* counted as verified: it is reported separately, so
// "verified 0 files · 0 corrected · 12 unverifiable" cannot be mistaken for a clean audit.
type verifyStats struct {
	checked      atomic.Int64
	bytes        atomic.Int64
	unverifiable atomic.Int64
	mismatched   atomic.Int64
	corrected    atomic.Int64
}

// verifier is one run's verification policy plus its counters, shared by every worker and
// by the skip-path audit in download().
type verifier struct {
	mode string
	// partSuffix is this run's scratch suffix (WP6/11), so that the hash the engine takes
	// of `x.zen.part` and the audit's hash of `x` are booked under one key.
	partSuffix string
	stats      verifyStats
	// mu guards the two bookkeeping fields below; workers hash different files, so a
	// mismatch found by one and healed by another is a normal sequence.
	mu sync.Mutex
	// suspect holds the files a mismatch was seen in, keyed by their final name (the
	// ".part" suffix is trimmed, so the audit of `x` and the re-download of `x` land on
	// the same key). A file only counts as *corrected* once a later hash of the same name
	// agrees, which is what keeps "2 corrected" from being printed for a run that then
	// failed to heal them.
	suspect map[string]bool
	healed  []string
}

func newVerifier(mode string) *verifier {
	m, err := parseVerifyMode(mode)
	if err != nil {
		m = verifyNew // parseArgs is the gatekeeper; a programmatic caller gets the default
	}
	return &verifier{mode: m, partSuffix: suffixPart, suspect: map[string]bool{}}
}

// verifyKey is the identity a hash result is booked under: the name the file will have,
// whether it was hashed as this run's scratch file or after promotion.
func (v *verifier) verifyKey(path string) string { return strings.TrimSuffix(path, v.partSuffix) }

// noteMismatch remembers that this name was seen wrong.
func (v *verifier) noteMismatch(key string) {
	v.mu.Lock()
	if v.suspect == nil {
		v.suspect = map[string]bool{}
	}
	v.suspect[key] = true
	v.mu.Unlock()
}

// noteAgreed books a successful hash, and counts a *correction* when this name had
// mismatched earlier in the run (that is the "healed" event the summary must shout about).
func (v *verifier) noteAgreed(key string) {
	v.mu.Lock()
	if v.suspect[key] {
		delete(v.suspect, key)
		v.stats.corrected.Add(1)
		v.healed = append(v.healed, filepath.Base(key))
	}
	v.mu.Unlock()
}

// healedList names the files the run turned up wrong and then replaced, for the summary.
func (v *verifier) healedList() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return strings.Join(v.healed, ", ")
}

// enabled reports whether files this run writes are hashed at finalize.
func (v *verifier) enabled() bool { return v != nil && v.mode != verifyOff }

// auditsSkipped reports whether the "already complete by size" fast path is hashed too
// (--verify=all).
func (v *verifier) auditsSkipped() bool { return v != nil && v.mode == verifyAll }

// verify hashes one file on disk against the identity header it was fetched with.
//
// It returns nil when the mode says not to look, when the identity is not a hash (counted
// as unverifiable), or when the digests agree; and a *checksumError when they do not. Any
// other error is an I/O problem reading the file, which the caller must not mistake for
// either of those.
func (v *verifier) verify(ctx context.Context, path, etag string, size int64) error {
	if !v.enabled() {
		return nil
	}
	algo, want, ok := expectedHash(etag)
	if !ok {
		v.stats.unverifiable.Add(1)
		return nil
	}
	key := v.verifyKey(path)
	got, err := hashFile(ctx, path, algo, size)
	if err != nil {
		// Includes a cancelled hash (WP6/2): no verdict, no counter, the file untouched.
		return err
	}
	if !strings.EqualFold(got, want) {
		v.stats.mismatched.Add(1)
		v.noteMismatch(key)
		return &checksumError{want: want, got: got}
	}
	v.stats.checked.Add(1)
	v.noteAgreed(key)
	if size > 0 {
		v.stats.bytes.Add(size)
	}
	return nil
}

// summary is the closing line: what was actually proven, what was found wrong and fixed,
// and what could not be judged at all (WP6/8 — before this the corrected count was
// computed and then thrown away, so "healed 2 corrupt files" read exactly like "nothing
// wrong").
func (v *verifier) summary() string {
	if v == nil {
		return ""
	}
	checked, un := v.stats.checked.Load(), v.stats.unverifiable.Load()
	corrected := v.stats.corrected.Load()
	if checked == 0 && un == 0 && corrected == 0 {
		return ""
	}
	s := fmt.Sprintf("verified %d %s · %d corrected · %d unverifiable",
		checked, fileNoun(int(checked)), corrected, un)
	if names := v.healedList(); names != "" {
		s += " (healed: " + names + ")"
	}
	return s
}

// printSummary writes the summary line. A run that corrected something gets a warning-
// coloured line naming the healed paths, because "your repo had corrupt files" must not be
// a dim footnote (WP6/8). It is a no-op when there is nothing to say.
func (v *verifier) printSummary() {
	s := v.summary()
	if s == "" {
		return
	}
	colour := colorDim
	if v.stats.corrected.Load() > 0 {
		colour = colorYellow
	}
	fmt.Printf("%s%s%s\n", colour, s, colorNC)
}
