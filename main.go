// Command zen-hf downloads models and datasets from Hugging Face with excellent resume
// and bandwidth limiting. Single static binary, standard library only.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

const version = "1.0.0"

const stateDirName = ".zen-hf"

// errHelpUnknownOption is returned for unrecognized flags; run() renders the help.
var errHelpUnknownOption = fmt.Errorf("help")

type options struct {
	repoID     string
	includes   []string
	excludes   []string
	username   string
	token      string
	threads    int // -x: segments per file
	concurrent int // -j: files in parallel
	limitRate  string
	dataset    bool
	localDir   string
	revision   string
	endpoint   string
	verify     string // --verify=off|new|all ("" means "not given", which is `new`)
	dryRun     bool
	force      bool
	noColor    bool
}

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	// Settle the escape-sequence question before the first print that could use one —
	// including the print that happens when the arguments are wrong, which never reaches
	// download() (WP6/5). `install`/`uninstall` are covered by the same scan: they print
	// straight away too. download() repeats the call with the parsed flag value, which is
	// idempotent.
	applyColorPolicy(noColorRequested(args))
	if len(args) == 0 {
		displayHelp()
		return 1
	}
	switch args[0] {
	case "-h", "--help":
		displayHelp()
		return 1
	case "-V", "--version":
		fmt.Printf("zen-hf %s\n", version)
		return 0
	case "install":
		return installSelf()
	case "uninstall":
		return uninstallSelf()
	}

	opts, err := parseArgs(args)
	if err != nil {
		if err == errHelpUnknownOption {
			displayHelp()
			return 1
		}
		fmt.Printf("%s[Error] %s%s\n", colorRed, err, colorNC)
		return 1
	}
	return download(opts)
}

// reportFailure prints a fatal error and hands back the exit code, with one distinction
// that matters to a user with their hand on Ctrl+C: if the run was cancelled, whatever
// failed afterwards failed *because of the interruption*, and the documented code for that
// is 130, not 1 (WP6/12 — the README maps 1 to "an error"). Without this, a Ctrl+C that
// landed during the metadata fetch or the tree walk reported a failure of the repository.
func reportFailure(ctx context.Context, err error) int {
	if ctx.Err() != nil {
		fmt.Printf("%sInterrupted. Re-run to resume.%s\n", colorYellow, colorNC)
		return interruptedExitCode
	}
	fmt.Printf("%s[Error] %v%s\n", colorRed, err, colorNC)
	return 1
}

// noColorRequested is the pre-parse scan for --no-color. It looks at the whole command
// line rather than the repo-id position, because the flag is legal anywhere and the point
// is to know the answer before anything is printed.
func noColorRequested(args []string) bool {
	for _, a := range args {
		if a == "--no-color" {
			return true
		}
	}
	return false
}

// inlineValueFlags are the flags that also accept `--flag=value`; the parser rewrites
// them into the flag/value pair everything else already uses, so `--verify=all` and
// `--verify all` mean the same thing.
var inlineValueFlags = map[string]bool{
	"--verify": true, "--local-dir": true, "--revision": true,
	"--hf_token": true, "--hf_username": true, "-l": true, "--limit-rate": true,
	"-x": true, "-j": true,
	// Pattern flags too: --exclude=*.safetensors is what users type after using
	// GNU tools, and a pattern may itself contain '=' ("data=v2/*.json"), so only
	// the FIRST '=' of a known flag name splits.
	"--include": true, "--exclude": true,
}

func expandInlineValues(args []string) []string {
	out := make([]string, 0, len(args))
	for _, a := range args {
		if name, val, has := strings.Cut(a, "="); has && inlineValueFlags[name] {
			out = append(out, name, val)
			continue
		}
		out = append(out, a)
	}
	return out
}

