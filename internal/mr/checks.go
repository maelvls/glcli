package mr

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/maelvls/glcli/internal/gitlab"
)

// MergeCheck is one of GitLab's mergeability checks: identifier is
// NEED_REBASE, CONFLICT, CI_MUST_PASS, DISCUSSIONS_NOT_RESOLVED,
// NOT_APPROVED, DRAFT_STATUS, ...; status is SUCCESS, FAILED, WARNING,
// CHECKING or INACTIVE (disabled in the project).
type MergeCheck struct {
	Identifier string `json:"identifier"`
	Status     string `json:"status"`
}

// Where the merge checks of a snapshot come from.
const (
	checksNone    = ""
	checksGraphQL = "graphql"
	// checksREST: this GitLab has no mergeabilityChecks; they are guessed
	// from detailed_merge_status (the first failing check only),
	// has_conflicts and diverged_commits_count.
	checksREST = "rest"
)

const checksQuery = `query($project: ID!, $iid: String!) {
  project(fullPath: $project) {
    mergeRequest(iid: $iid) {
      mergeabilityChecks { identifier status }
    }
  }
}`

// graphQLChecks is what GraphQL answered about the mergeability checks.
type graphQLChecks struct {
	checks []MergeCheck
	ok     bool
	// missing: no such project or merge request at this path. GraphQL
	// does not follow the redirect of a renamed or moved project, as REST
	// does.
	missing bool
	// refused is why GraphQL gave no checks when it answered with an
	// error: an older GitLab without mergeabilityChecks, a query it could
	// not run this time, or a token or a proxy that refuses GraphQL (HTTP
	// 401 or 403) although REST works.
	refused error
}

// fetchChecks reads the mergeability checks with GraphQL. Transient
// failures (network, HTTP 429 and 5xx) are errors, as for the other reads.
func fetchChecks(ctx context.Context, c *gitlab.Client, project string, iid int) (graphQLChecks, error) {
	var data struct {
		Project *struct {
			MergeRequest *struct {
				MergeabilityChecks []MergeCheck `json:"mergeabilityChecks"`
			} `json:"mergeRequest"`
		} `json:"project"`
	}
	err := c.GraphQL(ctx, checksQuery, map[string]any{"project": project, "iid": strconv.Itoa(iid)}, &data)
	// A 401 here is one that a renewed token (see gitlab.Client.Renewer)
	// did not fix. The REST reads of the same merge request work (they
	// are read first, or in parallel and their error wins), so the token
	// is refused by GraphQL only: guess from REST rather than fail.
	var gqlErr *gitlab.GraphQLError
	switch {
	case errors.As(err, &gqlErr), gitlab.IsStatus(err, 404), gitlab.IsStatus(err, 400),
		gitlab.IsStatus(err, 401), gitlab.IsStatus(err, 403):
		return graphQLChecks{refused: err}, nil
	case err != nil:
		return graphQLChecks{}, err
	case data.Project == nil || data.Project.MergeRequest == nil:
		return graphQLChecks{missing: true}, nil
	case data.Project.MergeRequest.MergeabilityChecks == nil:
		return graphQLChecks{}, nil
	}
	return graphQLChecks{checks: data.Project.MergeRequest.MergeabilityChecks, ok: true}, nil
}

// FetchChecks reads the mergeability checks of s.MR into s, as FetchWith
// does: with GraphQL, or else guessed from the REST fields, which needs
// s.MR read with include_diverged_commits_count.
func FetchChecks(ctx context.Context, c *gitlab.Client, s *Snapshot) error {
	g, err := fetchChecks(ctx, c, projectPath(s.MR), s.MR.IID)
	if err != nil {
		return err
	}
	return setChecks(ctx, c, s, g)
}

// checksHosts are the hosts (by name) whose GraphQL API gave mergeability
// checks in this process: an error there later is a hiccup, not an older
// GitLab.
var checksHosts sync.Map

// setChecks puts the checks GraphQL gave into s, or else REST's guess.
// After an error of GraphQL on a host that gave checks before, the checks
// are left unknown instead: REST's guess knows fewer checks, and a watch
// would read it as checks clearing, then failing again on the next look.
func setChecks(ctx context.Context, c *gitlab.Client, s *Snapshot, g graphQLChecks) error {
	s.Checks, s.ChecksFrom, s.ChecksWarning = nil, checksNone, ""
	if g.ok {
		checksHosts.Store(c.Host.Name, true)
		s.Checks, s.ChecksFrom = g.checks, checksGraphQL
		return nil
	}
	if _, gave := checksHosts.Load(c.Host.Name); gave && g.refused != nil {
		s.ChecksWarning = fmt.Sprintf("the merge checks could not be read this time: %v", g.refused)
		return nil
	}
	if gitlab.IsStatus(g.refused, 401) || gitlab.IsStatus(g.refused, 403) {
		s.ChecksWarning = fmt.Sprintf("GitLab refused this token on its GraphQL API (%v): the merge checks are guessed from the REST API, which names only the first failing one besides CONFLICT and NEED_REBASE", g.refused)
	}
	method, err := mergeMethod(ctx, c, s.MR.ProjectID)
	if err != nil {
		return err
	}
	s.Checks, s.ChecksFrom = restChecks(s.MR, method), checksREST
	return nil
}

