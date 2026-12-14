package mr

import (
	"context"
	"slices"
	"testing"
)

func intp(n int) *int { return &n }

func blocked(method string, behind int, conflicts bool, status string) *Snapshot {
	s := snapshot()
	s.MergeMethod = method
	s.MR.DivergedCommitsCount = intp(behind)
	s.MR.HasConflicts = conflicts
	s.MR.DetailedMergeStatus = status
	return s
}

func TestBlockers(t *testing.T) {
	tests := []struct {
		name string
		s    *Snapshot
		want []string
	}{
		{"ff and behind", blocked("ff", 3, false, "not_approved"), []string{"behind_ff"}},
		{"semi-linear and behind", blocked("rebase_merge", 1, false, "mergeable"), []string{"behind_ff"}},
		{"merge commit and behind", blocked("merge", 3, false, "mergeable"), nil},
		{"ff, up to date", blocked("ff", 0, false, "mergeable"), nil},
		{"ff with automatic rebase", func() *Snapshot { s := blocked("ff", 3, false, "mergeable"); s.AutoRebase = true; return s }(), nil},
		{"unknown merge method", blocked("", 3, false, "mergeable"), nil},
		{"conflict", blocked("merge", 3, true, "conflict"), []string{"conflict"}},
		{"everything", blocked("ff", 2, true, "need_rebase"), []string{"behind_ff", "conflict"}},
		{"need_rebase, merge method unknown", blocked("", 2, false, "need_rebase"), []string{"need_rebase"}},
		{"merged", func() *Snapshot { s := blocked("ff", 3, true, "need_rebase"); s.MR.State = "merged"; return s }(), nil},
	}
	for _, tt := range tests {
		if got := tt.s.Blockers(); !slices.Equal(got, tt.want) {
			t.Errorf("%s: Blockers() = %v, want %v", tt.name, got, tt.want)
		}
	}
	s := blocked("ff", 0, false, "mergeable")
	s.MR.DivergedCommitsCount = nil // not asked for
	if got := s.Blockers(); got != nil {
		t.Errorf("no diverged_commits_count: %v", got)
	}
}

func TestMergeChecksEvents(t *testing.T) {
	d := &Differ{People: People{Me: "me"}}
	events := func(prev Cursor, s *Snapshot) []Event {
		t.Helper()
		var out []Event
		all, err := d.Events(context.Background(), prev, s)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range all {
			if e.Kind == "merge_checks" {
				out = append(out, e)
			}
		}
		return out
	}

	clean := blocked("ff", 0, false, "not_approved")
	behind := blocked("ff", 4, false, "not_approved")
	both := blocked("ff", 4, true, "not_approved")

	// Appears: the target branch moved.
	got := events(NewCursor(clean), behind)
	if len(got) != 1 || got[0].Trigger() != "merge_checks" {
		t.Fatalf("appear: %+v", got)
	}
	c := got[0].MergeChecks
	if !c.Blocked || !slices.Equal(c.Why, []string{"behind_ff"}) || c.PreviousWhy != nil || c.MergeMethod != "ff" || *c.Behind != 4 || c.Status != "not_approved" {
		t.Errorf("appear: %+v", c)
	}
	l := Brief(got[0], "g/p!1", "https://mr", 100)
	if l.Kind != "merge_checks" || l.Blocked == nil || !*l.Blocked || !slices.Equal(l.Why, []string{"behind_ff"}) || *l.Behind != 4 || l.Status != "not_approved" || l.URL != "https://mr" {
		t.Errorf("line: %+v", l)
	}

	// An approval turning not_approved into need_rebase: nothing.
	if got := events(NewCursor(behind), blocked("ff", 4, false, "need_rebase")); len(got) != 0 {
		t.Errorf("approved: %+v", got)
	}

	// Unchanged (whatever the count of commits behind): nothing.
	more := blocked("ff", 9, false, "not_approved")
	if got := events(NewCursor(behind), more); len(got) != 0 {
		t.Errorf("unchanged: %+v", got)
	}

	// Changes.
	got = events(NewCursor(behind), both)
	if len(got) != 1 || !slices.Equal(got[0].MergeChecks.Why, []string{"behind_ff", "conflict"}) || !slices.Equal(got[0].MergeChecks.PreviousWhy, []string{"behind_ff"}) {
		t.Errorf("change: %+v", got)
	}

	// Clears: the rebase worked.
	got = events(NewCursor(both), clean)
	if len(got) != 1 || got[0].MergeChecks.Blocked || len(got[0].MergeChecks.Why) != 0 {
		t.Fatalf("clear: %+v", got)
	}
	if l := Brief(got[0], "g/p!1", "https://mr", 100); l.Blocked == nil || *l.Blocked {
		t.Errorf("clear line: %+v", l)
	}

	// A merge clears them too, but the state event says so.
	merged := blocked("ff", 0, false, "")
	merged.MR.State = "merged"
	if got := events(NewCursor(behind), merged); len(got) != 0 {
		t.Errorf("merged: %+v", got)
	}

	// A cursor from before merge_checks (none in it) reports what blocks
	// now, once.
	old := NewCursor(behind)
	old.Blockers = nil
	if got := events(old, behind); len(got) != 1 {
		t.Errorf("old cursor: %+v", got)
	}
}

