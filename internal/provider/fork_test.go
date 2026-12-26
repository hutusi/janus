package provider

import (
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

// mrFrom builds a provider's merge-request webhook body from the JSON fragments
// describing its source and target projects, and parses it. GitLab and GitCode
// put those fields in object_attributes; GitHub and Gitee in head.repo/base.repo.
func mrFrom(t *testing.T, name, source, target string) error {
	t.Helper()
	const sha = "9b5f7c3a2e1d4b6a8c0f2e4d6b8a0c2e4f6a8b0c"
	r := httptest.NewRequest("POST", "/webhooks/"+name, nil)
	var p Provider
	var body string
	switch name {
	case "gitlab", "gitcode":
		if name == "gitlab" {
			p = GitLab{}
			r.Header.Set("X-Gitlab-Event", "Merge Request Hook")
		} else {
			p = GitCode{}
			r.Header.Set("X-GitCode-Event", "Merge Request Hook")
		}
		body = fmt.Sprintf(`{"object_attributes": {"action": "open", "target_branch": "main",
			"source_branch": "x", "last_commit": {"id": %q}%s},
			"project": {"git_http_url": "https://git.example.com/acme/app.git"%s}}`, sha, source, target)
	case "github", "gitee":
		action := "opened"
		if name == "github" {
			p = GitHub{}
			r.Header.Set("X-GitHub-Event", "pull_request")
		} else {
			p = Gitee{}
			action = "open"
			r.Header.Set("X-Gitee-Event", "Merge Request Hook")
		}
		body = fmt.Sprintf(`{"action": %q, "pull_request": {
			"head": {"ref": "x", "sha": %q, "repo": {"clone_url": "https://git.example.com/acme/app.git"%s}},
			"base": {"ref": "main", "repo": {"clone_url": "https://git.example.com/acme/app.git"%s}}}}`, action, sha, source, target)
	default:
		t.Fatalf("unknown provider %q", name)
	}
	ev, err := p.Parse(r, []byte(body))
	if (ev == nil) == (err == nil) {
		t.Fatalf("Parse = (%v, %v), want exactly one", ev, err)
	}
	return err
}

func TestMergeRequestForkBoundary(t *testing.T) {
	gitlabStyle := []struct {
		name, source, target string
		fork                 bool
	}{
		{"same project ids", `, "source_project_id": 7, "target_project_id": 7`, ``, false},
		{"different project ids", `, "source_project_id": 8, "target_project_id": 7`, ``, true},
		{"source id against the project block", `, "source_project_id": 7`, `, "id": 7`, false},
		{"fork id against the project block", `, "source_project_id": 8`, `, "id": 7`, true},
		{"nested source object", `, "source": {"id": 7}`, `, "id": 7`, false},
		{"nested fork object", `, "source": {"id": 8}`, `, "id": 7`, true},
		{"paths only", `, "source": {"path_with_namespace": "acme/app"}`, `, "path_with_namespace": "Acme/App"`, false},
		{"fork paths only", `, "source": {"path_with_namespace": "mallory/app"}`, `, "path_with_namespace": "acme/app"`, true},
		{"source unidentified", ``, `, "id": 7, "path_with_namespace": "acme/app"`, true},
		{"target unidentified", `, "source_project_id": 7`, ``, true},
		{"nothing identified", ``, ``, true},
	}
	headBase := []struct {
		name, source, target string
		fork                 bool
	}{
		{"same ids", `, "id": 7`, `, "id": 7`, false},
		{"different ids", `, "id": 8`, `, "id": 7`, true},
		{"ids win over equal names", `, "id": 8, "full_name": "acme/app"`, `, "id": 7, "full_name": "acme/app"`, true},
		{"names only", `, "full_name": "acme/app"`, `, "full_name": "Acme/App"`, false},
		{"fork names only", `, "full_name": "mallory/app"`, `, "full_name": "acme/app"`, true},
		{"source unidentified", ``, `, "id": 7, "full_name": "acme/app"`, true},
		{"id against name", `, "id": 7`, `, "full_name": "acme/app"`, true},
		{"nothing identified", ``, ``, true},
	}
	for _, provider := range []string{"gitlab", "gitcode", "github", "gitee"} {
		cases := gitlabStyle
		if provider == "github" || provider == "gitee" {
			cases = headBase
		}
		for _, tc := range cases {
			if provider == "gitee" { // where full_name is not an identity, see below
				tc.source = strings.ReplaceAll(tc.source, "full_name", "path_with_namespace")
				tc.target = strings.ReplaceAll(tc.target, "full_name", "path_with_namespace")
			}
			t.Run(provider+"/"+tc.name, func(t *testing.T) {
				err := mrFrom(t, provider, tc.source, tc.target)
				if tc.fork && !errors.Is(err, ErrForkRequest) {
					t.Errorf("err = %v, want ErrForkRequest", err)
				}
				if !tc.fork && err != nil {
					t.Errorf("err = %v, want the merge request accepted", err)
				}
			})
		}
	}
}

// Gitee builds full_name from display names, so two repositories can share one;
// path_with_namespace is what tells them apart.
func TestGiteeForkWithTheSameDisplayName(t *testing.T) {
	for name, repos := range map[string][2]string{
		"paths differ": {`, "full_name": "Team/App", "path_with_namespace": "mallory/app"`,
			`, "full_name": "Team/App", "path_with_namespace": "acme/app"`},
		// Nothing but the display name: that they match proves nothing.
		"no ids or paths": {`, "full_name": "Team/App"`, `, "full_name": "Team/App"`},
	} {
		if err := mrFrom(t, "gitee", repos[0], repos[1]); !errors.Is(err, ErrForkRequest) {
			t.Errorf("%s: err = %v, want ErrForkRequest", name, err)
		}
	}
}
