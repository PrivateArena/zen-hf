package main

// Token discovery for authentication. Mirrors huggingface_hub's resolution
// order (constants.py:264-272) so a user who ran `hf auth login` works here
// with zero flags, and CI does not have to put the token on argv.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// resolveToken returns the API token, a human-readable description of where it came
// from, and an error when a candidate exists but cannot be used. Precedence:
//
//	--hf_token flag → $HF_TOKEN → $HF_TOKEN_PATH (file) → $HF_HOME/token → ~/.cache/huggingface/token
//
// Missing or unreadable candidates are tolerated silently: the result is the first
// non-empty token found, or ("", "", nil) when none exists. A candidate that *is* found
// but is unusable (an embedded control character, non-ASCII bytes) is a hard error naming
// the source, because every request would otherwise fail opaquely (WP5/9). The token
// value itself must never be printed; only the source string is safe to show.
func resolveToken(flagValue string) (token, source string, err error) {
	if t := firstLine(flagValue); t != "" {
		if err := checkToken(t, "--hf_token flag"); err != nil {
			return "", "", err
		}
		return t, "--hf_token flag", nil
	}
	if t := firstLine(os.Getenv("HF_TOKEN")); t != "" {
		if err := checkToken(t, "$HF_TOKEN"); err != nil {
			return "", "", err
		}
		return t, "$HF_TOKEN", nil
	}
	if p := strings.TrimSpace(os.Getenv("HF_TOKEN_PATH")); p != "" {
		t, err := readTokenFile(p)
		if err != nil {
			return "", "", err
		}
		if t != "" {
			return t, "$HF_TOKEN_PATH", nil
		}
	}
	if h := strings.TrimSpace(os.Getenv("HF_HOME")); h != "" {
		t, err := readTokenFile(filepath.Join(h, "token"))
		if err != nil {
			return "", "", err
		}
		if t != "" {
			return t, "$HF_HOME/token", nil
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		t, rerr := readTokenFile(filepath.Join(home, ".cache", "huggingface", "token"))
		if rerr != nil {
			return "", "", rerr
		}
		if t != "" {
			return t, "~/.cache/huggingface/token", nil
		}
	}
	return "", "", nil
}

// readTokenFile returns the usable token of a token file: its first non-empty line,
// stripped of surrounding blanks and of any line ending (that is the whole point — the
// rest of the file is not part of the token). An empty or whitespace-only file yields ""
// (no token). A line that cannot be sent as an Authorization header is an error naming the
// path (WP5/9); the classic cases are a UTF-8 BOM, a stray control byte, or a non-ASCII
// character from a Windows editor or a paste.
func readTokenFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", nil // unreadable/missing: tolerated, exactly like a missing env var
	}
	t := firstLine(string(data))
	if t == "" {
		return "", nil
	}
	if err := checkToken(t, path); err != nil {
		return "", err
	}
	return t, nil
}

// firstLine returns the first non-blank line of s, trimmed. This is what makes a token
// file with an inner newline work instead of producing a header Go refuses to send.
func firstLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			return t
		}
	}
	return ""
}

// checkToken reports whether t can be used as an Authorization header value, naming where
// it came from when it cannot. Go's own rule (httpguts.ValidHeaderFieldValue) rejects
// control characters other than space and tab; the tab exception is dropped here because a
// tab inside a token is always a mistake, and a 401 on every request is a worse answer than
// one clear message. Non-ASCII is rejected too: Hub tokens are ASCII, and a stray UTF-8 BOM
// or a pasted smart quote would otherwise disappear into an opaque authentication failure.
// Spaces inside the value are legal, so they are tolerated rather than refused.
func checkToken(t, source string) error {
	for i := 0; i < len(t); i++ {
		b := t[i]
		switch {
		case b < 0x20 || b == 0x7f:
			return fmt.Errorf("token from %s contains control character %#02x at offset %d: it cannot be sent as an Authorization header", source, b, i)
		case b >= 0x80:
			return fmt.Errorf("token from %s contains non-ASCII byte %#02x at offset %d: Hub tokens are ASCII, and this cannot be sent as an Authorization header", source, b, i)
		}
	}
	return nil
}