func parseArgs(args []string) (*options, error) {
	args = expandInlineValues(args)
	o := &options{threads: 4, concurrent: 5, revision: "main"}
	o.endpoint = strings.TrimRight(os.Getenv("HF_ENDPOINT"), "/")
	if o.endpoint == "" {
		o.endpoint = "https://huggingface.co"
	}
	if strings.HasPrefix(args[0], "-") {
		// A flag in the repo-id position is a mistake, not a repo name: `zen-hf --no-color
		// repo` used to fetch a repository literally called "--no-color" (WP6/6). The first
		// positional argument is the repo, whatever the caller also passed after it.
		return nil, errHelpUnknownOption
	}
	o.repoID = args[0]

	i := 1
	value := func(flag string) (string, error) {
		if i+1 >= len(args) {
			return "", fmt.Errorf("missing value for %s", flag)
		}
		i++
		return args[i], nil
	}
	for i < len(args) {
		a := args[i]
		switch a {
		case "--include", "--exclude":
			target := &o.includes
			if a == "--exclude" {
				target = &o.excludes
			}
			i++
			for i < len(args) && !strings.HasPrefix(args[i], "-") {
				*target = append(*target, args[i])
				i++
			}
		case "--hf_username":
			v, err := value(a)
			if err != nil {
				return nil, err
			}
			o.username = v
			i++
		case "--hf_token":
			v, err := value(a)
			if err != nil {
				return nil, err
			}
			o.token = v
			i++
		case "-x", "-j":
			v, err := value(a)
			if err != nil {
				return nil, err
			}
			name := "threads (-x)"
			if a == "-j" {
				name = "concurrent downloads (-j)"
			}
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > 10 {
				return nil, fmt.Errorf("%s must be 1-10", name)
			}
			if a == "-x" {
				o.threads = n
			} else {
				o.concurrent = n
			}
			i++
		case "-l", "--limit-rate":
			v, err := value(a)
			if err != nil {
				return nil, err
			}
			if _, err := parseRate(v); err != nil {
				return nil, err
			}
			o.limitRate = v
			i++
		case "--dataset":
			o.dataset = true
			i++
		case "--local-dir":
			v, err := value(a)
			if err != nil {
				return nil, err
			}
			o.localDir = v
			i++
		case "--revision":
			v, err := value(a)
			if err != nil {
				return nil, err
			}
			o.revision = v
			i++
		case "--verify":
			v, err := value(a)
			if err != nil {
				return nil, err
			}
			mode, err := parseVerifyMode(v)
			if err != nil {
				return nil, err
			}
			o.verify = mode
			i++
		case "--dry-run":
			o.dryRun = true
			i++
		case "--force":
			o.force = true
			i++
		case "--no-color":
			o.noColor = true
			i++
		default:
			return nil, errHelpUnknownOption
		}
	}
	return o, nil
}

// limitRateBytes resolves the bandwidth cap: CLI -l wins, then ZENHF_LIMIT_RATE,
// then the legacy HFD_LIMIT_RATE alias. 0 means unlimited.
func limitRateBytes(o *options) (int64, error) {
	raw := o.limitRate
	if raw == "" {
		raw = os.Getenv("ZENHF_LIMIT_RATE")
	}
	if raw == "" {
		raw = os.Getenv("HFD_LIMIT_RATE")
	}
	if raw == "" {
		return 0, nil
	}
	return parseRate(raw)
}

// parseRate converts a rate such as 6M, 6.5M, 800K, 1G or plain bytes/sec into
// integer bytes/sec (decimal units, matching the speed shown in the progress line).
func parseRate(s string) (int64, error) {
	mult := 1.0
	num := s
	if s != "" {
		switch u := strings.ToUpper(s[len(s)-1:]); u {
		case "K":
			mult, num = 1000, s[:len(s)-1]
		case "M":
			mult, num = 1e6, s[:len(s)-1]
		case "G":
			mult, num = 1e9, s[:len(s)-1]
		}
	}
	f, err := strconv.ParseFloat(num, 64)
	if err != nil || f < 0 {
		return 0, fmt.Errorf("invalid rate %q; use bytes/sec or a K/M/G suffix, e.g. 6M, 6.5M, 800K", s)
	}
	return int64(f * mult), nil
}

