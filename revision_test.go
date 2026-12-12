package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

const (
	shaA = "607a30d783dfa663caf39e06633721c8d4cfcd7e"
	shaB = "ad50d45bfc13207e9cad2f2e322f68d6b9a89de6"
	shaC = "0000000000000000000000000000000000000000"
)

func TestPickPinnedRevision(t *testing.T) {
	cases := []struct {
		name         string
		requested    string
		fromMetadata string
		fromResolve  string
		want         string
	}{
		{"user pinned sha wins over metadata", shaA, shaB, shaC, shaA},
		{"user pinned sha wins over everything", shaA, "", "", shaA},
		{"uppercase user sha is normalised", "607A30D783dfa663caf39e06633721c8d4cfcd7e", shaB, "", shaA},
		{"branch name falls through to metadata", "main", shaB, shaC, shaB},
		{"metadata missing falls through to resolve", "main", "", shaC, shaC},
		{"nothing known means unpinned", "main", "", "", ""},
		{"short requested sha is not a pin", shaA[:7], shaB, "", shaB},
		{"branch in metadata is ignored", "main", "v2", shaC, shaC},
		{"junk metadata sha is ignored", "main", "not-a-commit-hash-40-chars-xxxxxxx", shaC, shaC},
		{"39 hex chars is not a commit", "main", shaA[:39], "", ""},
		{"41 chars is not a commit", "main", shaA + "0", "", ""},
		{"empty requested uses metadata", "", shaB, shaC, shaB},
		{"resolve junk is ignored", "main", "", "main", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := pickPinnedRevision(c.requested, c.fromMetadata, c.fromResolve); got != c.want {
				t.Errorf("pickPinnedRevision(%q, %q, %q) = %q, want %q",
					c.requested, c.fromMetadata, c.fromResolve, got, c.want)
			}
		})
	}
}

func TestIsFullSHA(t *testing.T) {
	for _, s := range []string{shaA, shaC, "0123456789abcdef0123456789abcdef01234567"} {
		if !isFullSHA(s) {
			t.Errorf("isFullSHA(%q) = false", s)
		}
	}
	for _, s := range []string{"", "main", shaA[:10], shaA[:39], shaA + "a", "g" + shaA[1:]} {
		if isFullSHA(s) {
			t.Errorf("isFullSHA(%q) = true", s)
		}
	}
}

func TestShortSHA(t *testing.T) {
	if got := shortSHA(shaA); got != "607a30d" {
		t.Errorf("shortSHA = %q", got)
	}
	if got := shortSHA("abc"); got != "abc" {
		t.Errorf("shortSHA of a short string = %q", got)
	}
	if got := shortSHA(""); got != "" {
		t.Errorf("shortSHA(\"\") = %q", got)
	}
}

func TestRevisionDisplay(t *testing.T) {
	if got := revisionDisplay("main", shaA); got != "main → 607a30d" {
		t.Errorf("branch pinned to a commit: %q", got)
	}
	if got := revisionDisplay("main", ""); got != "main" {
		t.Errorf("unpinned run must show the requested name only: %q", got)
	}
	if got := revisionDisplay(shaA, shaA); got != shaA {
		t.Errorf("a requested sha must not be echoed twice: %q", got)
	}
}

func TestAgoString(t *testing.T) {
	cases := []struct {
		d    time.Duration
		want string
	}{
		{-time.Minute, "0s"},
		{45 * time.Second, "45s"},
		{90 * time.Second, "1m"},
		{12 * time.Minute, "12m"},
		{3*time.Hour + 30*time.Minute, "3h"},
		{50 * time.Hour, "2d"},
	}
	for _, c := range cases {
		if got := agoString(c.d); got != c.want {
			t.Errorf("agoString(%v) = %q, want %q", c.d, got, c.want)
		}
	}
}

