package inbox

import (
	"slices"
	"time"

	"github.com/maelvls/glcli/internal/mr"
)

// Seen is what a watch knows of one item.
type Seen struct {
	// At is the newest "at" seen for the item.
	At time.Time `json:"at"`
	// Reasons are the reasons seen since At last moved.
	Reasons []string `json:"reasons,omitempty"`
	// Present is the last time the item was in the inbox.
	Present time.Time `json:"present"`
}

// Tracker tells which inbox items are new to a watch. It is saved between
// runs, so that a restarted watch only prints what came after.
type Tracker struct {
	// Since applies to the first look only: items whose "at" is not after
	// it are taken as known. Later looks print every item never seen.
	Since time.Time `json:"since,omitzero"`
	// Started is set once the first look is done.
	Started bool             `json:"started,omitempty"`
	Items   map[string]*Seen `json:"items,omitempty"`
	// Late are the merge requests that could not be read on the first
	// look (URL: when): once read, Since still applies to them, so their
	// old items are taken as known rather than as new.
	Late map[string]time.Time `json:"late,omitempty"`
}

// ForgetAfter is how long an item absent from the inbox is remembered.
const ForgetAfter = 30 * 24 * time.Hour

// New returns the items of a look at the inbox (at now) to print: an item
// is new when it was never seen (on the first look: when its "at" is
// after Since), when its "at" moved, or when it has a reason not seen
// since. Only waiting items count. It records them all as seen.
func (t *Tracker) New(items []Item, now time.Time) []Item {
	if t.Items == nil {
		t.Items = map[string]*Seen{}
	}
	var out []Item
	for _, it := range items {
		if !it.Waiting() {
			continue
		}
		s, ok := t.Items[it.URL]
		switch {
		case !ok:
			s = &Seen{At: it.At, Reasons: slices.Clone(it.Reasons)}
			t.Items[it.URL] = s
			_, late := t.Late[it.URL]
			delete(t.Late, it.URL)
			if (t.Started && !late) || it.At.After(t.Since) {
				out = append(out, it)
			}
		case it.At.After(s.At):
			s.At, s.Reasons = it.At, slices.Clone(it.Reasons)
			out = append(out, it)
		default:
			fresh := false
			for _, r := range it.Reasons {
				if !slices.Contains(s.Reasons, r) {
					s.Reasons = append(s.Reasons, r)
					fresh = true
				}
			}
			if fresh {
				out = append(out, it)
			}
		}
		s.Present = now
	}
	for u, s := range t.Items {
		if now.Sub(s.Present) > ForgetAfter {
			delete(t.Items, u)
		}
	}
	for u, at := range t.Late {
		if now.Sub(at) > ForgetAfter {
			delete(t.Late, u)
		}
	}
	t.Started = true
	return out
}

// SkipUnread leaves out the items of the merge requests that could not be
// read in this look (unread: their URLs, at now) and that the tracker
// already knows. Without its merge request, a to-do item is listed alone,
// even a stale one (I acted since), and would read as a new reason. An
// item the tracker does not know yet is kept (its merge request may never
// be read), except on the first look: those merge requests are marked
// late, so that Since still applies to them once they are read.
func (t *Tracker) SkipUnread(items []Item, unread []string, now time.Time) []Item {
	if len(unread) == 0 {
		return items
	}
	if !t.Started {
		if t.Late == nil {
			t.Late = map[string]time.Time{}
		}
		for _, u := range unread {
			t.Late[u] = now
		}
	}
	var out []Item
	for _, it := range items {
		_, known := t.Items[it.URL]
		_, late := t.Late[it.URL]
		if (known || late || !t.Started) && slices.Contains(unread, it.URL) {
			continue
		}
		out = append(out, it)
	}
	return out
}

// Line is an item cut down to a notification.
type Line struct {
	Kind     string    `json:"kind"`
	Reasons  []string  `json:"reasons"`
	Ref      string    `json:"ref"`
	Title    string    `json:"title,omitempty"`
	Author   string    `json:"author,omitempty"`
	At       time.Time `json:"at"`
	Draft    bool      `json:"draft,omitempty"`
	Pipeline string    `json:"pipeline,omitempty"`
	// Blockers say why needs_rebase: behind_ff, conflict, need_rebase.
	Blockers []string `json:"blockers,omitempty"`
	Body     string   `json:"body,omitempty"`
	URL      string   `json:"url"`
}

// Brief cuts an item down to a notification: the title and body are cut
// after maxChars and 2×maxChars runes.
func Brief(it Item, maxChars int) Line {
	return Line{
		Kind:     it.Kind,
		Reasons:  it.Reasons,
		Ref:      it.Ref,
		Title:    mr.Truncate(mr.OneLine(it.Title), maxChars),
		Author:   it.Author,
		At:       it.At,
		Draft:    it.Draft,
		Pipeline: it.Pipeline,
		Blockers: it.Blockers,
		Body:     mr.Truncate(mr.OneLine(it.Body), 2*maxChars),
		URL:      it.URL,
	}
}
