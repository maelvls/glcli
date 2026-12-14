// Package inbox finds what is waiting on the user across every project of
// a GitLab instance: review requests, replies, pushes on merge requests
// they review, comments and failed pipelines on their own merge requests,
// and their pending to-do items.
package inbox

import (
	"context"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/maelvls/glcli/internal/gitlab"
	"github.com/maelvls/glcli/internal/mr"
	"github.com/maelvls/glcli/internal/ref"
)

// Item is one thing that may wait on the user.
type Item struct {
	// Kind is review (I am a reviewer), authored (I opened it) or todo
	// (a to-do item about something else).
	Kind string `json:"kind"`
	// Reasons say why it waits on me: review_requested, new_commits,
	// new_replies (in my threads, or mentioning me), new_comments (on my
	// merge request), pipeline_failed, needs_rebase (the target branch
	// moved and the project merges fast-forward only or rebased),
	// conflict, ready_to_merge, and
	// todo:<action> (todo:mentioned, todo:directly_addressed, ...).
	Reasons []string `json:"reasons,omitempty"`
	Ref     string   `json:"ref"`
	Title   string   `json:"title"`
	URL     string   `json:"url"`
	Author  string   `json:"author,omitempty"`
	// At is when the newest reason happened.
	At           time.Time `json:"at"`
	Draft        bool      `json:"draft,omitempty"`
	ApprovedByMe bool      `json:"approved_by_me,omitempty"`
	Unresolved   int       `json:"unresolved_threads,omitempty"`
	Pipeline     string    `json:"pipeline,omitempty"`
	MergeStatus  string    `json:"merge_status,omitempty"`
	TodoIDs      []int     `json:"todo_ids,omitempty"`
	// Body is the text of the to-do item (the comment that mentioned me).
	Body string `json:"body,omitempty"`
	// myLast is my last comment, approval or push on the merge request:
	// a to-do item older than that is stale.
	myLast time.Time
}

// Waiting reports whether the item needs the user.
func (it Item) Waiting() bool { return len(it.Reasons) > 0 }

// Roles select the sources.
type Roles struct{ Review, Authored, Todo bool }

// Options tune Collect.
type Options struct {
	Host         string
	People       mr.People
	Roles        Roles
	MaxBodyChars int
}

// Result is what Collect found.
type Result struct {
	Items    []Item
	Warnings []string
	// Unread are the URLs of the merge requests that could not be read
	// (each has a warning): their to-do items, if any, are listed alone.
	Unread []string
}

