package mr

import (
	"context"
	"errors"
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

// fetchChecks reads the mergeability checks with GraphQL. ok is false
// when this GitLab (or this token) cannot give them: the caller falls
// back on REST. Transient failures are errors, as for the other reads.
func fetchChecks(ctx context.Context, c *gitlab.Client, project string, iid int) (checks []MergeCheck, ok bool, err error) {
	var data struct {
		Project *struct {
			MergeRequest *struct {
				MergeabilityChecks []MergeCheck `json:"mergeabilityChecks"`
			} `json:"mergeRequest"`
		} `json:"project"`
	}
	err = c.GraphQL(ctx, checksQuery, map[string]any{"project": project, "iid": strconv.Itoa(iid)}, &data)
	var gqlErr *gitlab.GraphQLError
	switch {
	case errors.As(err, &gqlErr), gitlab.IsStatus(err, 404), gitlab.IsStatus(err, 400):
		return nil, false, nil
	case err != nil:
		return nil, false, err
	case data.Project == nil || data.Project.MergeRequest == nil || data.Project.MergeRequest.MergeabilityChecks == nil:
		return nil, false, nil
	}
	return data.Project.MergeRequest.MergeabilityChecks, true, nil
}

// FetchChecks reads the mergeability checks of s.MR into s, as FetchWith
// does: with GraphQL, or else guessed from the REST fields, which needs
// s.MR read with include_diverged_commits_count.
func FetchChecks(ctx context.Context, c *gitlab.Client, s *Snapshot) error {
	checks, ok, err := fetchChecks(ctx, c, projectPath(s.MR), s.MR.IID)
	if err != nil {
		return err
	}
	if ok {
		s.Checks, s.ChecksFrom = checks, checksGraphQL
		return nil
	}
	method, err := mergeMethod(ctx, c, s.MR.ProjectID)
	if err != nil {
		return err
	}
	s.Checks, s.ChecksFrom = restChecks(s.MR, method), checksREST
	return nil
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
