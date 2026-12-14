package mr

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/maelvls/glcli/internal/config"
	"github.com/maelvls/glcli/internal/gitlab"
	"github.com/maelvls/glcli/internal/ref"
)

// checksServer answers the REST reads of g/p!1 (REST guesses NEED_REBASE
// only) and hands GraphQL requests to graphql.
func checksServer(t *testing.T, graphql func(w http.ResponseWriter, project, token string)) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/graphql":
			var req struct {
				Variables map[string]any `json:"variables"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			project, _ := req.Variables["project"].(string)
			mu.Lock()
			defer mu.Unlock()
			graphql(w, project, r.Header.Get("PRIVATE-TOKEN"))
		case strings.HasSuffix(r.URL.Path, "/merge_requests/1"):
			fmt.Fprint(w, `{"iid":1,"project_id":7,"state":"opened","sha":"h","detailed_merge_status":"need_rebase","diverged_commits_count":2,"references":{"full":"g/p!1"}}`)
		case strings.HasSuffix(r.URL.Path, "/approvals"):
			fmt.Fprint(w, `{}`)
		case strings.HasSuffix(r.URL.Path, "/projects/7"):
			fmt.Fprint(w, `{"merge_method":"rebase_merge"}`)
		default:
			fmt.Fprint(w, `[]`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

const twoFailing = `{"data":{"project":{"mergeRequest":{"mergeabilityChecks":[{"identifier":"NEED_REBASE","status":"FAILED"},{"identifier":"NOT_APPROVED","status":"FAILED"}]}}}}`

func checksClient(srv *httptest.Server, host string) *gitlab.Client {
	c := gitlab.New(config.Host{Name: host, Token: "x"})
	c.BaseURL = srv.URL
	return c
}

// A GraphQL error on a GitLab that gave the checks before is a hiccup:
// the checks are unknown this time, not REST's guess, which a watch would
// read as NOT_APPROVED clearing, then failing again on the next look.
func TestChecksGraphQLHiccup(t *testing.T) {
	answer := twoFailing
	srv := checksServer(t, func(w http.ResponseWriter, _, _ string) { fmt.Fprint(w, answer) })
	c := checksClient(srv, "checks-hiccup-test")
	r := ref.MR{Project: "g/p", IID: 1}
	s, err := Fetch(context.Background(), c, r)
	if err != nil {
		t.Fatal(err)
	}
	prev := NewCursor(s)
	if !slices.Equal(prev.Blocked, []string{"NEED_REBASE", "NOT_APPROVED"}) {
		t.Fatalf("cursor = %+v", prev)
	}

	answer = `{"errors":[{"message":"Internal server error"}]}`
	s, err = Fetch(context.Background(), c, r)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Blocked(); ok || s.ChecksFrom != checksNone || s.ChecksWarning == "" {
		t.Errorf("hiccup: checks from %q, warning %q", s.ChecksFrom, s.ChecksWarning)
	}
	events, err := (&Differ{People: People{Me: "me"}}).Events(context.Background(), prev, s)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 0 {
		t.Errorf("events = %+v", events)
	}
	if next := NewCursor(s).KeepChecks(prev); !slices.Equal(next.Blocked, prev.Blocked) {
		t.Errorf("next cursor = %+v", next)
	}
	// The inbox, which keeps no cursor, takes REST's guess then: it knows
	// NEED_REBASE and CONFLICT.
	if failing, err := BlockedOrGuessed(context.Background(), c, s); err != nil || !slices.Equal(failing, []string{"NEED_REBASE"}) {
		t.Errorf("inbox after a hiccup: %v %v", failing, err)
	}

	// The same error from a GitLab that never gave checks (an older one):
	// REST's guess, as before.
	s, err = Fetch(context.Background(), checksClient(srv, "checks-hiccup-test-old"), r)
	if err != nil {
		t.Fatal(err)
	}
	if s.ChecksFrom != checksREST {
		t.Errorf("older GitLab: checks from %q", s.ChecksFrom)
	}
}

type renewTo struct{ token string }

func (r renewTo) Generation() int { return 0 }
func (r renewTo) Renew(h config.Host, _ int) (config.Host, bool, error) {
	if r.token == "" {
		return config.Host{}, false, nil
	}
	h.Token = r.token
	return h, true, nil
}

// GraphQL refusing a token that REST takes (HTTP 401 that no renewed
// token fixes, or 403): REST's guess with a warning, not a failure.
func TestChecksGraphQLRefused(t *testing.T) {
	for _, status := range []int{401, 403} {
		srv := checksServer(t, func(w http.ResponseWriter, _, token string) {
			if token == "renewed" {
				fmt.Fprint(w, twoFailing)
				return
			}
			http.Error(w, `{"message":"refused"}`, status)
		})
		host := fmt.Sprintf("checks-refused-test-%d", status)
		for _, r := range []ref.MR{{Project: "g/p", IID: 1}, {Project: "7", IID: 1}} {
			c := checksClient(srv, host)
			c.Renewer = renewTo{}
			s, err := Fetch(context.Background(), c, r)
			if err != nil {
				t.Fatalf("%d %s: %v", status, r.Project, err)
			}
			if failing, ok := s.Blocked(); !ok || !slices.Equal(failing, []string{"NEED_REBASE"}) || s.ChecksFrom != checksREST || !strings.Contains(s.ChecksWarning, fmt.Sprint(status)) {
				t.Errorf("%d %s: %v %v %q %q", status, r.Project, failing, ok, s.ChecksFrom, s.ChecksWarning)
			}
			// What the inbox reads.
			s.Checks, s.ChecksFrom = nil, checksNone
			if err := FetchChecks(context.Background(), c, s); err != nil || s.ChecksFrom != checksREST {
				t.Errorf("%d FetchChecks: %v %q", status, err, s.ChecksFrom)
			}
		}
	}

	// A 401 that a renewed token fixes: the checks come from GraphQL.
	srv := checksServer(t, func(w http.ResponseWriter, _, token string) {
		if token == "renewed" {
			fmt.Fprint(w, twoFailing)
			return
		}
		http.Error(w, `{"message":"401 Unauthorized"}`, 401)
	})
	c := checksClient(srv, "checks-refused-test-renewed")
	c.Renewer = renewTo{token: "renewed"}
	s, err := Fetch(context.Background(), c, ref.MR{Project: "g/p", IID: 1})
	if err != nil || s.ChecksFrom != checksGraphQL || s.ChecksWarning != "" {
		t.Errorf("renewed: %v %q %q", err, s.ChecksFrom, s.ChecksWarning)
	}
}

// GraphQL does not follow the redirect of a renamed or moved project, as
// REST does: the checks are asked for again at the current path.
func TestChecksRenamedProject(t *testing.T) {
	var asked []string
	srv := checksServer(t, func(w http.ResponseWriter, project, _ string) {
		asked = append(asked, project)
		if project != "g/p" {
			fmt.Fprint(w, `{"data":{"project":null}}`)
			return
		}
		fmt.Fprint(w, twoFailing)
	})
	c := checksClient(srv, "checks-renamed-test")
	s, err := Fetch(context.Background(), c, ref.MR{Project: "old/p", IID: 1})
	if err != nil {
		t.Fatal(err)
	}
	if failing, ok := s.Blocked(); !ok || !slices.Equal(failing, []string{"NEED_REBASE", "NOT_APPROVED"}) || s.ChecksFrom != checksGraphQL {
		t.Errorf("renamed: %v %v %q (asked %v)", failing, ok, s.ChecksFrom, asked)
	}

	// Not asked twice when the path is the current one, whatever its case.
	asked = nil
	if _, err := Fetch(context.Background(), c, ref.MR{Project: "G/P", IID: 1}); err != nil {
		t.Fatal(err)
	}
	if len(asked) != 1 {
		t.Errorf("asked %v", asked)
	}
}
