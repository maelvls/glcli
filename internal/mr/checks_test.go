package mr

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/maelvls/glcli/internal/config"
	"github.com/maelvls/glcli/internal/gitlab"
	"github.com/maelvls/glcli/internal/ref"
)

func checks(failing ...string) []MergeCheck {
	out := []MergeCheck{{Identifier: "NOT_OPEN", Status: "SUCCESS"}, {Identifier: "TITLE_REGEX", Status: "INACTIVE"}}
	for _, id := range failing {
		out = append(out, MergeCheck{Identifier: id, Status: "FAILED"})
	}
	return out
}

func TestMergeChecksEvent(t *testing.T) {
	s := snapshot()
	s.Checks, s.ChecksFrom = checks("NOT_APPROVED"), checksGraphQL
	prev := NewCursor(s)
	if !prev.Checked || !slices.Equal(prev.Blocked, []string{"NOT_APPROVED"}) {
		t.Fatalf("cursor = %+v", prev)
	}
	d := &Differ{People: People{Me: "me"}}

	// The target branch moved: NEED_REBASE starts failing.
	s.Checks = checks("NOT_APPROVED", "NEED_REBASE")
	events, err := d.Events(context.Background(), prev, s)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Kind != "merge_checks" || events[0].Trigger() != "merge_checks" {
		t.Fatalf("events = %+v", events)
	}
	e := events[0]
	if !slices.Equal(*e.Failing, []string{"NEED_REBASE", "NOT_APPROVED"}) || !slices.Equal(e.Added, []string{"NEED_REBASE"}) || len(e.Cleared) != 0 {
		t.Errorf("event = %+v", e)
	}

	// Everything passes: failing is [], not absent.
	prev = NewCursor(s)
	s.Checks = checks()
	events, _ = d.Events(context.Background(), prev, s)
	if len(events) != 1 {
		t.Fatalf("events = %+v", events)
	}
	b, _ := json.Marshal(Brief(events[0], "g/p!1", "u", 100))
	if !strings.Contains(string(b), `"failing":[]`) || !strings.Contains(string(b), `"cleared":["NEED_REBASE","NOT_APPROVED"]`) || strings.Contains(string(b), `"added"`) {
		t.Errorf("line = %s", b)
	}

	// Still checking: no event, and the cursor keeps the last known set.
	prev = NewCursor(s)
	s.Checks = append(checks("NOT_APPROVED"), MergeCheck{Identifier: "CONFLICT", Status: "CHECKING"})
	if events, _ = d.Events(context.Background(), prev, s); len(events) != 0 {
		t.Errorf("while checking: %+v", events)
	}
	next := NewCursor(s).KeepChecks(prev)
	if !next.Checked || len(next.Blocked) != 0 {
		t.Errorf("kept = %+v", next)
	}

	// A running pipeline (CI_MUST_PASS CHECKING) blocks the merge: it does
	// not hide the other checks for the length of the pipeline.
	s.Checks = append(checks("NEED_REBASE"), MergeCheck{Identifier: "CI_MUST_PASS", Status: "CHECKING"})
	if failing, ok := s.Blocked(); !ok || !slices.Equal(failing, []string{"CI_MUST_PASS", "NEED_REBASE"}) {
		t.Errorf("while CI runs: %v %v", failing, ok)
	}
}

func TestMRWaitBaseline(t *testing.T) {
	// A cursor without merge checks takes them from the first snapshot
	// that knows them.
	s := snapshot()
	s.Checks, s.ChecksFrom = checks("NOT_APPROVED"), checksGraphQL
	prev := NewCursor(s)
	prev.Checked, prev.Blocked = false, nil
	prev = prev.WithChecksOf(s)
	if !prev.Checked || !slices.Equal(prev.Blocked, []string{"NOT_APPROVED"}) {
		t.Errorf("baseline = %+v", prev)
	}
}

