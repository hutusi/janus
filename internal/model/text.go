package model

import (
	"net/url"
	"strings"
	"unicode/utf8"
)

// Truncate cuts s to at most n bytes without splitting a character, so a bounded
// value in any language stays valid UTF-8. It adds no ellipsis; compare lengths
// to tell whether anything was cut.
func Truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// RepoName returns the short name a person knows a repository by: the path of its
// clone URL, such as "acme/app" for https://host/acme/app.git or
// git@host:acme/app.git. A file:// URL gives its last element, since the
// directories above it say where the repository is, not what it is.
//
// Only the URL's path is ever returned, because the authority may carry
// credentials and the result is shown on the unauthenticated dashboard. When the
// path cannot be told apart, the result is "". It is for display; nothing may
// address a repository by it.
func RepoName(repoURL string) string {
	p := strings.TrimSpace(repoURL)
	if strings.Contains(p, "://") {
		u, err := url.Parse(p)
		if err != nil {
			return ""
		}
		p = u.Path
		if u.Scheme == "file" {
			p = p[strings.LastIndexByte(strings.TrimRight(p, "/"), '/')+1:]
		}
	} else if _, path, ok := strings.Cut(p, ":"); ok {
		p = path // scp-style git@host:owner/repo.git
	} else {
		return ""
	}
	return strings.TrimSuffix(strings.Trim(p, "/"), ".git")
}