// Collect lists the open merge requests I review or authored, and my
// pending to-do items, with the reasons each waits on me.
func Collect(ctx context.Context, c *gitlab.Client, o Options) (*Result, error) {
	res := &Result{}
	me := o.People.Me
	type mrRole struct {
		m    gitlab.MergeRequest
		kind string
	}
	var mrs []mrRole
	seen := map[int]bool{}
	list := func(kind string, q url.Values) error {
		q.Set("state", "opened")
		q.Set("scope", "all")
		items, truncated, err := gitlab.GetAll[gitlab.MergeRequest](ctx, c, "merge_requests", q, 3)
		if err != nil {
			return err
		}
		if truncated {
			res.Warnings = append(res.Warnings, "more than 300 "+kind+" merge requests: only the 300 most recent were looked at")
		}
		for _, m := range items {
			if !seen[m.ID] {
				seen[m.ID] = true
				k := kind
				if m.Author.Username == me {
					k = "authored" // also my own reviewer: still my merge request
				}
				mrs = append(mrs, mrRole{m, k})
			}
		}
		return nil
	}
	if o.Roles.Review {
		if err := list("review", url.Values{"reviewer_username": {me}}); err != nil {
			return nil, err
		}
	}
	if o.Roles.Authored {
		if err := list("authored", url.Values{"author_username": {me}}); err != nil {
			return nil, err
		}
	}

	// Asked at most once, and only if a merge request needs the answer.
	trusted := sync.OnceValue(func() bool { return patchIDsTrusted(ctx, c) })
	items := make([]Item, len(mrs))
	errs := make([]error, len(mrs))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 6)
	for i, x := range mrs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			project := projectOf(x.m)
			// Merge checks only matter on my own merge requests.
			s, err := mr.FetchWith(ctx, c, ref.MR{Host: o.Host, Project: project, IID: x.m.IID}, mr.FetchOptions{NoChecks: x.kind == "review"})
			if err != nil {
				errs[i] = err
				return
			}
			if x.kind == "review" {
				items[i] = reviewItemWith(s, o.People, trusted)
			} else {
				items[i] = authoredItem(s, o.People)
				if err := addBehind(ctx, c, s, &items[i]); err != nil {
					errs[i] = err
					return
				}
			}
		}()
	}
	wg.Wait()
	byURL := map[string]int{}
	for i, err := range errs {
		if err != nil {
			res.Warnings = append(res.Warnings, mrs[i].m.WebURL+": "+err.Error())
			res.Unread = append(res.Unread, mrs[i].m.WebURL)
			continue
		}
		byURL[items[i].URL] = len(res.Items)
		res.Items = append(res.Items, items[i])
	}

	if o.Roles.Todo {
		todos, truncated, err := gitlab.GetAll[gitlab.Todo](ctx, c, "todos", url.Values{"state": {"pending"}}, 2)
		if err != nil {
			return nil, err
		}
		if truncated {
			res.Warnings = append(res.Warnings, "more than 200 pending to-do items: only the 200 most recent were looked at")
		}
		for _, t := range todos {
			reason := "todo:" + t.ActionName
			target := stripFragment(firstNonEmpty(t.Target.WebURL, t.TargetURL))
			if i, ok := byURL[target]; ok {
				it := &res.Items[i]
				it.TodoIDs = append(it.TodoIDs, t.ID)
				if it.Kind != "todo" && !t.CreatedAt.After(it.myLast) {
					continue // I acted on the merge request since: stale
				}
				// Without a reason, the item is dated from its last
				// update, which is not something that waits on me.
				noReason := len(it.Reasons) == 0
				if !slices.Contains(it.Reasons, reason) {
					it.Reasons = append(it.Reasons, reason)
				}
				if noReason || t.CreatedAt.After(it.At) {
					it.At = t.CreatedAt
				}
				if it.Body == "" && t.ActionName != "review_requested" {
					it.Body = mr.Truncate(t.Body, o.MaxBodyChars)
				}
				continue
			}
			sep := "#"
			if t.TargetType == "MergeRequest" {
				sep = "!"
			}
			byURL[target] = len(res.Items)
			res.Items = append(res.Items, Item{
				Kind:    "todo",
				Reasons: []string{reason},
				Ref:     t.Project.PathWithNamespace + sep + strconv.Itoa(t.Target.IID),
				Title:   t.Target.Title,
				URL:     target,
				Author:  t.Author.Username,
				At:      t.CreatedAt,
				Draft:   t.Target.Draft,
				TodoIDs: []int{t.ID},
				Body:    mr.Truncate(t.Body, o.MaxBodyChars),
			})
		}
	}
	sort.SliceStable(res.Items, func(i, j int) bool { return res.Items[i].At.After(res.Items[j].At) })
	return res, nil
}

func projectOf(m gitlab.MergeRequest) string {
	if full := m.References.Full; full != "" {
		if p, _, ok := strings.Cut(full, "!"); ok {
			return p
		}
	}
	_, p := ref.ParseProject(m.WebURL)
	return p
}

func stripFragment(u string) string {
	u, _, _ = strings.Cut(u, "#")
	return u
}

// activity is what I and others did on a merge request, from its notes.
type activity struct {
	myLast      time.Time // my last comment, approval or push
	reviewReqAt time.Time // last "requested review from @me"
	repliesAt   time.Time // last human reply in my threads, or mention
	commentsAt  time.Time // last human comment by someone else
	approvedAt  time.Time // last approval, by anyone
	pushedAt    time.Time
}

