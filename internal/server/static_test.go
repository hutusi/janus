package server

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hutusi/janus/internal/model"
	"github.com/hutusi/janus/internal/store"
)

func TestStaticFiles(t *testing.T) {
	ts := newTestServerStore(t, store.NewMemory())
	page := getText(t, ts.URL+"/")
	for name, wantType := range map[string]string{
		"style.css": "text/css; charset=utf-8",
		"app.js":    "text/javascript; charset=utf-8",
	} {
		url := assetURLs[name]
		if !regexp.MustCompile(`^/static/[a-z]+-[0-9a-f]{12}\.(css|js)$`).MatchString(url) {
			t.Errorf("%s is served at %q, want its content hash in the URL", name, url)
		}
		if !strings.Contains(page, `"`+url+`"`) {
			t.Errorf("the page does not load %s", url)
		}
		resp, err := http.Get(ts.URL + url)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || len(body) == 0 {
			t.Errorf("GET %s = %d with %d bytes", url, resp.StatusCode, len(body))
		}
		if got := resp.Header.Get("Content-Type"); got != wantType {
			t.Errorf("%s Content-Type = %q, want %q", name, got, wantType)
		}
		if got := resp.Header.Get("Cache-Control"); !strings.Contains(got, "immutable") {
			t.Errorf("%s Cache-Control = %q, want it cached for good", name, got)
		}
	}
	// A page from before an upgrade asks for the old hash. Serving the new file
	// there would let a browser cache it under the wrong URL for a year.
	for _, path := range []string{"/static/style.css", "/static/style-000000000000.css", "/static/", "/static/../server.go"} {
		if got := statusOf(t, ts.URL+path); got != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, got)
		}
	}
}

// The policy allows no inline script or style, so a page that grew one would be
// silently broken in a browser while every other test still passed.
func TestPagesObeyTheirContentSecurityPolicy(t *testing.T) {
	st := store.NewMemory()
	run := &model.Run{ID: "live", Status: model.StatusRunning, WorkflowName: "ci", CreatedAt: time.Now(), StartedAt: time.Now(),
		Event: model.Event{Kind: model.EventPush, Branch: "main"},
		Jobs: []*model.JobRun{{Name: "build", Status: model.StatusRunning, StartedAt: time.Now(),
			Steps: []*model.StepRun{{Index: 0, Command: "true", Status: model.StatusRunning, StartedAt: time.Now()}}}}}
	if err := st.SaveRun(run); err != nil {
		t.Fatal(err)
	}
	srv := New(st, nil, "test", WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	inline := regexp.MustCompile(`(?i)<style|<script[^>]*>[^<]|\sstyle=|\son[a-z]+=`)
	for _, path := range []string{"/", "/runs/live"} {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if m := inline.Find(body); m != nil {
			t.Errorf("%s has inline script or style (%q), which its policy blocks", path, m)
		}
		if got := resp.Header.Get("Content-Security-Policy"); !strings.Contains(got, "default-src 'self'") || strings.Contains(got, "unsafe") {
			t.Errorf("%s Content-Security-Policy = %q", path, got)
		}
	}
	for _, path := range []string{"/", "/runs/live", "/runs/absent", "/api/runs/live/logs", "/healthz"} {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.Header.Get("X-Content-Type-Options") != "nosniff" || resp.Header.Get("X-Frame-Options") != "DENY" {
			t.Errorf("%s misses nosniff or frame protection: %v", path, resp.Header)
		}
	}
}
