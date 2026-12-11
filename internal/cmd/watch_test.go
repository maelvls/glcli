package cmd

import (
	"bytes"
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
