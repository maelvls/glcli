package cmd

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maelvls/glcli/internal/cli"
	"github.com/maelvls/glcli/internal/config"
	"github.com/maelvls/glcli/internal/gitlab"
	"github.com/maelvls/glcli/internal/mr"
	"github.com/maelvls/glcli/internal/state"
)

// A token from the environment makes mr watch read GET /user: when GitLab
// cannot be reached at start, the watch waits, as it does later on.
func TestMRWatchWaitsOutGitLabFailingAtStart(t *testing.T) {
	t.Setenv("GLCLI_STATE_DIR", t.TempDir())
	for _, env := range []string{"GLCLI_HOST", "GITLAB_HOST", "GLCLI_USER", "GITLAB_TOKEN"} {
		t.Setenv(env, "")
	}
	t.Setenv("GLCLI_TOKEN", "t")
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	var stdout, stderr bytes.Buffer
	rt := cli.New(&stdout, &stderr)
	rt.LoadConfig = func() (*config.Config, error) {
		return &config.Config{DefaultHost: "example.com", Hosts: map[string]config.Host{}}, nil
	}
	rt.NewClient = func(h config.Host) *gitlab.Client {
		c := gitlab.New(h)
		c.BaseURL = srv.URL
		return c
	}
	// Each reading of the clock is an hour later: no real sleep.
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	rt.Now = func() time.Time { now = now.Add(time.Hour); return now }

	code := run(rt, []string{"mr", "watch", "g/p!1"})
	if code != 1 || calls.Load() != 2 {
		t.Fatalf("exit %d after %d calls, want 1 after 2 (the 503 waited out, the 401 fatal); stderr:\n%s", code, calls.Load(), stderr.String())
	}
	if !strings.HasPrefix(stdout.String(), `{"kind":"error"`) {
		t.Errorf("no error line on stdout: %q", stdout.String())
	}
}

// fakeMR is a GitLab with one merge request, g/p!1 on an ff project,
// whose look number n (counted on GET of the merge request) answers
// look(n). /user answers "me".
func fakeMR(t *testing.T, look func(n int) (state string, behind int, status int)) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.EscapedPath()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(p, "/user"):
			fmt.Fprint(w, `{"username":"me"}`)
		case strings.HasSuffix(p, "/projects/7"):
			fmt.Fprint(w, `{"id":7,"merge_method":"ff"}`)
		case strings.HasSuffix(p, "/merge_requests/1"):
			state, behind, status := look(int(n.Add(1)))
			if status != 0 {
				w.WriteHeader(status)
				return
			}
			if r.URL.Query().Get("include_diverged_commits_count") != "true" {
				t.Errorf("diverged_commits_count not asked for")
			}
			fmt.Fprintf(w, `{"id":70,"iid":1,"project_id":7,"author":{"username":"me"},"state":%q,"sha":"h1","diverged_commits_count":%d,"detailed_merge_status":"not_approved","web_url":"https://gl/g/p/-/merge_requests/1"}`, state, behind)
		case strings.HasSuffix(p, "/approvals"):
			fmt.Fprint(w, `{}`)
		case strings.HasSuffix(p, "/versions"):
			fmt.Fprint(w, `[{"id":1,"head_commit_sha":"h1","base_commit_sha":"b1"}]`)
		default:
			fmt.Fprint(w, `[]`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

func watchRuntime(srv *httptest.Server, stdout, stderr *bytes.Buffer) *cli.Runtime {
	rt := cli.New(stdout, stderr)
	rt.LoadConfig = func() (*config.Config, error) {
		return &config.Config{DefaultHost: "example.com", Hosts: map[string]config.Host{}}, nil
	}
	rt.NewClient = func(h config.Host) *gitlab.Client {
		c := gitlab.New(h)
		c.BaseURL = srv.URL
		return c
	}
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	rt.Now = func() time.Time { now = now.Add(time.Hour); return now }
	return rt
}

// A merge request behind its ff target is reported once, also across a
// restart, then again when the rebase clears it.
func TestMRWatchMergeChecksResume(t *testing.T) {
	t.Setenv("GLCLI_STATE_DIR", t.TempDir())
	for _, env := range []string{"GLCLI_HOST", "GITLAB_HOST", "GLCLI_USER", "GITLAB_TOKEN"} {
		t.Setenv(env, "")
	}
	t.Setenv("GLCLI_TOKEN", "t")

	// First run: already behind on the first look (printed at once),
	// still behind, then the token is rejected (the watch ends).
	srv, _ := fakeMR(t, func(n int) (string, int, int) {
		if n >= 3 {
			return "", 0, http.StatusUnauthorized
		}
		return "opened", 2, 0
	})
	var stdout, stderr bytes.Buffer
	if code := run(watchRuntime(srv, &stdout, &stderr), []string{"mr", "watch", "g/p!1"}); code != 1 {
		t.Fatalf("exit %d; stderr:\n%s", code, stderr.String())
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], `"kind":"merge_checks"`) || !strings.Contains(lines[0], `"blocked":true`) ||
		!strings.Contains(lines[0], `"why":["behind_ff"]`) || !strings.Contains(lines[0], `"behind":2`) || !strings.Contains(lines[0], `"merge_method":"ff"`) {
		t.Fatalf("first run printed:\n%s", stdout.String())
	}

	// Second run, same command: still behind (not printed again), then
	// rebased (cleared), then merged.
	srv2, _ := fakeMR(t, func(n int) (string, int, int) {
		switch n {
		case 1:
			return "opened", 5, 0
		case 2:
			return "opened", 0, 0
		}
		return "merged", 0, 0
	})
	stdout.Reset()
	if code := run(watchRuntime(srv2, &stdout, &stderr), []string{"mr", "watch", "g/p!1"}); code != 0 {
		t.Fatalf("exit %d; stderr:\n%s", code, stderr.String())
	}
	lines = strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], `"kind":"merge_checks"`) || !strings.Contains(lines[0], `"blocked":false`) ||
		!strings.Contains(lines[1], `"kind":"state"`) {
		t.Fatalf("second run printed:\n%s", stdout.String())
	}
}

