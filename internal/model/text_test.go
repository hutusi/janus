package model

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTruncate(t *testing.T) {
	for _, tc := range []struct {
		in   string
		n    int
		want string
	}{
		{"short", 10, "short"},
		{"exact", 5, "exact"},
		{"longer", 4, "long"},
		{"修复登录", 6, "修复"},
		{"修复登录", 7, "修复"}, // 7 and 8 fall inside the third character
		{"修复登录", 8, "修复"},
		{"修复登录", 2, ""},
		{"é", 1, ""},
		{"", 0, ""},
	} {
		got := Truncate(tc.in, tc.n)
		if got != tc.want || !utf8.ValidString(got) {
			t.Errorf("Truncate(%q, %d) = %q, want %q", tc.in, tc.n, got, tc.want)
		}
	}
	// Bytes that are not UTF-8 at all must not run the index below zero.
	if got := Truncate(strings.Repeat("\x80", 8), 4); got != "" {
		t.Errorf("Truncate of continuation bytes = %q, want empty", got)
	}
}

func TestRepoName(t *testing.T) {
	for in, want := range map[string]string{
		"https://gitlab.example.com/acme/app.git":             "acme/app",
		"https://gitlab.example.com/acme/platform/app.git":    "acme/platform/app",
		"https://user:s3cret@github.com/acme/app.git":         "acme/app",
		"https://user:p@ss@github.com/acme/app":               "acme/app",
		"https://github.com/acme/app.git?token=s3cret#s3cret": "acme/app",
		"ssh://git@github.com:22/acme/app.git":                "acme/app",
		"git@github.com:acme/app.git":                         "acme/app",
		"file:///srv/git/app.git":                             "app",
		"file:///srv/git/app/":                                "app",
		"https://github.com":                                  "",
		"https://user:s3cret@host:not-a-port/acme/app.git":    "", // unparseable
		"s3cret": "",
		"":       "",
	} {
		got := RepoName(in)
		if got != want {
			t.Errorf("RepoName(%q) = %q, want %q", in, got, want)
		}
		if strings.Contains(got, "s3cret") {
			t.Errorf("RepoName(%q) leaks a credential: %q", in, got)
		}
	}
}

func TestRunSummaryCarriesARedactedReason(t *testing.T) {
	run := Run{ID: "r1", Status: StatusFailed, Reason: "checkout: https://user:s3cret@host/acme/app.git not found"}
	data, err := json.Marshal(run.Summary())
	if err != nil {
		t.Fatal(err)
	}
	if got := string(data); strings.Contains(got, "s3cret") || !strings.Contains(got, "https://host/acme/app.git not found") {
		t.Errorf("summary = %s, want the reason without its credentials", got)
	}
	// A run whose jobs failed has no Reason of its own; the summary names the jobs.
	run = Run{ID: "r2", Status: StatusFailed, Jobs: []*JobRun{
		{Name: "lint", Status: StatusFailed}, {Name: "build", Status: StatusSuccess}, {Name: "test", Status: StatusFailed}}}
	if got := run.Summary().Reason; got != "failed jobs: lint, test" {
		t.Errorf("reason = %q, want the failed jobs named", got)
	}
	run.Jobs[0].Name = strings.Repeat("长", maxSummaryReason)
	if got := run.Summary().Reason; len(got) > maxSummaryReason || !utf8.ValidString(got) {
		t.Errorf("reason is %d bytes, want at most %d of valid UTF-8", len(got), maxSummaryReason)
	}
	// Records written before summaries had a reason still load.
	var old RunSummary
	if err := json.Unmarshal([]byte(`{"id":"r0","status":"failed"}`), &old); err != nil || old.Reason != "" {
		t.Errorf("old summary = %+v, %v", old, err)
	}
}
