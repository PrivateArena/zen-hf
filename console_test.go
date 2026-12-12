package main

// Console discipline (WP4c): one gate for escapes, one User-Agent for every request, and a
// debug echo that can never carry the token.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestColorDecision(t *testing.T) {
	cases := []struct {
		name         string
		noColor      bool
		isCharDevice bool
		noColorEnv   string
		term         string
		vtOK         bool
		want         bool
	}{
		{"plain terminal", false, true, "", "xterm-256color", true, true},
		{"--no-color wins", true, true, "", "xterm", true, false},
		{"NO_COLOR set", false, true, "1", "xterm", true, false},
		{"NO_COLOR empty is not set", false, true, "", "xterm", true, true},
		{"NO_COLOR whitespace only is treated as unset", false, true, "  ", "xterm", true, true},
		{"TERM=dumb", false, true, "", "dumb", true, false},
		{"TERM=DUMB", false, true, "", "DUMB", true, false},
		{"no TERM is fine", false, true, "", "", true, true},
		{"piped stdout", false, false, "", "xterm", true, false},
		{"windows console without VT", false, true, "", "xterm", false, false},
		{"flag and env and pipe together", true, false, "1", "dumb", false, false},
	}
	for _, c := range cases {
		if got := colorDecision(c.noColor, c.isCharDevice, c.noColorEnv, c.term, c.vtOK); got != c.want {
			t.Errorf("%s: colorDecision = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestSetColorModeGatesEverySequence(t *testing.T) {
	was := colorsOn
	t.Cleanup(func() { setColorMode(was) }) // hand the process back as we found it

	setColorMode(true)
	if colorRed == "" || colorDim == "" || colorNC == "" {
		t.Error("colors on: the palette must carry the sequences")
	}
	if clearLine() != "\r\033[K" {
		t.Errorf("colors on: clearLine = %q", clearLine())
	}

	setColorMode(false)
	for name, v := range map[string]string{"colorRed": colorRed, "colorGreen": colorGreen,
		"colorYellow": colorYellow, "colorDim": colorDim, "colorBold": colorBold, "colorNC": colorNC} {
		if v != "" {
			t.Errorf("colors off: %s is %q, want the empty string", name, v)
		}
	}
	if strings.Contains(clearLine(), "\033") {
		t.Errorf("colors off: clearLine still escapes: %q", clearLine())
	}
	if clearLine() != "\r" {
		t.Errorf("colors off: clearLine = %q, want a bare carriage return", clearLine())
	}
}

func TestApplyColorPolicyReadsTheEnvironment(t *testing.T) {
	was := colorsOn
	t.Cleanup(func() { setColorMode(was) })

	t.Setenv("NO_COLOR", "1")
	if applyColorPolicy(false) {
		t.Error("NO_COLOR must switch the escapes off whatever the tty says")
	}
	if colorRed != "" {
		t.Error("the palette still carries colour after NO_COLOR")
	}

	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "dumb")
	if applyColorPolicy(false) {
		t.Error("TERM=dumb must switch the escapes off")
	}

	t.Setenv("TERM", "xterm")
	if applyColorPolicy(true) {
		t.Error("--no-color must switch the escapes off")
	}

	// A piped stdout is the case this whole gate exists for. Under `go test` the
	// standard output is a pipe, so the check is live here rather than hypothetical;
	// wherever it is not, the pure decision (TestColorDecision) covers the branch.
	if !stdoutIsCharDevice() {
		if applyColorPolicy(false) {
			t.Error("stdout is not a character device, so escapes must be off")
		}
	}
}

// The one header every request must carry, on every kind of request the tool makes.
func TestEveryRequestCarriesTheUserAgent(t *testing.T) {
	dir := testEnv(t)
	files := map[string][]byte{
		"config.json": testBody(600),
		"big.bin":     testBody(4000),
	}
	h := newRepoHub(t, files, map[string]bool{"big.bin": true})
	o := h.options(dir)
	o.verify = verifyOff // this test is about headers, not hashes
	var code int
	out := captureStdout(t, func() { code = download(o) })
	if code != 0 {
		t.Fatalf("download exited %d\n%s", code, out)
	}
	got := h.userAgents()
	if len(got) < 5 {
		t.Fatalf("only %d requests were seen; want metadata, tree, probe and body: %s", len(got), out)
	}
	for i, ua := range got {
		if ua != userAgent {
			t.Errorf("request %d carried User-Agent %q, want %q", i, ua, userAgent)
		}
	}
	if userAgent != "zen-hf/"+version {
		t.Errorf("userAgent = %q", userAgent)
	}
}

// ZENHF_DEBUG=1 must explain a failure without becoming a credential leak: the line and
// the curl echo carry the URL, the range and the status, and never the token.
func TestDebugEchoNamesTheFailureNotTheToken(t *testing.T) {
	const token = "hf_S3cr3tTokenValueMustNeverBePrinted"
	t.Setenv("ZENHF_DEBUG", "1")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	o := &options{repoID: "test/repo", revision: shaA, endpoint: srv.URL, token: token}
	d := newDownloader(o, newClient(o, t.TempDir()), t.TempDir(), 0, &manifest{TotalFiles: 1})
	out := captureStdout(t, func() {
		if _, err := d.resolve(context.Background(), manifestFile{Path: "a.json", Size: 100}); err == nil {
			t.Error("the server refused the request, so resolve should have failed")
		}
	})
	if !strings.Contains(out, "> GET ") {
		t.Fatalf("ZENHF_DEBUG printed no request line:\n%s", out)
	}
	if !strings.Contains(out, "HTTP 500") {
		t.Errorf("the failing status is not in the echo:\n%s", out)
	}
	if !strings.Contains(out, "range=bytes=0-0") {
		t.Errorf("the failed range is missing:\n%s", out)
	}
	if !strings.Contains(out, "curl -X GET -r '0-0' '"+srv.URL) {
		t.Errorf("no curl line was printed:\n%s", out)
	}
	if strings.Contains(out, token) {
		t.Errorf("the debug echo leaked the token:\n%s", out)
	}
	if strings.Contains(out, "Authorization") {
		t.Errorf("the debug echo mentions an Authorization header at all:\n%s", out)
	}

	// With the echo off, the same failure prints nothing extra.
	t.Setenv("ZENHF_DEBUG", "")
	out = captureStdout(t, func() {
		_, _ = d.resolve(context.Background(), manifestFile{Path: "a.json", Size: 100})
	})
	if strings.Contains(out, "> GET") {
		t.Errorf("the debug echo runs without ZENHF_DEBUG:\n%s", out)
	}
}

func TestDebugDisabledByDefault(t *testing.T) {
	t.Setenv("ZENHF_DEBUG", "")
	if debugEnabled() {
		t.Error("the echo must be off unless ZENHF_DEBUG asks for it")
	}
	t.Setenv("ZENHF_DEBUG", "0")
	if debugEnabled() {
		t.Error("ZENHF_DEBUG=0 means off")
	}
	t.Setenv("ZENHF_DEBUG", "1")
	if !debugEnabled() {
		t.Error("ZENHF_DEBUG=1 means on")
	}
}

func TestCurlCommandAndRedaction(t *testing.T) {
	got := curlCommand("GET", "https://huggingface.co/x/y", "bytes=1000-1999")
	wantHead := `curl -X GET -r '1000-1999' 'https://huggingface.co/x/y'`
	if got != wantHead {
		t.Errorf("curlCommand = %q, want %q", got, wantHead)
	}
	if q := curlCommand("GET", "https://x/y'z", ""); strings.Contains(q, "y'z") {
		t.Errorf("a quote in the URL is not shell-escaped: %q", q)
	}

	cases := []struct{ in, want string }{
		// The allowlist of WP6/9: only filename/download/head/range keep their values, so
		// nothing that is not known-harmless survives — including parameters no one has
		// thought of yet.
		{"https://huggingface.co/api/x?blobs=true", "https://huggingface.co/api/x?blobs=%3Credacted%3E"},
		{"https://cdn-lfs.hf.co/x?filename=a&token=SECRET&range=0",
			"https://cdn-lfs.hf.co/x?filename=a&range=0&token=%3Credacted%3E"},
		{"https://cdn-lfs.hf.co/x?X-Amz-Signature=SECRET&foo=1",
			"https://cdn-lfs.hf.co/x?X-Amz-Signature=%3Credacted%3E&foo=%3Credacted%3E"},
		{"not a url %%%%", "not a url %%%%"}, // unparsable: returned untouched, never mangled
	}
	for _, c := range cases {
		if got := redactSecrets(c.in); got != c.want {
			t.Errorf("redactSecrets(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// The watchdog/pause paths print through clearLine(); make sure nothing escapes the gate
// when colours are off, since those lines land on top of the progress line.
func TestPauseAndProgressHonourTheGate(t *testing.T) {
	was := colorsOn
	t.Cleanup(func() { setColorMode(was) })
	setColorMode(false)

	d := &downloader{}
	out := captureStdout(t, func() { d.pauseAll(120) })
	if strings.Contains(out, "\033") {
		t.Errorf("the pause announcement escaped with colours off: %q", out)
	}
	p := newProgress(1, 100)
	out = captureStdout(t, p.render)
	if strings.Contains(out, "\033") {
		t.Errorf("the progress line escaped with colours off: %q", out)
	}
	if !strings.Contains(out, "[  0%]") {
		t.Errorf("the progress line lost its content: %q", out)
	}
}