func analyse(s *mr.Snapshot, p mr.People) activity {
	var a activity
	me := p.Me
	if len(s.Versions) > 0 {
		a.pushedAt = s.Versions[0].CreatedAt
	}
	for _, d := range s.Discussions {
		for _, n := range d.Notes {
			if n.Author.Username == me && (!n.System || strings.HasPrefix(n.Body, "approved this merge request") || mr.IsPushNote(n)) {
				a.myLast = later(a.myLast, n.CreatedAt)
			}
			if n.System && strings.HasPrefix(n.Body, "approved this merge request") {
				a.approvedAt = later(a.approvedAt, n.CreatedAt)
			}
			if n.System && strings.Contains(n.Body, "requested review from") && mentions(n.Body, me) {
				a.reviewReqAt = later(a.reviewReqAt, n.CreatedAt)
			}
		}
	}
	for _, d := range s.Discussions {
		inMine := false
		for _, n := range d.Notes {
			if !n.System && n.Author.Username == me {
				inMine = true
			}
		}
		for _, n := range d.Notes {
			if n.System || !p.Human(n.Author) {
				continue
			}
			a.commentsAt = later(a.commentsAt, n.CreatedAt)
			if (inMine || mentions(n.Body, me)) && n.CreatedAt.After(a.myLast) {
				a.repliesAt = later(a.repliesAt, n.CreatedAt)
			}
		}
	}
	return a
}

// reviewItem is reviewItemWith on a GitLab whose patch IDs are not
// trusted: every push after my last action counts as new commits.
func reviewItem(s *mr.Snapshot, p mr.People) Item {
	return reviewItemWith(s, p, func() bool { return false })
}

// reviewItemWith tells a rebase from a change with GitLab's patch IDs
// when trusted says they can be (see patchIDsTrusted). trusted is only
// asked when its answer matters.
func reviewItemWith(s *mr.Snapshot, p mr.People, trusted func() bool) Item {
	it := base(s, "review", p)
	a := analyse(s, p)
	it.myLast = a.myLast
	switch {
	case a.reviewReqAt.After(a.myLast):
		it.add("review_requested", a.reviewReqAt)
	case a.myLast.IsZero() && !it.ApprovedByMe:
		it.add("review_requested", s.MR.CreatedAt)
	case !it.ApprovedByMe && a.pushedAt.After(a.myLast):
		if at, unseen := unseenPush(s, p.Me, a, trusted); unseen {
			it.add("new_commits", at)
		}
	}
	if !a.repliesAt.IsZero() {
		it.add("new_replies", a.repliesAt)
	}
	return it
}

// patchIDsTrusted reports whether the patch IDs of this GitLab tell a
// rebase from a change. Before 18.2 they could be computed with
// git patch-id --stable, which ignores whitespace: re-indenting a block
// kept the patch ID. Any doubt (the version cannot be asked, or read) is
// false, and never an error.
func patchIDsTrusted(ctx context.Context, c *gitlab.Client) bool {
	// Every merge request that needs the answer waits for it: a GitLab
	// slow to give its version must not make the inbox time out.
	ctx, cancel := context.WithTimeout(ctx, versionTimeout)
	defer cancel()
	major, minor, err := gitlab.ServerVersion(ctx, c)
	return err == nil && (major > 18 || major == 18 && minor >= 2)
}

// versionTimeout is how long GitLab is given to say its version. A
// variable for the tests.
var versionTimeout = 5 * time.Second

// unseenPush reports whether the pushes since my last action left me
// something to look at, and since when. They did not when the diff
// version I last saw and the newest one have the same patch ID, as
// computed by GitLab. Any doubt keeps them, dated like any push: a push
// landed while fetching, notes are missing, a patch ID is missing or not
// trusted, my last action is older than every version fetched.
//
// The caller has checked that I am not among the approvers.
func unseenPush(s *mr.Snapshot, me string, a activity, trusted func() bool) (at time.Time, unseen bool) {
	if s.Unsettled || s.DiscussionsTruncated || len(s.Versions) == 0 || s.Versions[0].PatchIDSHA == "" {
		return a.pushedAt, true
	}
	newest := s.Versions[0]
	// Versions are newest first: the first one not after my last action
	// is the one I saw.
	seen := slices.IndexFunc(s.Versions, func(v gitlab.Version) bool { return !v.CreatedAt.After(a.myLast) })
	same := seen >= 0 && s.Versions[seen].PatchIDSHA == newest.PatchIDSHA
	// The changes arrived with the oldest of the pushes since my last
	// action that all have the newest patch ID. The rebases that followed
	// must not move the date, or inbox wait would fire for each of them.
	first := 0
	for i := 1; i < len(s.Versions) && s.Versions[i].PatchIDSHA == newest.PatchIDSHA && s.Versions[i].CreatedAt.After(a.myLast); i++ {
		first = i
	}
	if (!same && first == 0) || !trusted() {
		return a.pushedAt, true
	}
	at = s.Versions[first].CreatedAt
	if !same {
		return at, true
	}
	// The changes are the ones I saw: only a doubt keeps the push. With
	// both doubts, the later date: the push that took my approval away,
	// or the retarget.
	retargeted, approvalGone := doubts(s, me, a.myLast)
	if retargeted.IsZero() && !approvalGone {
		return time.Time{}, false
	}
	return later(at, retargeted), true
}

