package main

// Console discipline (WP4, gap G11): one gate for every escape sequence, one User-Agent
// for every request, and one debug echo for every failed request.
//
// Why a gate at all: this is a CLI people pipe into logs and run on legacy Windows
// consoles. Unconditional ANSI turns a log into escape spam and a Windows console into
// literal "[31m" garbage. The palette below is therefore *variables*, not constants: the
// single decision made here either fills them with the real sequences or empties them,
// and every Printf in the program keeps working unchanged. The `\r\033[K` the progress
// line and the "Listing files..." note emit go through clearLine() for the same reason.

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
)

// userAgent identifies the tool on the wire. HF support asks for it when a customer's
// egress needs tracing, and it costs one header (study file item 35).
const userAgent = "zen-hf/" + version

// The raw sequences, kept next to the variables they feed.
const (
	seqRed    = "\033[0;31m"
	seqGreen  = "\033[0;32m"
	seqYellow = "\033[1;33m"
	seqDim    = "\033[2m"
	seqBold   = "\033[1m"
	seqNC     = "\033[0m"
	seqClear  = "\r\033[K"
)

// The palette every print statement uses. setColorMode is the only writer, so a caller
// that wants plain text gets plain text everywhere — progress line, clears and all.
var (
	colorRed    = seqRed
	colorGreen  = seqGreen
	colorYellow = seqYellow
	colorDim    = seqDim
	colorBold   = seqBold
	colorNC     = seqNC
)

// colorsOn records the decision setColorMode applied, for the callers that need to know
// more than "the palette is empty" (the progress line, which must not fight a log file).
var colorsOn = true

func init() {
	// Decide as early as possible: the very first print (a parse error, say) happens
	// before download() has a flag value to consult. applyColorPolicy is idempotent and
	// is called again once --no-color is known.
	applyColorPolicy(false)
}

// applyColorPolicy resolves the escape-sequence question for the whole process and
// installs the answer: --no-color, $NO_COLOR, TERM=dumb, a stdout that is not a character
// device, and (on Windows) a console that refused ENABLE_VIRTUAL_TERMINAL_PROCESSING all
// mean plain text. It returns what it decided.
func applyColorPolicy(noColor bool) bool {
	on := colorDecision(noColor, stdoutIsCharDevice(), os.Getenv("NO_COLOR"), os.Getenv("TERM"), enableVirtualTerminal())
	setColorMode(on)
	return on
}

// colorDecision is the gate as a pure function, so every input has a table test.
// vtOK is the Windows VT result; on every other platform enableVirtualTerminal reports
// true because there is nothing to enable.
func colorDecision(noColor, isCharDevice bool, noColorEnv, term string, vtOK bool) bool {
	if noColor {
		return false
	}
	if strings.TrimSpace(noColorEnv) != "" {
		return false // no-color.org: any non-empty value means "please don't"
	}
	if strings.EqualFold(strings.TrimSpace(term), "dumb") {
		return false
	}
	if !isCharDevice {
		return false // a pipe, a file, a CI log: escape sequences would be noise
	}
	if !vtOK {
		return false // Windows console that would not switch VT processing on
	}
	return true
}

// setColorMode installs the palette. It is exported to nothing but the tests: production
// has exactly one caller, applyColorPolicy.
func setColorMode(on bool) {
	colorsOn = on
	colorRed, colorGreen, colorYellow, colorDim, colorBold, colorNC = seqRed, seqGreen, seqYellow, seqDim, seqBold, seqNC
	if !on {
		colorRed, colorGreen, colorYellow, colorDim, colorBold, colorNC = "", "", "", "", "", ""
	}
}

// clearLine is "put the cursor back at column 0 and make the rest of the line go away".
// Without colors the erase sequence is dropped, but a bare \r is kept: the progress line
// still overwrites itself in a terminal, and a stray CR in a log is what curl and friends
// already produce.
func clearLine() string {
	if colorsOn {
		return seqClear
	}
	return "\r"
}

// stdoutIsCharDevice is the tty probe. Note that /dev/null is a character device too: the
// test is "not a pipe, not a regular file", which is what the plan asks for, not a
// full isatty.
func stdoutIsCharDevice() bool {
	st, err := os.Stdout.Stat()
	if err != nil {
		return false
	}
	return st.Mode()&os.ModeCharDevice != 0
}

