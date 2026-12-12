package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// clearTokenEnv isolates resolveToken from the developer's/CI environment:
// every token source is blanked and the home directories point at an empty
// temp dir, so only what a test sets can be discovered.
func clearTokenEnv(t *testing.T) {
	t.Helper()
	t.Setenv("HF_TOKEN", "")
	t.Setenv("HF_TOKEN_PATH", "")
	t.Setenv("HF_HOME", "")
	empty := t.TempDir()
	t.Setenv("HOME", empty)        // unix home for ~/.cache/huggingface/token
	t.Setenv("USERPROFILE", empty) // windows home
}

func writeTokenFile(t *testing.T, dir, contents string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "token")
	if err := os.WriteFile(p, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestResolveTokenFlagWins(t *testing.T) {
	clearTokenEnv(t)
	t.Setenv("HF_TOKEN", "envtok")
	// A flag beats every environment source.
	if tok, src, _ := resolveToken("flagtok"); tok != "flagtok" || src != "--hf_token flag" {
		t.Errorf("flag should win: got (%q, %q)", tok, src)
	}
	// The token is trimmed like any other source.
	if tok, src, _ := resolveToken("  flagtok \n"); tok != "flagtok" || src != "--hf_token flag" {
		t.Errorf("flag not trimmed: got (%q, %q)", tok, src)
	}
	// A blank flag falls through to the environment.
	if tok, src, _ := resolveToken("   "); tok != "envtok" || src != "$HF_TOKEN" {
		t.Errorf("blank flag should fall through: got (%q, %q)", tok, src)
	}
}

func TestResolveTokenPrecedence(t *testing.T) {
	clearTokenEnv(t)
	pathFile := writeTokenFile(t, t.TempDir(), "tok-path\n") // HF_TOKEN_PATH points at a file of any name
	if err := os.Rename(pathFile, filepath.Join(filepath.Dir(pathFile), "my_token")); err != nil {
		t.Fatal(err)
	}
	pathFile = filepath.Join(filepath.Dir(pathFile), "my_token")

	home := t.TempDir()
	t.Setenv("HOME", home)
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", home)
	}
	writeTokenFile(t, filepath.Join(home, ".cache", "huggingface"), "tok-cache\n")

	hfHome := t.TempDir()
	writeTokenFile(t, hfHome, "tok-hfhome\n")

	for _, step := range []struct {
		name    string
		flag    string
		wantTok string
		wantSrc string
		setup   func()
	}{
		{"flag", "tok-flag", "tok-flag", "--hf_token flag", func() {}},
		{"HF_TOKEN", "", "tok-env", "$HF_TOKEN", func() { t.Setenv("HF_TOKEN", " tok-env \n") }},
		{"HF_TOKEN_PATH", "", "tok-path", "$HF_TOKEN_PATH", func() { t.Setenv("HF_TOKEN", ""); t.Setenv("HF_TOKEN_PATH", pathFile) }},
		{"HF_HOME", "", "tok-hfhome", "$HF_HOME/token", func() { t.Setenv("HF_TOKEN_PATH", ""); t.Setenv("HF_HOME", hfHome) }},
		{"cache", "", "tok-cache", "~/.cache/huggingface/token", func() { t.Setenv("HF_HOME", "") }},
		{"none", "", "", "", func() {
			empty := t.TempDir()
			t.Setenv("HOME", empty)
			t.Setenv("USERPROFILE", empty)
		}},
	} {
		step.setup()
		tok, src, _ := resolveToken(step.flag)
		if tok != step.wantTok || src != step.wantSrc {
			t.Errorf("%s: resolveToken(%q) = (%q, %q); want (%q, %q)",
				step.name, step.flag, tok, src, step.wantTok, step.wantSrc)
		}
	}
}

func TestResolveTokenFileTrimmed(t *testing.T) {
	clearTokenEnv(t)
	p := writeTokenFile(t, t.TempDir(), "\t spaced-token \r\n")
	t.Setenv("HF_TOKEN_PATH", p)
	if tok, src, _ := resolveToken(""); tok != "spaced-token" || src != "$HF_TOKEN_PATH" {
		t.Errorf("file token not trimmed: got (%q, %q)", tok, src)
	}
}