// doubts reads in the system notes what an unchanged patch ID does not
// say: when the merge request was last retargeted since my last action
// (the same changes now go to another branch), and whether GitLab took my
// approval away.
func doubts(s *mr.Snapshot, me string, myLast time.Time) (retargeted time.Time, approvalGone bool) {
	var approved, withdrawn, rerequested time.Time
	for _, d := range s.Discussions {
		for _, n := range d.Notes {
			if !n.System {
				continue
			}
			if n.CreatedAt.After(myLast) && (strings.HasPrefix(n.Body, "changed target branch") || strings.Contains(n.Body, "This merge request now targets")) {
				retargeted = later(retargeted, n.CreatedAt)
			}
			// Requesting my review again removes my approval, without a note.
			if !n.CreatedAt.After(myLast) && strings.Contains(n.Body, "requested review from") && mentions(n.Body, me) {
				rerequested = later(rerequested, n.CreatedAt)
			}
			if n.Author.Username != me {
				continue
			}
			switch {
			case strings.HasPrefix(n.Body, "approved this merge request"):
				approved = later(approved, n.CreatedAt)
			case strings.HasPrefix(n.Body, "unapproved this merge request"), strings.HasPrefix(n.Body, "requested changes"):
				withdrawn = later(withdrawn, n.CreatedAt) // requesting changes removes my approval too
			}
		}
	}
	if approved.IsZero() || withdrawn.After(approved) {
		return retargeted, false
	}
	// I approved and did not take it back, yet I am not among the
	// approvers: GitLab removed my approval. I know it if, between my
	// approval and my last action, my review was requested again or a
	// push changed the patch I approved: I acted since without it.
	if rerequested.After(approved) {
		return retargeted, false
	}
	i := slices.IndexFunc(s.Versions, func(v gitlab.Version) bool { return !v.CreatedAt.After(approved) })
	if i < 0 || s.Versions[i].PatchIDSHA == "" {
		return retargeted, true // what I approved is not known
	}
	knew := slices.ContainsFunc(s.Versions, func(v gitlab.Version) bool {
		return v.CreatedAt.After(approved) && !v.CreatedAt.After(myLast) && v.PatchIDSHA != "" && v.PatchIDSHA != s.Versions[i].PatchIDSHA
	})
	return retargeted, !knew
}

func authoredItem(s *mr.Snapshot, p mr.People) Item {
	it := base(s, "authored", p)
	a := analyse(s, p)
	it.myLast = a.myLast
	if a.commentsAt.After(a.myLast) {
		it.add("new_comments", a.commentsAt)
	}
	if hp := s.MR.HeadPipeline; hp != nil && hp.Status == "failed" && s.PipelineIsHead {
		it.add("pipeline_failed", hp.UpdatedAt)
	}
	if s.MR.DetailedMergeStatus == "mergeable" && !s.MR.Draft {
		// When it became mergeable: the last approval or the head
		// pipeline finishing, not updated_at, which any edit bumps.
		at := a.approvedAt
		if hp := s.MR.HeadPipeline; hp != nil && s.PipelineIsHead {
			at = later(at, hp.UpdatedAt)
		}
		if at.IsZero() {
			at = s.MR.UpdatedAt
		}
		it.add("ready_to_merge", at)
	}
	return it
}

// addBehind adds needs_rebase and conflict to an authored item whose
// merge request, not a draft, is blocked by NEED_REBASE or CONFLICT. Its "at" is when
// the target branch first moved past the merge request (the oldest commit
// of the target branch that the merge request lacks), so that it stays
// put while the target branch goes on moving.
func addBehind(ctx context.Context, c *gitlab.Client, s *mr.Snapshot, it *Item) error {
	if s.MR.Draft {
		return nil // not trying to merge yet, as for ready_to_merge
	}
	failing, _ := s.Blocked()
	var reasons []string
	if slices.Contains(failing, "NEED_REBASE") {
		reasons = append(reasons, "needs_rebase")
	}
	if slices.Contains(failing, "CONFLICT") {
		reasons = append(reasons, "conflict")
	}
	if len(reasons) == 0 {
		return nil
	}
	at, err := behindSince(ctx, c, s)
	if err != nil {
		return err
	}
	for _, r := range reasons {
		it.add(r, at)
	}
	return nil
}

