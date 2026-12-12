package main

// The work plan (WP4b, gap G9): the single pass that compares the file listing with what
// is on disk. Everything downstream reads its numbers — the free-space pre-check, the
// progress credits, what --force throws away, and the --dry-run print-out — so the tree is
// never walked twice and the plan cannot disagree with the run.
//
// --dry-run is deliberately planned *before* the first byte is written and without one
// content request: for a 700 GB pull the point is to see the shape of the job (and the
// path it will take) before committing to it. That is also why --verify=all's audit is
// skipped in a dry run: the expected hash of an already-complete file only exists on the
// wire (the sidecar is deleted when a file is promoted), and fetching it would be a GET.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
)

// dryRunListingCap is how many pending paths --dry-run names before collapsing the tail.
const dryRunListingCap = 50

// planFile is one file that still has work to do.
type planFile struct {
	path      string
	size      int64
	remaining int64 // bytes still to transfer (size - credit)
	credit    int64 // bytes already on disk in a resumable .part
	// refetch says the file is on disk with the *listed length* and --verify=all still
	// refused to trust it. The bytes are left exactly where they are (WP6/1); the flag is
	// what stops the engine's "size matches, nothing to do" fast path from calling it done.
	refetch bool
}

// workPlan is the outcome of comparing the listing with the disk.
type workPlan struct {
	files       []planFile // pending files, in manifest order
	doneFiles   int
	doneBytes   int64
	resumeFiles int
	resumeBytes int64 // bytes already on disk for the resuming files
	resumeTotal int64 // their full size
	neededBytes int64 // what still has to be transferred
	largestSize int64 // biggest single remaining piece, for the free-space verdict
	largestPath string

	// What --force gave up. Counted whether or not --dry-run stopped the deletion.
	discardedFiles     int
	discardedBytes     int64
	discardedParts     int
	discardedPartBytes int64
}

// add records one pending file and keeps the derived numbers in step.
func (p *workPlan) add(f planFile) {
	p.files = append(p.files, f)
	p.neededBytes += f.remaining
	if f.remaining > p.largestSize {
		p.largestSize, p.largestPath = f.remaining, f.path
	}
	if f.credit > 0 {
		p.resumeFiles++
		p.resumeBytes += f.credit
		p.resumeTotal += f.size
	}
}

// pending is how many files still need work.
func (p *workPlan) pending() int { return len(p.files) }

// freshFiles is the "will download" count: pending files with nothing on disk yet.
func (p *workPlan) freshFiles() int {
	n := 0
	for _, f := range p.files {
		if f.credit == 0 {
			n++
		}
	}
	return n
}

// freshBytes is the size of those files.
func (p *workPlan) freshBytes() int64 {
	var b int64
	for _, f := range p.files {
		if f.credit == 0 {
			b += f.size
		}
	}
	return b
}

// discardedText names what --force removed, so the flag is never a surprise. Under
// --dry-run it reports what *would* go, because nothing is deleted in a plan.
func (p *workPlan) discardedText(dryRun bool) string {
	if p.discardedFiles == 0 && p.discardedParts == 0 {
		return ""
	}
	verb := "discarding"
	if dryRun {
		verb = "would discard"
	}
	out := fmt.Sprintf("--force %s %d %s (%s)", verb, p.discardedFiles, fileNoun(p.discardedFiles), human(p.discardedBytes))
	if p.discardedParts > 0 {
		out += fmt.Sprintf(" and %d partial %s (%s already on disk)",
			p.discardedParts, fileNoun(p.discardedParts), human(p.discardedPartBytes))
	}
	return out + "."
}

