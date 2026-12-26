package server

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hutusi/janus/internal/model"
	"github.com/hutusi/janus/internal/store"
)

func TestFormatDuration(t *testing.T) {
	cases := []struct {
		d    time.Duration
		want string
	}{
		{0, "0s"},
		{999 * time.Millisecond, "0s"},
		{time.Second, "1s"},
		{59 * time.Second, "59s"},
		{60 * time.Second, "1m 0s"},
		{83 * time.Second, "1m 23s"},
		{59*time.Minute + 59*time.Second, "59m 59s"},
		{time.Hour, "1h 0m 0s"},
		{time.Hour + 5*time.Second, "1h 0m 5s"},
		{2*time.Hour + 5*time.Minute + 3*time.Second, "2h 5m 3s"},
		{-5 * time.Second, "0s"},
	}
	for _, c := range cases {
		if got := formatDuration(c.d); got != c.want {
			t.Errorf("formatDuration(%v) = %q, want %q", c.d, got, c.want)
		}
	}
}

func TestDurationFunc(t *testing.T) {
	fn := templateFuncs["duration"].(func(start, end time.Time) string)
	start := time.Date(2026, 7, 22, 10, 0, 0, 0, time.UTC)

	if got := fn(time.Time{}, time.Time{}); got != "—" {
		t.Errorf("never-started duration = %q, want —", got)
	}
	if got := fn(start, start.Add(83*time.Second)); got != "1m 23s" {
		t.Errorf("finished duration = %q, want 1m 23s", got)
	}
	if got := fn(start, start.Add(-time.Second)); got != "0s" {
		t.Errorf("end-before-start duration = %q, want 0s", got)
	}
	// Started but unfinished: snapshotted against now, so anything but the
	// zero-time and clamp sentinels.
	if got := fn(time.Now().Add(-90*time.Second), time.Time{}); got == "—" || got == "0s" {
		t.Errorf("in-progress duration = %q, want a live elapsed value", got)
	}
}

func TestMillisFunc(t *testing.T) {
	fn := templateFuncs["millis"].(func(t time.Time) int64)
	// A .9s fraction in a non-UTC zone: the sub-second part must survive
	// (whole-second anchors wobble the ticker by ±1s) and the zone must not
	// matter — epoch milliseconds are absolute.
	in := time.Date(2026, 7, 22, 17, 15, 0, 900e6, time.FixedZone("CST", 8*3600))
	got := fn(in)
	if got != in.UnixMilli() || got%1000 != 900 {
		t.Errorf("millis = %d, want %d with the 900ms fraction intact", got, in.UnixMilli())
	}
}

// The dashboard has to answer "which repository, which change, and why did it
// stop" without opening the run, above all for a run that failed at checkout,
// which has no workflow name and no jobs to look at.
func TestDashboardSaysWhatRan(t *testing.T) {
	st := store.NewMemory()
	ts := newTestServerStore(t, st)
	now := time.Now()
	for _, run := range []*model.Run{
		{ID: "checkout", Status: model.StatusFailed, CreatedAt: now, FinishedAt: now,
			Event: model.Event{Kind: model.EventPush, Branch: "main", Title: "Fix <login>",
				RepoURL: "https://bot:s3cret@gitlab.example.com/acme/shop.git"},
			// As stored by a version that did not redact reasons yet.
			Reason: "checkout: fatal: https://bot:s3cret@gitlab.example.com/acme/shop.git not found"},
		{ID: "jobfail", Status: model.StatusFailed, WorkflowName: "nightly", CreatedAt: now.Add(-time.Minute), FinishedAt: now,
			Event: model.Event{Kind: model.EventManual, RepoURL: "git@github.com:acme/api.git"},
			Jobs:  []*model.JobRun{{Name: "integration", Status: model.StatusFailed}}},
	} {
		if err := st.SaveRun(run); err != nil {
			t.Fatal(err)
		}
	}

	list := getText(t, ts.URL+"/")
	for _, want := range []string{
		`href="/runs/checkout">Fix &lt;login&gt;</a>`, "acme/shop", "https://gitlab.example.com/acme/shop.git not found",
		`href="/runs/jobfail">nightly</a>`, "acme/api", "failed jobs: integration",
	} {
		if !strings.Contains(list, want) {
			t.Errorf("run list misses %q", want)
		}
	}
	page := getText(t, ts.URL+"/runs/checkout")
	for _, want := range []string{"Fix &lt;login&gt;", "acme/shop", "https://gitlab.example.com/acme/shop.git not found"} {
		if !strings.Contains(page, want) {
			t.Errorf("run page misses %q", want)
		}
	}
	for name, body := range map[string]string{"run list": list, "run page": page} {
		if strings.Contains(body, "s3cret") {
			t.Errorf("%s leaks the clone URL's password", name)
		}
	}
}