// behindSince is the commit date of the oldest commit of the target
// branch that is not in the merge request's base, or else when the merge
// request was last updated.
func behindSince(ctx context.Context, c *gitlab.Client, s *mr.Snapshot) (time.Time, error) {
	if len(s.Versions) > 0 && s.Versions[0].BaseCommitSHA != "" {
		// first_parent: the commits that landed on the target branch (a
		// merge commit dates the merge), not those of the branches merged
		// into it, which can be much older.
		q := url.Values{"ref_name": {s.Versions[0].BaseCommitSHA + ".." + s.MR.TargetBranch}, "first_parent": {"true"}}
		type commit struct {
			CommittedDate time.Time `json:"committed_date"`
		}
		commits, truncated, err := gitlab.GetAll[commit](ctx, c, "projects/"+strconv.Itoa(s.MR.ProjectID)+"/repository/commits", q, 3)
		if err != nil && !gitlab.IsStatus(err, 404) {
			return time.Time{}, err
		}
		if truncated {
			// More than 300 behind: the oldest of the newest 300 would move
			// with the target branch. The base commit's date is a little
			// earlier than the truth, but it stays put.
			var b commit
			err := c.Get(ctx, "projects/"+strconv.Itoa(s.MR.ProjectID)+"/repository/commits/"+s.Versions[0].BaseCommitSHA, nil, &b)
			if err != nil && !gitlab.IsStatus(err, 404) {
				return time.Time{}, err
			}
			if !b.CommittedDate.IsZero() {
				return b.CommittedDate, nil
			}
		}
		var oldest time.Time
		for _, cm := range commits {
			if oldest.IsZero() || cm.CommittedDate.Before(oldest) {
				oldest = cm.CommittedDate
			}
		}
		if !oldest.IsZero() {
			return oldest, nil
		}
	}
	return s.MR.UpdatedAt, nil
}

func base(s *mr.Snapshot, kind string, p mr.People) Item {
	v := mr.NewView(s, p, mr.ViewOptions{})
	it := Item{
		Kind:         kind,
		Ref:          v.Ref,
		Title:        v.Title,
		URL:          v.URL,
		Author:       v.Author,
		At:           v.UpdatedAt,
		Draft:        v.Draft,
		ApprovedByMe: v.Approvals.ApprovedByMe,
		Unresolved:   v.Threads.Unresolved,
		MergeStatus:  v.MergeStatus,
	}
	if v.Pipeline != nil {
		it.Pipeline = v.Pipeline.Status
	}
	return it
}

func (it *Item) add(reason string, at time.Time) {
	if len(it.Reasons) == 0 || at.After(it.At) {
		it.At = at
	}
	it.Reasons = append(it.Reasons, reason)
}

// mentions reports whether body mentions @user: not @username, but
// "@user." at the end of a sentence counts. Case is ignored, as GitLab
// does for usernames: "@Mael.Valais" mentions mael.valais.
func mentions(body, user string) bool {
	tag := "@" + user
	for from := 0; ; {
		i := indexFoldASCII(body[from:], tag)
		if i < 0 {
			return false
		}
		end := from + i + len(tag)
		if end == len(body) || !isUsernameChar(body[end]) ||
			(body[end] == '.' && (end+1 == len(body) || !isUsernameChar(body[end+1]))) {
			return true
		}
		from = end
	}
}

// indexFoldASCII is strings.Index ignoring the case of ASCII letters
// only: GitLab usernames are ASCII, and Unicode case folding would also
// read the Kelvin sign as "k" and "İ" as "i".
func indexFoldASCII(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		j := 0
		for j < len(sub) && lowerASCII(s[i+j]) == lowerASCII(sub[j]) {
			j++
		}
		if j == len(sub) {
			return i
		}
	}
	return -1
}

func lowerASCII(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + 'a' - 'A'
	}
	return b
}

func isUsernameChar(b byte) bool {
	return b == '_' || b == '-' || b == '.' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}
