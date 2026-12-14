package mr

import (
	"strings"
	"time"
)

// OneLine joins the lines of s with spaces and squeezes the blanks.
func OneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// Line is an event cut down to a notification.
type Line struct {
	Kind string     `json:"kind"`
	Ref  string     `json:"ref"`
	At   *time.Time `json:"at,omitempty"`
	By   string     `json:"by,omitempty"`
	Mine bool       `json:"mine,omitempty"`
	// push
	SHA        string `json:"sha,omitempty"`
	RebaseOnly *bool  `json:"rebase_only,omitempty"`
	Commits    int    `json:"commits,omitempty"`
	Commit     string `json:"commit,omitempty"` // title of the newest commit
	// comment, resolved, unresolved
	DiscussionID string `json:"discussion_id,omitempty"`
	Reply        bool   `json:"reply,omitempty"`
	ThreadMine   bool   `json:"thread_mine,omitempty"`
	File         string `json:"file,omitempty"`
	Line         int    `json:"line,omitempty"`
	Body         string `json:"body,omitempty"`
	// state
	State string `json:"state,omitempty"`
	// pipeline, merge_checks (GitLab's detailed_merge_status)
	Status string `json:"status,omitempty"`
	// merge_checks: blocked is false when the checks cleared (why empty)
	Blocked     *bool    `json:"blocked,omitempty"`
	Why         []string `json:"why,omitempty"`
	MergeMethod string   `json:"merge_method,omitempty"`
	Behind      *int     `json:"behind,omitempty"`
	URL         string   `json:"url"`
}

// Brief cuts an event down to a notification: comment bodies are cut
// after maxChars runes. mrURL is the URL of the merge request, for the
// events without a URL of their own.
func Brief(e Event, ref, mrURL string, maxChars int) Line {
	l := Line{Kind: e.Kind, Ref: ref, At: e.At, By: e.By, Mine: e.Mine, URL: mrURL}
	switch e.Kind {
	case "push":
		l.SHA, l.RebaseOnly, l.Commits = short(e.SHA), e.RebaseOnly, max(e.commitCount, len(e.Commits))
		if n := len(e.Commits); n > 0 {
			l.Commit = Truncate(OneLine(e.Commits[n-1].Title), maxChars)
		}
		if e.CompareURL != "" {
			l.URL = e.CompareURL
		}
	case "comment":
		if c := e.Comment; c != nil {
			l.DiscussionID, l.File, l.Line, l.URL = c.DiscussionID, c.File, c.Line, c.URL
			l.Body = Truncate(OneLine(c.Body), maxChars)
			if c.InThread != nil {
				l.Reply, l.ThreadMine = true, c.InThread.Mine
			}
		}
	case "resolved", "unresolved":
		if t := e.Thread; t != nil {
			l.DiscussionID, l.ThreadMine, l.File, l.Line, l.URL = t.DiscussionID, t.Mine, t.File, t.Line, t.URL
			l.Body = Truncate(OneLine(t.FirstNote), maxChars/2)
		}
	case "state":
		l.State, l.SHA = e.State, short(e.SHA)
	case "pipeline":
		if p := e.Pipeline; p != nil {
			l.Status, l.SHA, l.URL = p.Status, short(p.SHA), p.URL
		}
	case "merge_checks":
		if c := e.MergeChecks; c != nil {
			blocked := c.Blocked
			l.Blocked, l.Why, l.MergeMethod, l.Behind, l.Status = &blocked, c.Why, c.MergeMethod, c.Behind, c.Status
		}
	}
	return l
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