// BlockedOrGuessed is Blocked, or else, after a GraphQL hiccup left the
// checks unknown (see setChecks), REST's guess: it knows CONFLICT and
// NEED_REBASE, which an inbox must not lose for one look.
func BlockedOrGuessed(ctx context.Context, c *gitlab.Client, s *Snapshot) ([]string, error) {
	if failing, ok := s.Blocked(); ok {
		return failing, nil
	}
	if s.ChecksFrom != checksNone || s.ChecksWarning == "" || s.MR.State != "opened" {
		return nil, nil
	}
	method, err := mergeMethod(ctx, c, s.MR.ProjectID)
	if err != nil {
		return nil, err
	}
	guess := *s
	guess.Checks, guess.ChecksFrom = restChecks(s.MR, method), checksREST
	failing, _ := guess.Blocked()
	return failing, nil
}

// mergeMethods caches the merge method of projects (host/id), for
// mergeMethodTTL: a watch sees a change of setting soon enough.
var mergeMethods sync.Map

type cachedMethod struct {
	method string
	at     time.Time
}

const mergeMethodTTL = 10 * time.Minute

// mergeMethod returns the merge method of a project: merge,
// rebase_merge or ff.
func mergeMethod(ctx context.Context, c *gitlab.Client, projectID int) (string, error) {
	key := c.Host.Name + "/" + strconv.Itoa(projectID)
	if m, ok := mergeMethods.Load(key); ok && time.Since(m.(cachedMethod).at) < mergeMethodTTL {
		return m.(cachedMethod).method, nil
	}
	var p struct {
		MergeMethod string `json:"merge_method"`
	}
	if err := c.Get(ctx, "projects/"+strconv.Itoa(projectID), nil, &p); err != nil {
		return "", err
	}
	mergeMethods.Store(key, cachedMethod{p.MergeMethod, time.Now()})
	return p.MergeMethod, nil
}

// restChecks guesses the failing checks from the REST fields: GitLab's
// detailed_merge_status names the first failing check only, so NEED_REBASE
// and CONFLICT are added from diverged_commits_count (when the merge
// method needs the source branch up to date) and has_conflicts.
func restChecks(m gitlab.MergeRequest, method string) []MergeCheck {
	var ids []string
	switch st := m.DetailedMergeStatus; st {
	case "", "mergeable", "checking", "unchecked", "preparing", "approvals_syncing":
	case "ci_still_running":
		ids = append(ids, "CI_MUST_PASS")
	case "blocked_status":
		ids = append(ids, "MERGE_REQUEST_BLOCKED")
	case "external_status_checks":
		ids = append(ids, "STATUS_CHECKS_MUST_PASS")
	default:
		ids = append(ids, strings.ToUpper(st))
	}
	if m.HasConflicts {
		ids = append(ids, "CONFLICT")
	}
	if (method == "ff" || method == "rebase_merge") && m.DivergedCommitsCount != nil && *m.DivergedCommitsCount > 0 {
		ids = append(ids, "NEED_REBASE")
	}
	slices.Sort(ids)
	var out []MergeCheck
	for _, id := range slices.Compact(ids) {
		out = append(out, MergeCheck{Identifier: id, Status: "FAILED"})
	}
	return out
}

// Blocked lists the identifiers of the failing merge checks, sorted. ok
// is false when they are not known: not fetched, GitLab still checking,
// or the merge request is not open (nothing to merge). CI_MUST_PASS is
// CHECKING for as long as the head pipeline runs: it counts as failing
// (CI blocks the merge, as with REST's ci_still_running) instead of
// hiding the other checks for the whole pipeline.
func (s *Snapshot) Blocked() (failing []string, ok bool) {
	if s.ChecksFrom == checksNone || s.MR.State != "opened" {
		return nil, false
	}
	if s.ChecksFrom == checksREST {
		switch s.MR.DetailedMergeStatus {
		case "checking", "unchecked", "preparing", "approvals_syncing":
			return nil, false
		}
	}
	failing = []string{}
	for _, c := range s.Checks {
		switch c.Status {
		case "CHECKING":
			if c.Identifier == "CI_MUST_PASS" {
				failing = append(failing, c.Identifier)
				continue
			}
			return nil, false
		case "FAILED":
			failing = append(failing, c.Identifier)
		}
	}
	slices.Sort(failing)
	return slices.Compact(failing), true
}

// ActiveChecks are the checks that are not disabled in the project.
func (s *Snapshot) ActiveChecks() []MergeCheck {
	var out []MergeCheck
	for _, c := range s.Checks {
		if c.Status != "INACTIVE" {
			out = append(out, c)
		}
	}
	return out
}

// diff returns what is in b and not in a, both sorted.
func diff(a, b []string) []string {
	out := []string{}
	for _, x := range b {
		if !slices.Contains(a, x) {
			out = append(out, x)
		}
	}
	return out
}