func TestCursorKeepsBlockers(t *testing.T) {
	s := blocked("ff", 4, true, "not_approved")
	c, err := DecodeCursor(NewCursor(s).Encode())
	if err != nil || !slices.Equal(c.Blockers, []string{"behind_ff", "conflict"}) {
		t.Fatalf("got %+v, %v", c, err)
	}
	// Resuming from the decoded cursor: nothing to report again.
	d := &Differ{People: People{Me: "me"}}
	events, err := d.Events(context.Background(), c, s)
	if err != nil || len(events) != 0 {
		t.Fatalf("events = %v, err = %v", kinds(events), err)
	}
	v := NewView(s, People{Me: "me"}, ViewOptions{})
	if !slices.Equal(v.Blockers, []string{"behind_ff", "conflict"}) || v.MergeMethod != "ff" || *v.Behind != 4 {
		t.Errorf("view: %+v", v)
	}
}

// My own rebase clearing behind_ff is mine: it does not end my wait.
func TestMergeChecksClearedByPushIsThePushers(t *testing.T) {
	s := blocked("ff", 0, false, "not_approved")
	s.Discussions[1].Notes[0].Author.Username = "me" // "added 1 commit"
	prev := Cursor{SHA: "head1", State: "opened", MaxNote: 20, Approvers: []string{"bob"}, Pipeline: "9:failed", Blockers: []string{"behind_ff"}}
	c := fakeCompare(t, map[string]string{"head1..head2": "@@ -1 +1 @@\n-old\n+new\n"})
	d := &Differ{Client: c, People: People{Me: "me"}}
	events, err := d.Events(context.Background(), prev, s)
	if err != nil {
		t.Fatal(err)
	}
	var push, checks *Event
	for i := range events {
		switch events[i].Kind {
		case "push":
			push = &events[i]
		case "merge_checks":
			checks = &events[i]
		}
	}
	if push == nil || checks == nil || !push.Mine || !checks.Mine || checks.By != "me" {
		t.Fatalf("events = %+v", events)
	}
}

// A blocker that appears next to my push is not mine: the target branch
// may have moved meanwhile.
func TestMergeChecksBlockedNextToMyPushIsNotMine(t *testing.T) {
	s := blocked("ff", 2, false, "not_approved")
	s.Discussions[1].Notes[0].Author.Username = "me"
	prev := Cursor{SHA: "head1", State: "opened", MaxNote: 20, Approvers: []string{"bob"}, Pipeline: "9:failed"}
	c := fakeCompare(t, map[string]string{"head1..head2": "@@ -1 +1 @@\n-old\n+new\n"})
	d := &Differ{Client: c, People: People{Me: "me"}}
	events, err := d.Events(context.Background(), prev, s)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if e.Kind == "merge_checks" && (e.Mine || e.By != "" || !e.MergeChecks.Blocked) {
			t.Fatalf("merge_checks = %+v", e)
		}
	}
	if !slices.Contains(kinds(events), "merge_checks") {
		t.Fatalf("no merge_checks in %v", kinds(events))
	}
}