// planWork walks the listing once: what is done, what is resumable, what is missing.
//
// The three ways a file stops being "already done" are the three flags this package
// grew: --force throws away a size-matched file (and any .part with its sidecar),
// --verify=all hashes it before trusting it, and --dry-run only ever *reports*: with it
// on, nothing is deleted and nothing is created beyond the state directory the run has
// always made.
func (d *downloader) planWork(ctx context.Context, m *manifest) workPlan {
	var p workPlan
	for _, f := range m.Files {
		fp, err := d.finalPath(f.Path)
		if err != nil {
			// Unsafe path (filtered earlier; defensive): keep it pending so downloadFile
			// surfaces it as a per-file error and never writes it.
			p.add(planFile{path: f.Path, size: f.Size, remaining: f.Size})
			continue
		}
		complete := false
		if st, err := os.Stat(fp); err == nil && st.Size() == f.Size {
			complete = true
		}
		refetch := false

		if complete && d.opts.force {
			// A size match says nothing about content (WP5/7). --force is the escape
			// hatch for "I suspect this file", so the object goes away and the file is
			// re-fetched from 0 — but only files the listing names are ever touched.
			p.discardedFiles++
			p.discardedBytes += f.Size
			complete = false
			if !d.opts.dryRun {
				if err := os.Remove(fp); err != nil && !errors.Is(err, fs.ErrNotExist) {
					// WP6/7: the plan is about to announce this file as discarded, so a name
					// that will not go away (read-only directory, Windows file held open) is
					// recorded as *this file's* failure — downloadFile returns it, and the run
					// says which file it could not discard instead of dying at os.Rename after
					// transferring the whole replacement.
					d.forceErrors[f.Path] = fmt.Errorf("--force could not discard %s: %w", f.Path, err)
				}
			}
		} else if complete && d.verifier.auditsSkipped() && !d.opts.dryRun {
			if !d.auditComplete(ctx, f, fp) {
				// The audit refused to trust the bytes. They stay on disk (WP6/1): a mirror
				// whose 40-hex `ETag` is a plain content sha1 instead of a git blob sha1 makes
				// *every* regular file look corrupt, and an audit that deleted what it could
				// not confirm would then empty the repository and still exit 1, because the
				// re-download cannot match that header either. Refetching into the .part and
				// letting finalize's os.Rename swap it in is atomic: the old bytes live until
				// verified bytes exist, and a failing run leaves the user's files where they
				// were. The engine only needs to know the size match is not a verdict.
				complete, refetch = false, true
			}
		}

		if complete {
			d.progress.creditFile(f.Size) // complete before this run: progress, not speed
			p.doneFiles++
			p.doneBytes += f.Size
			continue
		}
		// A refetch file keeps going here: it is pending work like any other, and its
		// planFile.refetch flag is what stops downloadFile calling the size match done.

		// Bytes a previous run already left in the .part (WP5/6): they keep the
		// free-space pre-check honest, and --force throws them away instead.
		credit := d.resumeCreditFor(fp, f.Size)
		if d.opts.force {
			if _, err := os.Stat(d.partPath(fp)); err == nil {
				p.discardedParts++
				p.discardedPartBytes += credit
			}
			if !d.opts.dryRun {
				os.Remove(d.partPath(fp))
				os.Remove(d.sidePath(fp))
				os.Remove(d.sidePath(fp) + ".tmp")
			}
			credit = 0 // a forced file restarts at 0, in the plan and on the disk
		}
		remaining := f.Size - credit
		if remaining < 0 {
			remaining = 0
		}
		p.add(planFile{path: f.Path, size: f.Size, remaining: remaining, credit: credit, refetch: refetch})
	}
	// Hand the audit's verdict to the engine: a file the size check calls complete and the
	// audit refuses to trust is *pending work* (WP6/1). The plan entry carries the decision;
	// this is where the workers learn about it, before any of them starts.
	for _, f := range p.files {
		if f.refetch {
			d.refetches[f.path] = true
		}
	}
	return p
}