func download(o *options) int {
	// Settle the escape-sequence question before the first print that could use one:
	// --no-color, $NO_COLOR, TERM=dumb, a piped stdout and a Windows console without VT
	// mode all mean plain text from here on (WP4c).
	applyColorPolicy(o.noColor)

	// Resolve the token once, before any client is built, so flag/env/file all
	// feed the same code path (o.token). Only the source is ever printed.
	token, tokenSrc, terr := resolveToken(o.token)
	if terr != nil {
		fmt.Printf("%s[Error] %s%s\n", colorRed, terr, colorNC)
		return 1
	}
	o.token = token
	if token != "" {
		if tokenSrc == "--hf_token flag" {
			fmt.Printf("%swarning: a token on the command line is visible to other users via ps; prefer HF_TOKEN or a token file%s\n", colorDim, colorNC)
		} else {
			fmt.Printf("%sauth: token from %s%s\n", colorDim, tokenSrc, colorNC)
		}
	}

	limitBytes, err := limitRateBytes(o)
	if err != nil {
		fmt.Printf("%s[Error] %s%s\n", colorRed, err, colorNC)
		return 1
	}

	localDir := o.localDir
	if localDir == "" {
		localDir = o.repoID
		if i := strings.Index(localDir, "/"); i >= 0 {
			localDir = localDir[i+1:]
		}
	}
	stateDir := filepath.Join(localDir, stateDirName)
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		fmt.Printf("%s[Error] creating %s: %v%s\n", colorRed, localDir, err, colorNC)
		return 1
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		fmt.Printf("%s[Error] creating %s: %v%s\n", colorRed, stateDir, err, colorNC)
		return 1
	}
	os.Chmod(stateDir, 0o700) // best effort; the dir holds cached URLs that may carry the token

	ctx := signalContext()
	client := newClient(o, stateDir)

	// Metadata first: it carries the commit the whole run is pinned to (WP2a), and
	// the header line below shows that pin next to the name the user asked for.
	if err := client.ensureMetadata(ctx); err != nil {
		return reportFailure(ctx, err)
	}
	fmt.Printf("%s%s%s (%s)\n", colorBold, o.repoID, colorNC, revisionDisplay(o.revision, client.pinned()))

	treeSize, haveTreeSize := client.fetchTreeSize(ctx)
	if haveTreeSize {
		fmt.Printf("%sRepository size: %s%s\n", colorDim, human(treeSize), colorNC)
	}

	m, err := client.loadOrWalk(ctx)
	if err != nil {
		return reportFailure(ctx, err)
	}

	// Whole-revision total from treesize; the summed filtered size when include/exclude narrows it.
	sum := int64(0)
	for _, f := range m.Files {
		sum += f.Size
	}
	if !haveTreeSize || len(m.Includes) > 0 || len(m.Excludes) > 0 {
		m.TotalSize = sum
	} else {
		m.TotalSize = treeSize
	}
	m.TotalFiles = len(m.Files)
	if m.TotalFiles == 0 {
		fmt.Printf("%sRepository has no matching files.%s\n", colorGreen, colorNC)
		return 0
	}

	d := newDownloader(o, client, localDir, limitBytes, m)

	// --verify=all can read the whole repository before a single byte is transferred, so
	// say that is what the pause is, and where the cost comes from.
	if d.verifier.auditsSkipped() && !o.dryRun {
		fmt.Printf("%s--verify=all: hashing every file that looks complete (one identity probe and one read each)%s\n", colorDim, colorNC)
	}

	// Compare the listing with the disk once. The result carries every number the rest of
	// the run reports — the free-space pre-check, the progress credits, what --force
	// throws away and the whole --dry-run plan — so nothing walks the tree twice (WP4b).
	plan := d.planWork(ctx, m)
	if msg := plan.discardedText(o.dryRun); msg != "" {
		fmt.Printf("%s%s%s\n", colorDim, msg, colorNC)
	}

	// One free-space query for the whole run: the --dry-run plan and the pre-check below
	// both read the same answer (an unsupported platform says "unknown", which says
	// nothing).
	free, freeOK := freeBytes(localDir)

	if o.dryRun {
		d.printPlan(m, plan, limitBytes, free, freeOK)
		d.verifier.printSummary()
		return 0
	}

	if plan.pending() == 0 {
		// --verify=all may have just hashed every file on this path, so the audit's
		// verdict belongs here as much as it does after a download.
		d.verifier.printSummary()
		fmt.Printf("%sUp to date. %d %s in %s%s%s\n", colorGreen, m.TotalFiles, fileNoun(m.TotalFiles), localDir, pinSuffix(client.pinned()), colorNC)
		return 0
	}

	needed, neededBytes := plan.pending(), plan.neededBytes
	largestSize, largestPath := plan.largestSize, plan.largestPath

	// Free-space pre-check: refuse a run whose largest pending file cannot fit at all,
	// warn when the headroom is thin, say nothing when the capacity is unknown.
	if freeOK {
		msg, abort := freeSpacePolicy(free, neededBytes, largestSize, largestPath)
		if abort {
			fmt.Printf("%s[Error] %s%s\n", colorRed, msg, colorNC)
			return 1
		}
		if msg != "" {
			fmt.Printf("%s%s%s\n", colorDim, msg, colorNC)
		}
	}

	verb := "Downloading"
	if hasLocalData(localDir) {
		verb = "Resuming"
	}
	fmt.Printf("%s %d/%d %s to %s%s · Ctrl+C to stop, re-run to resume\n", verb, needed, m.TotalFiles, fileNoun(m.TotalFiles), localDir, pinSuffix(client.pinned()))
	if limitBytes > 0 {
		fmt.Printf("%sBandwidth limit: %s/s%s\n", colorDim, human(limitBytes), colorNC)
	}

	d.progress.start()
	err = d.runAll(ctx)
	d.progress.stopMonitor()

	// What the reads actually proved (WP4a). Printed whatever the run's outcome was, so a
	// failed run still says how much of it was verified. The counters are cumulative, so
	// this covers the --verify=all audit of files that were already on disk too.
	d.verifier.printSummary()

	// Cancellation (Ctrl+C) wins over any worker error: the run is resumable, not failed.
	if ctx.Err() != nil {
		fmt.Printf("\n%sInterrupted. Re-run to resume.%s\n", colorYellow, colorNC)
		return 130
	}
	if err != nil {
		fmt.Printf("%sDownload incomplete. Re-run to resume. %v%s\n", colorRed, err, colorNC)
		return 1
	}
	fmt.Printf("%sDone. %d %s, %s in %s%s\n", colorGreen, m.TotalFiles, fileNoun(m.TotalFiles), human(m.TotalSize), localDir, colorNC)
	return 0
}