func TestTruncateKeepsCharactersWhole(t *testing.T) {
	if got := truncate(7, "修复登录"); got != "修复…" {
		t.Errorf("truncate = %q, want 修复…", got)
	}
	if got := truncate(12, "修复登录"); got != "修复登录" {
		t.Errorf("truncate = %q, want it untouched", got)
	}
}

func TestPagerNumbers(t *testing.T) {
	for _, tc := range []struct {
		current, total int
		want           []int
	}{
		{1, 0, nil},
		{1, 1, nil},
		{1, 3, []int{1, 2, 3}},
		{1, 20, []int{1, 2, 3, 0, 20}},
		{4, 20, []int{1, 2, 3, 4, 5, 6, 0, 20}},
		{5, 20, []int{1, 2, 3, 4, 5, 6, 7, 0, 20}}, // 2 is a gap of one: show it
		{10, 20, []int{1, 0, 8, 9, 10, 11, 12, 0, 20}},
		{20, 20, []int{1, 0, 18, 19, 20}},
		{99, 20, []int{1, 0, 18, 19, 20}}, // past the end
	} {
		if got := pagerNumbers(tc.current, tc.total); !slices.Equal(got, tc.want) {
			t.Errorf("pagerNumbers(%d, %d) = %v, want %v", tc.current, tc.total, got, tc.want)
		}
	}
}

func TestStripANSI(t *testing.T) {
	for in, want := range map[string]string{
		"plain [32m text": "plain [32m text",
		"\x1b[32m✓\x1b[0m ok \x1b[1;38;5;196mred\x1b[m":  "✓ ok red",
		"50%\x1b[2K\x1b[1G100%":                          "50%100%",
		"\x1b]0;window title\x07text":                    "text",
		"\x1b]8;;https://x.test\x1b\\link\x1b]8;;\x1b\\": "link",
		"\x1b(Bplain\x1b7":                               "plain",
		"\x1b]never closed\nnext line":                   "never closed\nnext line",
	} {
		if got := stripANSI(in); got != want {
			t.Errorf("stripANSI(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTimesAreUnambiguous(t *testing.T) {
	st := store.NewMemory()
	ts := newTestServerStore(t, st)
	created := time.Date(2026, 12, 24, 23, 16, 31, 0, time.FixedZone("CST", 8*3600))
	if err := st.SaveRun(&model.Run{ID: "r", Status: model.StatusSuccess, CreatedAt: created}); err != nil {
		t.Fatal(err)
	}
	const want = `<time datetime="2026-12-24T15:16:31Z">2026-12-24 15:16:31 UTC</time>`
	for _, path := range []string{"/", "/runs/r"} {
		if !strings.Contains(getText(t, ts.URL+path), want) {
			t.Errorf("%s misses %s", path, want)
		}
	}
}

func TestCommandHead(t *testing.T) {
	long := strings.Repeat("x", 3000)
	for _, tc := range []struct{ command, head, script string }{
		{"make test", "make test", ""},
		{"make test\n", "make test", ""}, // a block scalar's newline is not more command
		{"make test\nmake report", "make test", "make test\nmake report"},
		{"set -e\n# build it\n\n  npm ci\nnpm run build", "npm ci", "set -e\n# build it\n\n  npm ci\nnpm run build"},
		{"set -e && make", "set -e && make", ""},
		{"# only a comment", "# only a comment", ""},
		{"", "", ""},
		{long, long[:200] + "…", long[:1000] + "…"},
	} {
		if head, script := commandHead(tc.command); head != tc.head || script != tc.script {
			t.Errorf("commandHead(%.40q) = %.40q, %.40q; want %.40q, %.40q", tc.command, head, script, tc.head, tc.script)
		}
	}
}
