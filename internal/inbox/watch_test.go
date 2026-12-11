package inbox

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func tm(min int) time.Time { return time.Date(2026, 12, 11, 10, min, 0, 0, time.UTC) }

func item(url string, at int, reasons ...string) Item {
	return Item{Kind: "review", URL: url, Ref: "g/p!1", At: tm(at), Reasons: reasons}
}

func urls(items []Item) string {
	var s []string
	for _, it := range items {
		s = append(s, it.URL+"@"+strings.Join(it.Reasons, "+"))
	}
	return strings.Join(s, ",")
}

func TestTrackerPrintsEachItemOnce(t *testing.T) {
	tr := Tracker{Since: tm(10)}
	steps := []struct {
		items []Item
		want  string
	}{
		// First look: only what happened after Since; the rest is known.
		{[]Item{item("a", 5, "review_requested"), item("b", 12, "new_replies"), {URL: "idle", At: tm(20)}}, "b@new_replies"},
		// Nothing changed: nothing printed.
		{[]Item{item("a", 5, "review_requested"), item("b", 12, "new_replies")}, ""},
		// An item never seen is new even when its "at" is old (added
		// as a reviewer on an old merge request).
		{[]Item{item("a", 5, "review_requested"), item("b", 12, "new_replies"), item("c", 1, "review_requested")}, "c@review_requested"},
		// "at" moved: printed again.
		{[]Item{item("a", 15, "new_replies"), item("b", 12, "new_replies"), item("c", 1, "review_requested")}, "a@new_replies"},
		// A new reason without a newer "at": printed.
		{[]Item{item("a", 15, "new_replies"), item("b", 12, "new_replies", "pipeline_failed"), item("c", 1, "review_requested")}, "b@new_replies+pipeline_failed"},
		// An item that goes away and comes back as it was: not printed.
		{[]Item{item("b", 12, "new_replies"), item("c", 1, "review_requested")}, ""},
		{[]Item{item("a", 15, "new_replies"), item("b", 12, "pipeline_failed"), item("c", 1, "review_requested")}, ""},
	}
	for i, s := range steps {
		if got := urls(tr.New(s.items, tm(30+i))); got != s.want {
			t.Errorf("step %d: printed %q, want %q", i, got, s.want)
		}
	}
}

func TestTrackerResumesFromSavedState(t *testing.T) {
	tr := Tracker{Since: tm(0)}
	tr.New([]Item{item("a", 5, "review_requested")}, tm(10))
	b, err := json.Marshal(&tr)
	if err != nil {
		t.Fatal(err)
	}
	var again Tracker
	if err := json.Unmarshal(b, &again); err != nil {
		t.Fatal(err)
	}
	// The restarted watch prints neither what the previous run printed,
	// nor what it saw, but prints what came while nothing ran, even with
	// an "at" older than the previous look.
	got := urls(again.New([]Item{item("a", 5, "review_requested"), item("d", 3, "todo:mentioned")}, tm(40)))
	if got != "d@todo:mentioned" {
		t.Errorf("printed %q, want only d", got)
	}
}

func TestTrackerSkipsStaleTodoOfUnreadMR(t *testing.T) {
	tr := Tracker{}
	tr.New([]Item{item("a", 20, "new_replies")}, tm(30))
	// a could not be read: its stale to-do item shows up alone, with a
	// reason never seen. It is not new.
	stale := Item{Kind: "todo", URL: "a", At: tm(10), Reasons: []string{"todo:mentioned"}}
	unknown := Item{Kind: "todo", URL: "z", At: tm(10), Reasons: []string{"todo:mentioned"}}
	got := urls(tr.New(tr.SkipUnread([]Item{stale, unknown}, []string{"a", "z"}, tm(31)), tm(31)))
	if got != "z@todo:mentioned" {
		t.Errorf("printed %q, want only z (never seen)", got)
	}
}

func TestTrackerForgetsLongGoneItems(t *testing.T) {
	tr := Tracker{}
	tr.New([]Item{item("a", 5, "review_requested")}, tm(10))
	tr.New(nil, tm(10).Add(ForgetAfter+time.Minute))
	if len(tr.Items) != 0 {
		t.Errorf("items gone for longer than ForgetAfter must be forgotten, got %v", tr.Items)
	}
}

func TestBriefCutsLongText(t *testing.T) {
	it := item("u", 1, "new_replies")
	it.Title = strings.Repeat("t", 300)
	it.Body = "line one\n\nline   two " + strings.Repeat("b", 500)
	l := Brief(it, 50)
	if len([]rune(l.Title)) > 80 || len([]rune(l.Body)) > 130 {
		t.Errorf("not cut: title %d, body %d runes", len([]rune(l.Title)), len([]rune(l.Body)))
	}
	if !strings.HasPrefix(l.Body, "line one line two ") {
		t.Errorf("body not on one line: %q", l.Body)
	}
	if l.URL != "u" {
		t.Errorf("url lost")
	}
}

func TestTrackerAppliesSinceToMRsUnreadOnTheFirstLook(t *testing.T) {
	tr := Tracker{Since: tm(10)}
	// First look: "a" cannot be read; its stale to-do is listed alone.
	first := []Item{{Kind: "todo", URL: "a", At: tm(2), Reasons: []string{"todo:mentioned"}}}
	if got := urls(tr.New(tr.SkipUnread(first, []string{"a"}, tm(20)), tm(20))); got != "" {
		t.Errorf("first look printed %q", got)
	}
	// Still unread on the second look: its to-do stays out, still late.
	if got := urls(tr.New(tr.SkipUnread(first, []string{"a"}, tm(21)), tm(21))); got != "" {
		t.Errorf("second look printed %q", got)
	}
	// Once read, its old items are known, not new.
	if got := urls(tr.New(tr.SkipUnread([]Item{item("a", 5, "review_requested")}, nil, tm(22)), tm(22))); got != "" {
		t.Errorf("a late merge request with old items printed %q", got)
	}
	// A merge request that shows up later is new, whatever its "at".
	if got := urls(tr.New([]Item{item("a", 5, "review_requested"), item("b", 1, "review_requested")}, tm(24))); got != "b@review_requested" {
		t.Errorf("printed %q, want b", got)
	}
}
