package mr

import (
	"strings"
	"testing"
)

func TestBrief(t *testing.T) {
	yes := true
	push := Brief(Event{Kind: "push", SHA: "0123456789abcdef", RebaseOnly: &yes, CompareURL: "cmp", Commits: []CommitView{{Title: "a"}, {Title: "b"}}}, "g/p!1", "mr", 100)
	if push.SHA != "0123456789ab" || push.URL != "cmp" || push.Commits != 2 || push.Commit != "b" || !*push.RebaseOnly {
		t.Errorf("push: %+v", push)
	}
	big := Brief(Event{Kind: "push", SHA: "s", Commits: make([]CommitView, 20), commitCount: 35}, "g/p!1", "mr", 100)
	if big.Commits != 35 {
		t.Errorf("a push of 35 commits says %d", big.Commits)
	}
	c := Brief(Event{Kind: "comment", By: "bob", Comment: &CommentView{DiscussionID: "d1", URL: "note", Body: "hi\nthere " + strings.Repeat("x", 300), InThread: &ThreadRef{Mine: true}}}, "g/p!1", "mr", 50)
	if c.URL != "note" || c.DiscussionID != "d1" || !c.Reply || !c.ThreadMine || !strings.HasPrefix(c.Body, "hi there x") || len([]rune(c.Body)) > 80 {
		t.Errorf("comment: %+v", c)
	}
	s := Brief(Event{Kind: "approved", By: "bob"}, "g/p!1", "mr", 50)
	if s.URL != "mr" || s.By != "bob" {
		t.Errorf("approved: %+v", s)
	}
}