func TestClientPinning(t *testing.T) {
	o := &options{repoID: "openai-community/gpt2", revision: "main", endpoint: "https://huggingface.co"}
	c := newClient(o, t.TempDir())
	if got := c.pinned(); got != "" {
		t.Fatalf("a fresh client must be unpinned, got %q", got)
	}
	if got := c.apiRevision(); got != "main" {
		t.Fatalf("apiRevision before pinning = %q", got)
	}

	// The metadata sha pins the run.
	c.setCommit(shaA)
	if got := c.apiRevision(); got != shaA {
		t.Fatalf("apiRevision after pinning = %q, want %q", got, shaA)
	}

	// A later resolve header can never move an already pinned run.
	c.pinFromResolve(shaB)
	if got := c.pinned(); got != shaA {
		t.Fatalf("pinFromResolve overwrote the metadata pin: %q", got)
	}

	// On an unpinned run the resolve header does pin, once.
	c2 := newClient(o, t.TempDir())
	c2.pinFromResolve(shaB)
	if got := c2.pinned(); got != shaB {
		t.Fatalf("pinFromResolve did not pin: %q", got)
	}
	// Junk (a branch name echoed by a broken mirror) never pins.
	c3 := newClient(o, t.TempDir())
	c3.pinFromResolve("main")
	if got := c3.pinned(); got != "" {
		t.Fatalf("non-sha commit header pinned %q", got)
	}
}

func TestMetaSHA(t *testing.T) {
	if got := metaSHA([]byte(`{"id":"a/b","sha":"` + shaA + `"}`)); got != shaA {
		t.Errorf("metaSHA = %q, want %q", got, shaA)
	}
	if got := metaSHA([]byte(`{"id":"a/b"}`)); got != "" {
		t.Errorf("missing sha should be \"\", got %q", got)
	}
	if got := metaSHA([]byte(`{"sha":"dev"}`)); got != "" {
		t.Errorf("non-commit sha should be \"\", got %q", got)
	}
	if got := metaSHA([]byte(`not json`)); got != "" {
		t.Errorf("broken body should be \"\", got %q", got)
	}
}

func TestResolveURLUsesPin(t *testing.T) {
	o := testOptions()
	c := newClient(o, t.TempDir())
	d := newDownloader(o, c, t.TempDir(), 0, &manifest{TotalFiles: 1})

	// Unpinned: the name the user asked for.
	if got, want := d.resolveURL("sub/config.json"),
		"https://huggingface.co/openai-community/gpt2/resolve/main/sub/config.json"; got != want {
		t.Errorf("unpinned resolveURL = %q, want %q", got, want)
	}

	// Pinned from the metadata: every file comes from the commit.
	c.setCommit(shaA)
	if got, want := d.resolveURL("sub/config.json"),
		"https://huggingface.co/openai-community/gpt2/resolve/"+shaA+"/sub/config.json"; got != want {
		t.Errorf("pinned resolveURL = %q, want %q", got, want)
	}
}

// An endpoint whose metadata has no "sha" is pinned by the first resolve header.
func TestLazyPinFromResolveHeader(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Repo-Commit", shaB)
		w.Header().Set("X-Linked-Etag", "e3b0c44298fc1c149afbf4c8996fb924")
		w.Header().Set("Content-Range", "bytes 0-0/1")
		w.WriteHeader(http.StatusPartialContent)
		w.Write([]byte("x"))
	}))
	defer srv.Close()

	o := testOptions()
	o.endpoint = srv.URL
	c := newClient(o, t.TempDir())
	d := newDownloader(o, c, t.TempDir(), 0, &manifest{TotalFiles: 1})

	if _, err := d.resolve(context.Background(), manifestFile{Path: "config.json", Size: 1}); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if c.pinned() != shaB {
		t.Fatalf("resolve header did not pin the run: %q", c.pinned())
	}
	// Every later file resolves against the commit, not the branch.
	if got, want := d.resolveURL("model.bin"), srv.URL+"/openai-community/gpt2/resolve/"+shaB+"/model.bin"; got != want {
		t.Errorf("resolveURL after lazy pin = %q, want %q", got, want)
	}
}

// resolve runs in worker goroutines, so pinning must be safe under -race.
func TestPinningIsRaceSafe(t *testing.T) {
	o := testOptions()
	c := newClient(o, t.TempDir())
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%2 == 0 {
				c.pinFromResolve(shaA)
			} else {
				c.setCommit(shaB)
			}
			_ = c.apiRevision()
		}(i)
	}
	wg.Wait()
	if got := c.pinned(); got != shaA && got != shaB {
		t.Fatalf("unexpected pin after concurrent pinning: %q", got)
	}
}