func TestResolveTokenMissingFileTolerated(t *testing.T) {
	clearTokenEnv(t)
	// Missing HF_TOKEN_PATH file: no error, no token, silent fall-through.
	t.Setenv("HF_TOKEN_PATH", filepath.Join(t.TempDir(), "does-not-exist"))
	if tok, src, _ := resolveToken(""); tok != "" || src != "" {
		t.Errorf("missing file must yield no token: got (%q, %q)", tok, src)
	}
	// A missing file does not mask a later source either.
	home := t.TempDir()
	t.Setenv("HOME", home)
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", home)
	}
	writeTokenFile(t, filepath.Join(home, ".cache", "huggingface"), "tok-cache\n")
	if tok, src, _ := resolveToken(""); tok != "tok-cache" || src != "~/.cache/huggingface/token" {
		t.Errorf("missing HF_TOKEN_PATH should fall through to cache: got (%q, %q)", tok, src)
	}
	// An empty (or whitespace-only) token file counts as no token.
	os.WriteFile(filepath.Join(home, ".cache", "huggingface", "token"), []byte("  \n"), 0o600)
	if tok, src, _ := resolveToken(""); tok != "" || src != "" {
		t.Errorf("whitespace-only token file must yield no token: got (%q, %q)", tok, src)
	}
}

// Finding 9: a token file that holds more than the token used to yield a value with an
// inner newline, which Go refuses to put in a header — every request then failed with an
// opaque "invalid header field value". The first non-empty line is the token; the rest is
// whatever the user (or `hf auth login` on a different version) wrote around it.
func TestResolveTokenUsesFirstNonEmptyLine(t *testing.T) {
	clearTokenEnv(t)
	p := writeTokenFile(t, t.TempDir(), "\n\n   api_1234567890abcdef\n\nand a stray line that must not join the token\n")
	t.Setenv("HF_TOKEN_PATH", p)
	tok, src, err := resolveToken("")
	if err != nil {
		t.Fatalf("a commented token file must work, got %v", err)
	}
	if tok != "api_1234567890abcdef" || src != "$HF_TOKEN_PATH" {
		t.Errorf("resolveToken = (%q, %q), want the first non-empty line", tok, src)
	}
}

// The other half of finding 9: a value that really cannot be a header must be an error
// that names where it came from, not a silent 401 on every request.
func TestResolveTokenRejectsUnusableValues(t *testing.T) {
	clearTokenEnv(t)
	cases := []struct {
		name     string
		contents string
		wantWhy  string
	}{
		{"inner tab", "api_\tone\n", "control character"},
		{"inner control byte", "api_\x01token\n", "control character"},
		{"UTF-8 BOM from a Windows editor", "\ufeffapi_token\n", "non-ASCII"},
		{"pasted smart quote", "api_token\u2019\n", "non-ASCII"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			clearTokenEnv(t)
			p := writeTokenFile(t, t.TempDir(), c.contents)
			t.Setenv("HF_TOKEN_PATH", p)
			tok, src, err := resolveToken("")
			if err == nil {
				t.Fatalf("resolveToken accepted %q (got %q from %q)", c.contents, tok, src)
			}
			if !strings.Contains(err.Error(), c.wantWhy) {
				t.Errorf("error = %v, want it to mention %q", err, c.wantWhy)
			}
			if !strings.Contains(err.Error(), p) {
				t.Errorf("error = %v, want it to name the source path %q", err, p)
			}
			if strings.Contains(err.Error(), "api_") {
				t.Errorf("the error leaked the token value: %v", err)
			}
		})
	}
	// The same rule applies to a token on argv and in the environment.
	clearTokenEnv(t)
	if _, _, err := resolveToken("api\ttoken"); err == nil {
		t.Error("a tabbed --hf_token must be refused")
	} else if !strings.Contains(err.Error(), "--hf_token flag") {
		t.Errorf("error = %v, want it to name the flag", err)
	}
	t.Setenv("HF_TOKEN", "api\nsecond line")
	if tok, src, err := resolveToken(""); err != nil || tok != "api" || src != "$HF_TOKEN" {
		t.Errorf("an env token with a trailing line = (%q, %q, %v), want (api, $HF_TOKEN, nil)", tok, src, err)
	}
}