func TestMergeChecksNoEventFromOldCursor(t *testing.T) {
	// A cursor from before merge checks (or a state file of an older
	// glcli) must not report every failing check as new.
	s := snapshot()
	s.Checks, s.ChecksFrom = checks("NOT_APPROVED"), checksGraphQL
	prev := NewCursor(s)
	prev.Checked, prev.Blocked = false, nil
	d := &Differ{People: People{Me: "me"}}
	if events, _ := d.Events(context.Background(), prev, s); len(events) != 0 {
		t.Fatalf("events = %+v", events)
	}
	// Nor when the merge request is merged: nothing to merge any more.
	s.MR.State = "merged"
	if _, ok := s.Blocked(); ok {
		t.Error("a merged merge request has no merge checks")
	}
}

func TestRESTChecks(t *testing.T) {
	n := 3
	m := gitlab.MergeRequest{DetailedMergeStatus: "not_approved", HasConflicts: true, DivergedCommitsCount: &n}
	got := restChecks(m, "ff")
	var ids []string
	for _, c := range got {
		ids = append(ids, c.Identifier)
	}
	if !slices.Equal(ids, []string{"CONFLICT", "NEED_REBASE", "NOT_APPROVED"}) {
		t.Errorf("ff: %v", ids)
	}
	if got := restChecks(m, "merge"); len(got) != 2 {
		t.Errorf("merge commits do not need a rebase: %v", got)
	}
	if got := restChecks(gitlab.MergeRequest{DetailedMergeStatus: "ci_still_running"}, "merge"); len(got) != 1 || got[0].Identifier != "CI_MUST_PASS" {
		t.Errorf("ci_still_running: %v", got)
	}
}

func TestFetchChecks(t *testing.T) {
	graphql := `{"data":{"project":{"mergeRequest":{"mergeabilityChecks":[{"identifier":"NEED_REBASE","status":"FAILED"},{"identifier":"CONFLICT","status":"SUCCESS"}]}}}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/graphql":
			var req struct {
				Variables map[string]any `json:"variables"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if r.Method != http.MethodPost || req.Variables["project"] != "g/p" || req.Variables["iid"] != "1" {
				http.Error(w, "bad request", 400)
				return
			}
			fmt.Fprint(w, graphql)
		case strings.HasSuffix(r.URL.Path, "/merge_requests/1"):
			if r.URL.Query().Get("include_diverged_commits_count") != "true" {
				t.Error("diverged_commits_count not asked for")
			}
			fmt.Fprint(w, `{"iid":1,"project_id":7,"state":"opened","sha":"h","detailed_merge_status":"need_rebase","diverged_commits_count":2,"references":{"full":"g/p!1"}}`)
		case strings.HasSuffix(r.URL.Path, "/approvals"):
			fmt.Fprint(w, `{}`)
		case strings.HasSuffix(r.URL.Path, "/projects/7"):
			fmt.Fprint(w, `{"merge_method":"rebase_merge"}`)
		default:
			fmt.Fprint(w, `[]`)
		}
	}))
	defer srv.Close()
	c := gitlab.New(config.Host{Name: "fetch-checks-test", Token: "x"})
	c.BaseURL = srv.URL
	s, err := Fetch(context.Background(), c, ref.MR{Project: "g/p", IID: 1})
	if err != nil {
		t.Fatal(err)
	}
	if failing, ok := s.Blocked(); !ok || !slices.Equal(failing, []string{"NEED_REBASE"}) || s.ChecksFrom != checksGraphQL {
		t.Errorf("graphql: %v %v %s", failing, ok, s.ChecksFrom)
	}
	if v := NewView(s, People{}, ViewOptions{}); *v.DivergedCommitsCount != 2 || len(v.MergeChecks) != 2 {
		t.Errorf("view = %+v", v)
	}

	// An older GitLab without mergeabilityChecks: guessed from REST.
	graphql = `{"errors":[{"message":"Field 'mergeabilityChecks' doesn't exist on type 'MergeRequest'"}]}`
	c = gitlab.New(config.Host{Name: "fetch-checks-test-old", Token: "x"})
	c.BaseURL = srv.URL
	s, err = Fetch(context.Background(), c, ref.MR{Project: "g/p", IID: 1})
	if err != nil {
		t.Fatal(err)
	}
	if failing, ok := s.Blocked(); !ok || !slices.Equal(failing, []string{"NEED_REBASE"}) || s.ChecksFrom != checksREST {
		t.Errorf("rest: %v %v %s", failing, ok, s.ChecksFrom)
	}
}
