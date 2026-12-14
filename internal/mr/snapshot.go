// Package mr reads a merge request as an agent needs it: a compact state,
// a cursor that captures that state, and the events between a cursor and
// now (pushes, human comments, resolved threads, approvals, merges).
package mr

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/maelvls/glcli/internal/gitlab"
	"github.com/maelvls/glcli/internal/ref"
)

// Snapshot is everything fetched about a merge request at one time.
type Snapshot struct {
	Ref         ref.MR
	MR          gitlab.MergeRequest
	Approvals   gitlab.Approvals
	Discussions []gitlab.Discussion
	// DiscussionsTruncated is true when there were more than maxPages pages.
	DiscussionsTruncated bool
	// Versions are the diff versions, newest first (first page only).
	Versions []gitlab.Version
	// PipelineIsHead is true when MR.HeadPipeline ran on the head commit:
	// on MR.SHA itself, or on a merged-results or merge-train commit
	// (refs/merge-requests/<iid>/merge or /train) whose parents include it.
	PipelineIsHead bool
	// Unsettled is true when a push landed while fetching (the merge
	// request and its newest version disagree on the head) even after
	// retrying: the snapshot mixes both sides of the push.
	Unsettled bool
	// MergeMethod is the project's merge method (merge, rebase_merge,
	// ff), "" when it could not be read.
	MergeMethod string
	// AutoRebase is true when the project rebases a merge request behind
	// its target at merge time (automatic_rebase_enabled).
	AutoRebase bool
}

// ID identifies the merge request across projects: "project_id!iid".
func (s *Snapshot) ID() string {
	return strconv.Itoa(s.MR.ProjectID) + "!" + strconv.Itoa(s.MR.IID)
}

// Base returns the API path of the merge request.
func Base(r ref.MR) string {
	return gitlab.Project(r.Project) + "/merge_requests/" + strconv.Itoa(r.IID)
}

const maxDiscussionPages = 20

// Fetch reads the merge request, its approvals, its discussions and its
// versions, in parallel. The four reads are not atomic: when a push lands
// in between (the merge request and its newest version disagree on the
// head), it reads again, up to three times, and else marks the snapshot
// Unsettled.
func Fetch(ctx context.Context, c *gitlab.Client, r ref.MR) (*Snapshot, error) {
	var s *Snapshot
	for attempt := 0; attempt < 3; attempt++ {
		var err error
		if s, err = fetchOnce(ctx, c, r); err != nil {
			return nil, err
		}
		if len(s.Versions) == 0 || s.Versions[0].HeadCommitSHA == s.MR.SHA {
			s.Unsettled = false
			break
		}
		s.Unsettled = true
	}
	isHead, err := PipelineIsHead(ctx, c, s.MR)
	if err != nil {
		return nil, err
	}
	s.PipelineIsHead = isHead
	ps, err := projectSettings(ctx, c, s.MR.ProjectID)
	if err != nil {
		return nil, err
	}
	s.MergeMethod, s.AutoRebase = ps.MergeMethod, ps.AutoRebase
	return s, nil
}

// settings caches the merge settings of each project: they hardly ever
// change, and every look at a merge request needs them.
var settings sync.Map

// mergeSettings are the settings of a project that say whether a merge
// request behind its target can be merged.
type mergeSettings struct {
	MergeMethod string `json:"merge_method"`
	AutoRebase  bool   `json:"automatic_rebase_enabled"`
}

// projectSettings returns the merge settings of a project. A project that
// cannot be read gives none (and is asked again next time); a transient
// error, a rejected token or a cancelled context is returned, so that
// such a look does not drop behind_ff and read as the blockers clearing.
func projectSettings(ctx context.Context, c *gitlab.Client, projectID int) (mergeSettings, error) {
	key := c.Host.Name + "/" + strconv.Itoa(projectID)
	if m, ok := settings.Load(key); ok {
		return m.(mergeSettings), nil
	}
	var p mergeSettings
	if err := c.Get(ctx, "projects/"+strconv.Itoa(projectID), nil, &p); err != nil {
		if gitlab.IsTransient(err) || gitlab.IsStatus(err, http.StatusUnauthorized) || ctx.Err() != nil {
			return mergeSettings{}, err
		}
		return mergeSettings{}, nil
	}
	settings.Store(key, p)
	return p, nil
}

// Blockers are the merge checks that fail for a reason only the author
// can fix, in this order:
//
//	behind_ff    the target branch moved and the project only merges
//	             fast-forward (ff, rebase_merge) without automatic rebase:
//	             "Fast forward merge is not possible. Please rebase."
//	conflict     the changes conflict with the target branch
//	need_rebase  GitLab's detailed_merge_status says so (only without
//	             behind_ff, which says the same)
//
// GitLab's detailed_merge_status names only the first failing check
// (not_approved hides need_rebase), hence the first two; need_rebase is
// left out next to behind_ff, else an approval (not_approved giving way
// to need_rebase) would read as the blockers changing. Nil unless the
// merge request is open.
func (s *Snapshot) Blockers() []string {
	m := s.MR
	if m.State != "opened" {
		return nil
	}
	var out []string
	behind := (s.MergeMethod == "ff" || s.MergeMethod == "rebase_merge") && !s.AutoRebase && m.DivergedCommitsCount != nil && *m.DivergedCommitsCount > 0
	if behind {
		out = append(out, "behind_ff")
	}
	if m.HasConflicts || m.DetailedMergeStatus == "conflict" {
		out = append(out, "conflict")
	}
	if m.DetailedMergeStatus == "need_rebase" && !behind {
		out = append(out, "need_rebase")
	}
	return out
}

