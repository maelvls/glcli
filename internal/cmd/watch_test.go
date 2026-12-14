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

// fakeMRWatch serves one merge request to mr watch: looks[i] are the
// GraphQL merge checks of look i; after the last one, the merge request is merged, which ends the watch.
func fakeMRWatch(t *testing.T, looks []string, args ...string) (stdout string) {
	t.Helper()
	t.Setenv("GLCLI_STATE_DIR", t.TempDir())
	for _, env := range []string{"GLCLI_HOST", "GITLAB_HOST", "GLCLI_USER", "GITLAB_TOKEN"} {
		t.Setenv(env, "")
	}
	t.Setenv("GLCLI_TOKEN", "t")
	// Each look reads the merge request and its checks once, in parallel:
	// each has its own count.
	var mrReads, checkReads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch p := r.URL.Path; {
		case p == "/api/v4/user":
			fmt.Fprint(w, `{"username":"me"}`)
		case p == "/api/graphql":
			checks := "[]"
			if n := int(checkReads.Add(1)); n <= len(looks) {
				checks = looks[n-1]
			}
			fmt.Fprintf(w, `{"data":{"project":{"mergeRequest":{"mergeabilityChecks":%s}}}}`, checks)
		case strings.HasSuffix(p, "/merge_requests/1"):
			n := int(mrReads.Add(1))
			state := "opened"
			if n > len(looks) {
				state = "merged"
			}
			fmt.Fprintf(w, `{"iid":1,"project_id":7,"state":%q,"sha":"h","web_url":"u","references":{"full":"g/p!1"}}`, state)
		case strings.HasSuffix(p, "/approvals"):
			fmt.Fprint(w, `{}`)
		case strings.HasSuffix(p, "/versions"):
			fmt.Fprint(w, `[{"id":1,"head_commit_sha":"h","base_commit_sha":"b"}]`)
		default:
			fmt.Fprint(w, `[]`)
		}
	}))
	defer srv.Close()
	var out, stderr bytes.Buffer
	rt := cli.New(&out, &stderr)
	rt.LoadConfig = func() (*config.Config, error) {
		return &config.Config{DefaultHost: "example.com", Hosts: map[string]config.Host{}}, nil
	}
	rt.NewClient = func(h config.Host) *gitlab.Client {
		c := gitlab.New(h)
		c.BaseURL = srv.URL
		return c
	}
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	rt.Now = func() time.Time { now = now.Add(time.Hour); return now }
	if code := run(rt, append([]string{"mr", "watch", "g/p!1"}, args...)); code != 0 {
		t.Fatalf("exit %d; stderr:\n%s", code, stderr.String())
	}
	return out.String()
}

const (
	rebaseFails = `[{"identifier":"NEED_REBASE","status":"FAILED"},{"identifier":"CONFLICT","status":"SUCCESS"}]`
	stillCheck  = `[{"identifier":"NEED_REBASE","status":"CHECKING"}]`
)

func mergeCheckLines(out string) []string {
	var lines []string
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		if strings.Contains(l, `"kind":"merge_checks"`) {
			lines = append(lines, l)
		}
	}
	return lines
}

func TestMRWatchAnnouncesFailingChecksOnce(t *testing.T) {
	for name, looks := range map[string][]string{
		"known at once":        {rebaseFails, rebaseFails},
		"checking, then known": {stillCheck, rebaseFails, rebaseFails},
	} {
		t.Run(name, func(t *testing.T) {
			out := fakeMRWatch(t, looks, "--no-state")
			lines := mergeCheckLines(out)
			if len(lines) != 1 || !strings.Contains(lines[0], `"failing":["NEED_REBASE"],"added":["NEED_REBASE"]`) || strings.Contains(lines[0], `"cleared"`) {
				t.Errorf("merge_checks lines = %q; stdout:\n%s", lines, out)
			}
		})
	}
}

func TestMRWatchDoesNotAnnounceChecks(t *testing.T) {
	// Not asked for.
	if lines := mergeCheckLines(fakeMRWatch(t, []string{rebaseFails, rebaseFails}, "--no-state", "--on", "push,state")); len(lines) != 0 {
		t.Errorf("--on without merge_checks: %q", lines)
	}
	// Resumed from a cursor that already knew them.
	cursor := `eyJtIjoiNyExIiwicyI6ImgiLCJ2IjoxLCJiIjoiYiIsInN0Ijoib3BlbmVkIiwiYyI6dHJ1ZSwiayI6WyJORUVEX1JFQkFTRSJdfQ`
	if lines := mergeCheckLines(fakeMRWatch(t, []string{rebaseFails, rebaseFails}, "--no-state", "--cursor", cursor)); len(lines) != 0 {
		t.Errorf("resumed cursor: %q", lines)
	}
}