// The state file of the same watch before merge_checks joined the default
// --on is picked up: no event is lost on the upgrade.
func TestMRWatchReadsLegacyStateFile(t *testing.T) {
	t.Setenv("GLCLI_STATE_DIR", t.TempDir())
	st := mrWatchState{Ref: "example.com/g/p!1"}
	if ok, err := loadLegacyMRState(st.Ref, []string{"push", "comment", "thread", "approval", "state", "merge_checks"}, false, false, nil, &st); ok || err != nil {
		t.Fatalf("no file yet: %v %v", ok, err)
	}
	path, err := state.Path("mr", st.Ref, "approval,comment,push,state,thread", "false", "")
	if err != nil {
		t.Fatal(err)
	}
	saved := mr.Cursor{SHA: "h1", State: "opened", Blockers: []string{"behind_ff"}}
	if err := state.Save(path, mrWatchState{Ref: st.Ref, Cursor: saved.Encode()}); err != nil {
		t.Fatal(err)
	}
	var got mrWatchState
	if ok, err := loadLegacyMRState(st.Ref, []string{"merge_checks", "state", "push", "comment", "thread", "approval"}, false, false, nil, &got); !ok || err != nil {
		t.Fatalf("legacy file: %v %v %+v", ok, err, got)
	}
	// The blockers it saved were never printed by that watch.
	if c, err := mr.DecodeCursor(got.Cursor); err != nil || c.SHA != "h1" || c.Blockers != nil {
		t.Fatalf("cursor %+v, %v", c, err)
	}
	if ok, _ := loadLegacyMRState(st.Ref, []string{"push", "comment", "thread", "approval", "state"}, false, false, nil, &got); ok {
		t.Error("without merge_checks, there is no older file to read")
	}
	if ok, _ := loadLegacyMRState(st.Ref, mr.DefaultTriggers, true, false, nil, &got); ok {
		t.Error("the default list given in --on is a new watch")
	}
	if onStateKey(mr.DefaultTriggers, false) == onStateKey(mr.DefaultTriggers, true) || onStateKey([]string{"push"}, true) != "push" {
		t.Error("onStateKey")
	}
}

func TestSelectsMergeChecksForTheAuthorByDefault(t *testing.T) {
	e := mr.Event{Kind: "merge_checks"}
	s := &mr.Snapshot{MR: gitlab.MergeRequest{Author: gitlab.User{Username: "bob"}}}
	if selects(mr.DefaultTriggers, false, e, s, "me") {
		t.Error("default --on: someone else's merge request")
	}
	if !selects([]string{"merge_checks"}, true, e, s, "me") {
		t.Error("--on merge_checks: any merge request")
	}
	s.MR.Author.Username = "me"
	if !selects(mr.DefaultTriggers, false, e, s, "me") {
		t.Error("default --on: my merge request")
	}
	if !selects(mr.DefaultTriggers, false, mr.Event{Kind: "approved"}, s, "me") || selects([]string{"push"}, true, e, s, "me") {
		t.Error("other kinds")
	}
}