// signalContext cancels ctx on the first SIGINT/SIGTERM and, on a second one, gives up
// waiting and leaves the process with the interruption exit code (130, not 1: WP6/12).
func signalContext() context.Context {
	sig := make(chan os.Signal, 2)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	return watchSignals(sig, os.Exit)
}

// interruptedExitCode is how an interrupted run leaves the process: the first Ctrl+C and
// the second one are both interruptions, so the force-stop path exits 130 too (WP6/12) —
// the README maps 1 to "error", and a user who pressed Ctrl+C twice did not hit an error.
const interruptedExitCode = 130

// watchSignals is signalContext's logic with the signal source and the exit call injected,
// so the second-signal path is testable without killing the process that runs the tests.
func watchSignals(sig <-chan os.Signal, exit func(int)) context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-sig
		cancel()
		fmt.Printf("\n%sStopping download, please wait... (press Ctrl+C again to force stop)%s\n", colorYellow, colorNC)
		<-sig
		exit(interruptedExitCode)
	}()
	return ctx
}

func fileNoun(n int) string {
	if n == 1 {
		return "file"
	}
	return "files"
}

// pinSuffix is the " @607a30d7" tag appended to status lines, so a user can tell
// which commit a resumed or completed run actually fetched.
func pinSuffix(commit string) string {
	if commit == "" {
		return ""
	}
	return " @" + shortSHA(commit)
}

