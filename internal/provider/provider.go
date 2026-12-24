// Package provider turns an incoming git-server webhook into a normalized
// model.Event. Each provider verifies the request's authenticity and parses its
// payload. GitLab is implemented first; the interface is the seam where GitHub
// or Gitea would slot in without touching the rest of Janus.
package provider

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/hutusi/janus/internal/model"
)

// Provider verifies and parses one git server's webhooks.
type Provider interface {
	// Name is the provider's URL segment, e.g. "gitlab" for /webhooks/gitlab.
	Name() string
	// Verify authenticates the request against the configured secret.
	Verify(r *http.Request, body []byte, secret string) error
	// Parse converts the payload into a normalized Event. It returns
	// ErrIgnoredEvent for event types Janus does not act on, and
	// ErrForkRequest for a merge request it must not run (see sameProject).
	Parse(r *http.Request, body []byte) (*model.Event, error)
}

// refTarget splits a pushed ref into the branch or tag name it names — exactly
// one is non-empty, and both are empty for anything else, which every caller
// treats as an ignored event. Hosting-side namespaces are the reason for that
// last case: GitLab pushes refs/merge-requests/* and refs/keep-around/*, and
// running a pipeline against one is never what the repository meant.
//
// The ref decides, not the webhook's event name. GitHub delivers tag pushes on
// its ordinary push event while GitLab has a separate Tag Push Hook, so the
// header only says "a push happened" — the ref says what moved.
func refTarget(ref string) (branch, tag string) {
	if b, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
		return b, ""
	}
	if t, ok := strings.CutPrefix(ref, "refs/tags/"); ok {
		return "", t
	}
	return "", ""
}

// projectID identifies one side of a merge request: the host's numeric id and
// the namespace/name path. Either may be missing from a payload.
type projectID struct {
	id   int64
	path string
}

// sameProject returns nil only when a merge request's source is provably its
// target, and an ErrForkRequest otherwise. Every provider's merge-request parser
// must call it before producing an event.
//
// This is a security boundary. The commit Janus checks out carries its own
// pipeline file, so running a fork's merge request executes commands written by
// whoever opened it, as an unsandboxed host process — even in a repository whose
// own pipeline never declares on: merge_request. The allowlist does not help:
// GitLab and GitCode publish a fork's head commit inside the *target* project
// (refs/merge-requests/N/head), so the URL being cloned is the permitted one.
// Within one project, by contrast, opening a merge request takes the push access
// that could already have triggered a run.
//
// A payload that does not identify both sides is refused too: a missing field
// must not be what opens the boundary.
func sameProject(source, target projectID) error {
	switch {
	case source.id != 0 && target.id != 0:
		if source.id == target.id {
			return nil
		}
		return fmt.Errorf("%w: source project %d is not the target project %d", ErrForkRequest, source.id, target.id)
	case source.path != "" && target.path != "":
		if strings.EqualFold(source.path, target.path) {
			return nil
		}
		return fmt.Errorf("%w: source project %q is not the target project %q", ErrForkRequest, source.path, target.path)
	default:
		return fmt.Errorf("%w: the payload does not identify the source and target projects, so a fork cannot be ruled out", ErrForkRequest)
	}
}

var (
	// ErrIgnoredEvent means the webhook is well-formed but not actionable
	// (e.g. a branch or tag deletion, a push to a hosting-side ref namespace,
	// or an MR being closed). Handlers should respond 2xx without starting a
	// run.
	ErrIgnoredEvent = errors.New("event ignored")

	// ErrForkRequest means the webhook is an actionable merge request that Janus
	// refuses to run because its source is, or may be, another project. Handlers
	// should log it and still respond 2xx: anyone can open a merge request from a
	// fork, and hosts disable a hook whose deliveries keep failing, so an error
	// status would let a stranger switch the repository's CI off.
	ErrForkRequest = errors.New("merge requests from forks are not run")

	// ErrInvalidSignature means verification failed; respond 401.
	ErrInvalidSignature = errors.New("invalid webhook signature")
)