// auditComplete is --verify=all looking at one file the size check would have skipped:
// the `hf cache verify` equivalent, and the audit for content that hfd, aria2 or an
// older zen-hf put there.
//
// The expected hash is not on disk — the sidecar that carried the identity is deleted when
// a file is promoted — so the identity comes from the same 1-byte probe a download makes.
// One small request plus one sequential read per audited file is the cost of the audit,
// which is why --verify=all is opt-in and never the default.
//
// It returns whether the file may stay exactly as it is. Anything the audit cannot judge
// (no identity, unreadable file, interrupted run, cancelled hash) keeps the file: refusing
// to delete on doubt is the difference between an audit and a data-loss button — and even
// a *confirmed* mismatch keeps it, because the replacement is what deserves to be renamed
// into place (WP6/1).
func (d *downloader) auditComplete(ctx context.Context, f manifestFile, fp string) bool {
	if ctx.Err() != nil {
		return true // interrupted during the audit; the run is ending, leave the disk alone
	}
	info, err := d.resolve(ctx, f)
	if err != nil {
		fmt.Printf("%s%s--verify=all: could not check %s (%v); leaving it in place%s\n",
			clearLine(), colorDim, f.Path, err, colorNC)
		return true
	}
	if info.size != f.Size {
		// The listing was stale, so the length we just matched is not the length the
		// repo has. Heal the totals (WP5/12) and let the download path deal with it.
		if delta := d.client.patchSize(f.Path, info.size); delta != 0 {
			d.progress.adjustTotal(delta)
		}
		return false
	}
	err = d.verifier.verify(ctx, fp, info.etag, info.size)
	var ce *checksumError
	switch {
	case errors.As(err, &ce):
		// Not deleted: the re-download writes a fresh .part and finalize renames it over
		// this name once its own hash agrees, so the bad copy is never the only copy.
		fmt.Printf("%s%s--verify=all: %s: checksum mismatch (want %s, got %s) — re-downloading%s\n",
			clearLine(), colorRed, f.Path, ce.want, ce.got, colorNC)
		return false
	case err != nil:
		fmt.Printf("%s%s--verify=all: could not hash %s (%v); leaving it in place%s\n",
			clearLine(), colorDim, f.Path, err, colorNC)
		return true
	}
	return true
}

// printPlan is --dry-run's answer: the shape of the job, the numbers behind it, and where
// the bytes would land. It performs no request and writes nothing.
func (d *downloader) printPlan(m *manifest, p workPlan, limitBytes, free int64, freeOK bool) {
	pin := d.client.pinned()
	head := d.opts.repoID
	if pin != "" {
		head += "@" + shortSHA(pin)
	}
	fmt.Printf("%s  (revision %s)\n", head, d.opts.revision)

	fresh := p.freshFiles()
	fmt.Printf("%-14s%3d %s · %s\n", "will download", fresh, fileNoun(fresh), human(p.freshBytes()))
	fmt.Printf("%-14s%3d %s · %s\n", "already done", p.doneFiles, fileNoun(p.doneFiles), human(p.doneBytes))
	fmt.Printf("%-14s%3d %s · %s/%s\n", "resuming", p.resumeFiles, fileNoun(p.resumeFiles),
		human(p.resumeBytes), human(p.resumeTotal))
	fmt.Printf("%-14s%3d %s · %s  ->  %s\n", "total", m.TotalFiles, fileNoun(m.TotalFiles), human(m.TotalSize), d.localDir)

	capText := "none"
	if limitBytes > 0 {
		capText = human(limitBytes) + "/s"
	}
	fmt.Printf("%-14s %s · -j %d x -x %d · segments %s\n", "bandwidth cap", capText,
		d.opts.concurrent, d.opts.threads, human(segSize))

	needed := "nothing"
	if p.neededBytes > 0 {
		needed = human(p.neededBytes)
	}
	if freeOK {
		fmt.Printf("%-14s %s (needed %s)\n", "free space", human(free), needed)
	} else {
		fmt.Printf("%-14s unknown (needed %s)\n", "free space", needed)
	}

	// The same verdict the real run would act on, reported instead of enforced.
	if freeOK {
		if msg, abort := freeSpacePolicy(free, p.neededBytes, p.largestSize, p.largestPath); msg != "" {
			tag := "warning"
			if abort {
				tag = "this run would stop here"
			}
			fmt.Printf("%sfree space %s: %s%s\n", colorDim, tag, msg, colorNC)
		}
	}
	if d.verifier.auditsSkipped() {
		fmt.Printf("%s(--verify=all audit skipped: a dry run makes no requests, and the expected hash of a completed file only exists on the wire)%s\n",
			colorDim, colorNC)
	}

	for i, f := range p.files {
		if i == dryRunListingCap {
			fmt.Printf("  … and %d more\n", len(p.files)-dryRunListingCap)
			break
		}
		if f.credit > 0 {
			fmt.Printf("  %10s  %s (resuming from %s)\n", human(f.remaining), f.path, human(f.credit))
			continue
		}
		fmt.Printf("  %10s  %s\n", human(f.remaining), f.path)
	}
	if len(p.files) == 0 {
		fmt.Printf("  nothing to do: every listed file is already in %s\n", d.localDir)
	}
}