// hasLocalData reports whether anything besides the state dir exists in localDir.
func hasLocalData(dir string) bool {
	found := false
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if d.Name() == stateDirName && p != dir {
				return filepath.SkipDir
			}
			return nil
		}
		found = true
		return filepath.SkipAll
	})
	return found
}

func installSelf() int {
	exe, err := os.Executable()
	if err != nil {
		fmt.Printf("%s[Error] %v%s\n", colorRed, err, colorNC)
		return 1
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	bindir := "/usr/local/bin"
	if !dirWritable(bindir) {
		home, err := os.UserHomeDir()
		if err != nil {
			fmt.Printf("%s[Error] %v%s\n", colorRed, err, colorNC)
			return 1
		}
		bindir = filepath.Join(home, ".local", "bin")
	}
	target := filepath.Join(bindir, "zen-hf")
	if err := copyFile(exe, target, 0o755); err != nil {
		fmt.Printf("%s[Error] installing to %s: %v%s\n", colorRed, target, err, colorNC)
		return 1
	}
	fmt.Printf("Installed zen-hf %s to %s\n", version, target)
	if !onPath(bindir) {
		fmt.Printf("Add to PATH: export PATH=\"%s:$PATH\"\n", bindir)
	}
	return 0
}

func uninstallSelf() int {
	candidates := []string{"/usr/local/bin/zen-hf"}
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates, filepath.Join(home, ".local", "bin", "zen-hf"))
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			if err := os.Remove(c); err != nil {
				fmt.Printf("%s[Error] removing %s: %v (on Windows, delete it manually)%s\n", colorRed, c, err, colorNC)
				return 1
			}
			fmt.Printf("Uninstalled %s\n", c)
			return 0
		}
	}
	fmt.Printf("zen-hf is not installed (looked in: %s)\n", strings.Join(candidates, ", "))
	return 1
}

func dirWritable(dir string) bool {
	t := filepath.Join(dir, fmt.Sprintf(".zen-hf-wtest-%d", os.Getpid()))
	f, err := os.OpenFile(t, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return false
	}
	f.Close()
	os.Remove(t)
	return true
}