// setUserAgent stamps the one header every request must carry. Callers are few (client.get,
// resolve, and the two segment GETs), which beats a roundTripper that clones every request.
func setUserAgent(req *http.Request) {
	req.Header.Set("User-Agent", userAgent)
}

// debugEnabled reports whether ZENHF_DEBUG asked for the failed-request echo. Read per
// call: it is only consulted on the failure path, and reading it live makes the
// behaviour testable without re-running process start-up.
func debugEnabled() bool {
	v := strings.TrimSpace(os.Getenv("ZENHF_DEBUG"))
	return v != "" && v != "0" && v != "false"
}

// debugFailedRequest prints one failed request the way support wants to read it:
//
//	> GET <url> range=<…> -> <status>
//	curl -r '<range>' '<url>'
//
// The Authorization header is never printed, so the token cannot appear in it; every query
// value that is not a known-harmless parameter is redacted out of both lines (see
// redactSecrets), so what follows is the *shape* of the request with its credentials
// removed rather than something to paste and run blind. Printing happens only when
// ZENHF_DEBUG is on.
func debugFailedRequest(req *http.Request, status int, cause error) {
	if !debugEnabled() || req == nil {
		return
	}
	raw := redactSecrets(req.URL.String())
	rg := req.Header.Get("Range")
	shown := "-"
	if rg != "" {
		shown = rg
	}
	outcome := fmt.Sprintf("HTTP %d", status)
	if cause != nil {
		outcome = cause.Error()
	}
	fmt.Printf("%s%s> %s %s range=%s -> %s%s\n", clearLine(), colorDim, req.Method, raw, shown, outcome, colorNC)
	fmt.Printf("%s  %s%s\n", colorDim, curlCommand(req.Method, raw, rg), colorNC)
}

// curlCommand renders the curl form of one request. Only the method, the range and the
// (already redacted) URL are reproduced — never a header that could carry the repo token.
func curlCommand(method, rawurl, rng string) string {
	var b strings.Builder
	b.WriteString("curl -X ")
	b.WriteString(strings.ToUpper(method))
	if rng != "" {
		b.WriteString(" -r '")
		b.WriteString(shellQuote(strings.TrimPrefix(rng, "bytes=")))
		b.WriteString("'")
	}
	b.WriteString(" '")
	b.WriteString(shellQuote(rawurl))
	b.WriteString("'")
	return b.String()
}

// shellQuote makes a value safe inside single quotes for the copy-pasted curl line.
func shellQuote(s string) string {
	return strings.ReplaceAll(s, "'", `'\''`)
}

// plainQueryKeys are the query parameters that are shown as they are. They name the object
// and the byte window, which is all a reader needs to recognise the request; everything
// else is masked (WP6/9).
//
// An allowlist, not a blocklist, because the credential parameters are not a finite set:
// AWS SigV4 has `x-amz-signature`/`x-amz-credential`/`x-amz-security-token`, a Google
// signed URL has `Signature`/`GoogleAccessId`, other mirrors use `sig` or
// `x-goog-signature`, and a blocklist is always one new cloud behind. With the allowlist
// the signature of *any* scheme is masked by construction.
var plainQueryKeys = map[string]bool{"filename": true, "download": true, "head": true, "range": true}

// redactSecrets replaces the value of every query parameter that is not in plainQueryKeys
// with "<redacted>", leaving the parameter names and the path alone (so the line still
// says which request failed). A signed URL is a bearer token for the object, and this text
// ends up in terminals, logs and bug reports.
func redactSecrets(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.RawQuery == "" {
		return raw
	}
	q := u.Query()
	changed := false
	for k, vals := range q {
		if plainQueryKeys[strings.ToLower(k)] {
			continue // allowlisted: the value is a file name or a byte window, not a secret
		}
		for i := range vals {
			if vals[i] != "" {
				vals[i] = "<redacted>"
				changed = true
			}
		}
	}
	if !changed {
		return raw
	}
	u.RawQuery = q.Encode()
	return u.String()
}