// behindSince caches BehindSince: the oldest commit the merge request
// lacks stays the same while it stays behind.
var behindSince sync.Map

// BehindSince is about when the merge request fell behind its target
// branch: when the oldest commit of the target that it lacks was
// committed. That is not when the commit reached the target (GitLab has
// no cheap way to tell), but it stays the same while the merge request
// stays behind. Zero when it is not behind, or that cannot be told.
func BehindSince(ctx context.Context, c *gitlab.Client, s *Snapshot) (time.Time, error) {
	n := s.MR.DivergedCommitsCount
	if n == nil || *n <= 0 || len(s.Versions) == 0 || s.Versions[0].BaseCommitSHA == "" {
		return time.Time{}, nil
	}
	base := s.Versions[0].BaseCommitSHA
	key := c.Host.Name + "/" + strconv.Itoa(s.MR.ProjectID) + "/" + base + "/" + s.MR.TargetBranch + "/" + strconv.Itoa(*n)
	if t, ok := behindSince.Load(key); ok {
		return t.(time.Time), nil
	}
	// Newest first: page n of one commit each is the oldest.
	var commits []gitlab.Commit
	q := url.Values{"ref_name": {base + ".." + s.MR.TargetBranch}, "per_page": {"1"}, "page": {strconv.Itoa(*n)}}
	if err := c.Get(ctx, "projects/"+strconv.Itoa(s.MR.ProjectID)+"/repository/commits", q, &commits); err != nil {
		if gitlab.IsTransient(err) || ctx.Err() != nil {
			return time.Time{}, err
		}
		return time.Time{}, nil
	}
	var t time.Time
	if len(commits) > 0 {
		t = commits[0].CommittedDate
	}
	behindSince.Store(key, t)
	return t, nil
}

// mergeParents caches the parents of merged-results commits, which never
// change.
var mergeParents sync.Map

func PipelineIsHead(ctx context.Context, c *gitlab.Client, m gitlab.MergeRequest) (bool, error) {
	hp := m.HeadPipeline
	if hp == nil {
		return false, nil
	}
	if hp.SHA == m.SHA {
		return true, nil
	}
	prefix := "refs/merge-requests/" + strconv.Itoa(m.IID) + "/"
	if hp.Ref != prefix+"merge" && hp.Ref != prefix+"train" {
		return false, nil
	}
	key := c.Host.Name + "/" + strconv.Itoa(m.ProjectID) + "/" + hp.SHA
	parents, ok := mergeParents.Load(key)
	if !ok {
		var commit struct {
			ParentIDs []string `json:"parent_ids"`
		}
		err := c.Get(ctx, "projects/"+strconv.Itoa(m.ProjectID)+"/repository/commits/"+hp.SHA, nil, &commit)
		if gitlab.IsStatus(err, 404) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		parents = commit.ParentIDs
		mergeParents.Store(key, parents)
	}
	return slices.Contains(parents.([]string), m.SHA), nil
}

func fetchOnce(ctx context.Context, c *gitlab.Client, r ref.MR) (*Snapshot, error) {
	s := &Snapshot{Ref: r}
	base := Base(r)
	var wg sync.WaitGroup
	errs := make([]error, 4)
	run := func(i int, f func() error) {
		wg.Add(1)
		go func() { defer wg.Done(); errs[i] = f() }()
	}
	run(0, func() error {
		return c.Get(ctx, base, url.Values{"include_diverged_commits_count": {"true"}}, &s.MR)
	})
	run(1, func() error { return c.Get(ctx, base+"/approvals", nil, &s.Approvals) })
	run(2, func() error {
		var err error
		s.Discussions, s.DiscussionsTruncated, err = gitlab.GetAll[gitlab.Discussion](ctx, c, base+"/discussions", nil, maxDiscussionPages)
		return err
	})
	run(3, func() error {
		return c.Get(ctx, base+"/versions", url.Values{"per_page": {"20"}}, &s.Versions)
	})
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return s, nil
}

// People decides whose notes count as human comments.
type People struct {
	Me     string
	Ignore map[string]bool
}

// Human reports whether u is a person other than me, not a bot and not
// ignored.
func (p People) Human(u gitlab.User) bool {
	return u.Username != p.Me && !gitlab.IsBot(u.Username) && !p.Ignore[u.Username]
}

// ApprovedBy lists who approved.
func (s *Snapshot) ApprovedBy() []string {
	var out []string
	for _, a := range s.Approvals.ApprovedBy {
		out = append(out, a.User.Username)
	}
	return out
}