func onPath(dir string) bool {
	for _, p := range strings.Split(os.Getenv("PATH"), string(os.PathListSeparator)) {
		if p == dir {
			return true
		}
	}
	return false
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

func displayHelp() {
	fmt.Printf(`Usage:
  zen-hf <REPO_ID> [--include include_pattern1 include_pattern2 ...] [--exclude exclude_pattern1 exclude_pattern2 ...] [--hf_username username] [--hf_token token] [-x threads] [-j jobs] [-l rate] [--dataset] [--local-dir path] [--revision rev] [--verify off|new|all] [--dry-run] [--force] [--no-color]

Description:
  Downloads a model or dataset from Hugging Face with resumable segmented
  downloads, bandwidth limiting and content verification. Single binary, no dependencies.

Arguments:
  REPO_ID         The Hugging Face repo ID (Required)
                  Format: 'org_name/repo_name' or legacy format (e.g., gpt2)
Options:
  include/exclude_pattern The patterns to match against file path.
                  '*' matches any characters; e.g., '--exclude *.safetensors',
                  '--include vae/*'.
  --include       (Optional) Patterns to include files for downloading (multiple allowed).
  --exclude       (Optional) Patterns to exclude files from downloading (multiple allowed).
  --hf_username   (Optional) Legacy hfd flag; parsed but ignored (HF authenticates
                  with the token alone).
  --hf_token      (Optional) Hugging Face token for authentication. When omitted,
                  the token is discovered from $HF_TOKEN, $HF_TOKEN_PATH, $HF_HOME/token,
                  or ~/.cache/huggingface/token.
  -x              (Optional) Number of download segments per file (default: 4).
  -j              (Optional) Number of concurrent file downloads (default: 5).
  -l, --limit-rate (Optional) Cap TOTAL download speed across all files/segments.
                  Accepts bytes/sec or a K/M/G suffix (decimal, 1M = 1,000,000 B/s),
                  decimals allowed, e.g. '6M', '6.5M', '800K'. Default: unlimited.
                  Can also be set via ZENHF_LIMIT_RATE (or legacy HFD_LIMIT_RATE).
  --dataset       (Optional) Flag to indicate downloading a dataset.
  --local-dir     (Optional) Directory path to store the downloaded data.
                  Defaults to the current directory with a subdirectory named 'repo_name'
                  if REPO_ID is composed of 'org_name/repo_name'.
  --revision      (Optional) Model/Dataset revision to download (default: main).
  --verify        (Optional) Content verification: off | new | all (default: new).
                    off   size + segment-bookkeeping gates only, no extra disk read.
                    new   hash every file this run writes, once, before it is renamed.
                    all   also hash every file the "already complete by size" check
                          would skip — the audit for content that hfd, aria2 or an
                          older zen-hf put there. It costs one 1-byte identity probe and
                          one full sequential read per such file, so it is opt-in.
                  The hash comes from the resolve headers: an LFS/Xet file carries its
                  sha256 in X-Linked-Etag, a regular file its git blob sha1 in ETag. A
                  mismatch is re-downloaded once; a second mismatch fails the run. An
                  audited file is never deleted to make the point: the fresh bytes land in
                  the scratch file and are renamed over it only once they verify, so an
                  audit whose expectations are wrong (a mirror that reports a plain sha1
                  where a git blob sha1 is expected) cannot empty your directory.
  --dry-run       (Optional) Print the plan (what would be downloaded, resumed, already
                  done, free space, where it lands) and exit 0. It makes no request for
                  file content and writes no data files, but it is not side-effect free:
                  like every run it creates the .zen-hf state directory and refreshes the
                  metadata and manifest caches there, which is what makes the next real
                  run cheap. Nothing is downloaded, renamed or deleted; --force reports
                  what it *would* discard. --verify=all cannot be applied in a dry run,
                  since the expected hash of a completed file only exists on the wire.
  --force         (Optional) Ignore the size-match skip: delete the listed files that
                  look complete, and their .part/sidecar bookkeeping, then re-download
                  from byte 0. Prints what it discards. Files the listing does not name
                  are never touched.
  --no-color      (Optional) Never emit ANSI escape sequences (equivalent to NO_COLOR).
                  Honoured from the first line the program prints, including the help and
                  an argument error.

Environment:
  HF_ENDPOINT       (Optional) Override the Hugging Face endpoint (default: https://huggingface.co).
  HF_TOKEN          (Optional) API token, if --hf_token was not given.
  HF_TOKEN_PATH     (Optional) File to read the token from (then $HF_HOME/token, then
                    ~/.cache/huggingface/token).
  HF_HOME           (Optional) Cache home; the token is looked for in <HF_HOME>/token.
  ZENHF_LIMIT_RATE  (Optional) Default for -l (legacy HFD_LIMIT_RATE also works).
  NO_COLOR          (Optional) Any non-empty value disables colors, as does TERM=dumb
                    or a stdout that is not a terminal.
  ZENHF_DEBUG       (Optional) Set to 1 to print one line per failed request plus the
                    curl form of it, with every credential stripped from the URL (never
                    the token, and never a signature you can paste and run blind).

Commands:
  install         Install zen-hf as a system binary (to /usr/local/bin, or ~/.local/bin if not writable).
  uninstall       Remove the installed binary.
  -V, --version   Print version.

Example:
  zen-hf gpt2
  zen-hf bigscience/bloom-560m --dry-run
  zen-hf meta-llama/Llama-2-7b --verify all
  zen-hf openai-community/gpt2 --force --include *.json
  zen-hf meta-llama/Llama-2-7b --hf_username myuser --hf_token mytoken -x 4
  zen-hf lavita/medical-qa-shared-task-v1-toy --dataset
  zen-hf bartowski/Phi-3.5-mini-instruct-exl2 --revision 5_0
  zen-hf Qwen/Qwen2.5-7B-Instruct -l 6M
`)
}
