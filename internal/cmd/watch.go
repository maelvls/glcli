package cmd

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/maelvls/glcli/internal/cli"
	"github.com/maelvls/glcli/internal/gitlab"
	"github.com/maelvls/glcli/internal/inbox"
	"github.com/maelvls/glcli/internal/mr"
	"github.com/maelvls/glcli/internal/state"
)

// errWatchDone ends a watch with exit code 0 (the merge request was
// merged or closed).
var errWatchDone = errors.New("done")

// authFailed reports the errors that no retry will fix: the token is
// rejected, or lost its access.
func authFailed(err error) bool {
	return gitlab.IsStatus(err, 401) || gitlab.IsStatus(err, 403)
}

// outputError is a failed write on stdout: no retry will fix it, and
// retrying would print again (mr) or lose (inbox) what was being printed.
type outputError struct{ error }

// printLine is rt.Line, with its error marked as an outputError.
func printLine(rt *cli.Runtime, v any) error {
	if err := rt.Line(v); err != nil {
		return outputError{err}
	}
	return nil
}

// stopsWatch reports the errors that end a watch at any time: a rejected
// token, a usage error, stdout gone.
func stopsWatch(err error) bool {
	var (
		usage usageError
		out   outputError
	)
	return authFailed(err) || errors.As(err, &usage) || errors.As(err, &out)
}

// errorLine is printed on stdout before a watch exits on an error, so
// that an agent reading only stdout learns why the stream ended.
type errorLine struct {
	Kind  string `json:"kind"`
	Error string `json:"error"`
	Hint  string `json:"hint,omitempty"`
}

func endWatch(rt *cli.Runtime, err error) error {
	if err == nil || errors.Is(err, errWatchDone) {
		return nil
	}
	var usage usageError
	if errors.As(err, &usage) {
		return err
	}
	l := errorLine{Kind: "error", Error: err.Error()}
	if authFailed(err) {
		l.Hint = "the token was rejected or lacks access: run `glab auth login --hostname <host>`, or `glcli auth status`"
	}
	_ = rt.Line(l)
	return err
}

// warningsOnce writes on stderr the warnings that were not in the
// previous look: the same unreadable merge request every 2 minutes is
// noise.
type warningsOnce struct{ last map[string]bool }

func (w *warningsOnce) note(rt *cli.Runtime, warnings []string) {
	cur := map[string]bool{}
	for _, s := range warnings {
		cur[s] = true
		if !w.last[s] {
			rt.Notef("%s", s)
		}
	}
	w.last = cur
}

// stateKey renders a list flag for a state file name, the same whatever
// the order and the repeats: "--role todo,review" and "--role
// review,todo,todo" are the same watch, and so are "--ignore-author @bob"
// and "--ignore-author bob" (the @ is dropped when filtering, too).
func stateKey(ss []string) string {
	out := make([]string, 0, len(ss))
	for _, s := range ss {
		out = append(out, strings.TrimPrefix(s, "@"))
	}
	slices.Sort(out)
	return strings.Join(slices.Compact(out), ",")
}

func newInboxWatch(rt *cli.Runtime) *cobra.Command {
	var (
		f        inboxFlags
		interval time.Duration
		maxChars int
		noState  bool
	)
	cmd := &cobra.Command{
		Use:   "watch",
		Short: "Print one line per new inbox item, and never exit",
		Long: `Look at the inbox every --interval (2m) and print one line of JSON per
item that is new: a merge request that starts waiting on me, or one whose
"at" moves or that gets a new reason (a new reply, a new push, a failed
pipeline...). The same item is never printed twice for the same reason.
Each line is flushed on its own; nothing else goes to stdout. Meant to run
under a monitor that turns each line into a notification.

It never exits on its own. GitLab being unreachable or failing is noted
on stderr and the watch goes on; a rejected token prints
{"kind":"error",...} and exits 1.

Resuming: what was seen is saved in a state file (~/.local/state/glcli/
inbox/, one per host and --role/--ignore-author), so the same command run
again prints only what came after the previous run, including what
happened while nothing was running. Without a state file (the first run),
it starts from now: run "glcli inbox" for what already waits. --since
starts from that time instead of the state file (and then keeps the state
file up to date); --no-state neither reads nor writes it.

Each line: {kind, reasons, ref, title, author, at, draft, pipeline,
blockers, body, url}, with the title cut after --max-chars and the body after twice that.`,
		Example: `  glcli inbox watch
  glcli inbox watch --role review,todo
  glcli inbox watch --since 2h --no-state`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if interval < 5*time.Second {
				return usagef("--interval must be at least 5s, got %s", interval)
			}
			for _, r := range f.roles {
				if !slices.Contains(validRoles, r) {
					return usagef("--role %q: valid values are %s", r, strings.Join(validRoles, ", "))
				}
			}
			since, err := cli.ParseSince(f.since, rt.Now())
			if err != nil {
				return usageError{err}
			}
			host, err := rt.DefaultHost()
			if err != nil {
				return endWatch(rt, err)
			}
			path := ""
			if !noState {
				if path, err = state.Path("inbox", strings.ToLower(host), stateKey(f.roles), stateKey(f.ignore)); err != nil {
					return endWatch(rt, err)
				}
			}
			var tr inbox.Tracker
			switch {
			case cmd.Flags().Changed("since"):
				tr.Since = since
			case path != "":
				ok, err := state.Load(path, &tr)
				if err != nil {
					rt.Notef("cannot read the state file %s, starting from now: %v", path, err)
					tr = inbox.Tracker{}
				}
				if !ok || err != nil {
					// Saved now, so that a watch stopped before its first
					// look still resumes from here, not from a later now.
					tr.Since = rt.Now().Round(0)
					if err := state.Save(path, &tr); err != nil {
						rt.Notef("cannot save the state file %s: %v", path, err)
					}
				}
			default:
				tr.Since = rt.Now().Round(0)
			}
			var warned warningsOnce
			looked := false
			err = rt.Watch(ctx, interval, func() error {
				rt.ResetWarnings()
				res, items, err := collectInbox(ctx, rt, f)
				if err != nil {
					return err
				}
				// Only after a look that worked: a failed look has no
				// warnings, and noting none would print them all again.
				warned.note(rt, rt.TakeWarnings())
				looked = true
				items = tr.SkipUnread(items, res.unread, rt.Now().Round(0))
				for _, it := range tr.New(items, rt.Now().Round(0)) {
					if err := printLine(rt, inbox.Brief(it, maxChars)); err != nil {
						return err
					}
				}
				if path != "" {
					if err := state.Save(path, &tr); err != nil {
						rt.Notef("cannot save the state file %s: %v", path, err)
					}
				}
				return nil
			}, func(err error) bool {
				return stopsWatch(err) || (!looked && !gitlab.IsTransient(err))
			})
			if ctx.Err() != nil {
				return err
			}
			return endWatch(rt, err)
		},
	}
	cmd.Flags().StringVar(&f.since, "since", "", "Start from this time instead of the state file: 30m, 12h, 2d, 2026-11-26T14:30 or RFC 3339 (the checked_at of inbox)")
	cmd.Flags().StringSliceVar(&f.roles, "role", validRoles, "Sources: review (MRs I review), authored (MRs I opened), todo (my to-do items)")
	cmd.Flags().StringSliceVar(&f.ignore, "ignore-author", nil, "Usernames whose comments do not count (bots are already left out); repeatable")
	cmd.Flags().IntVar(&maxChars, "max-chars", 120, "Cut titles after this many characters, and bodies after twice that")
	cmd.Flags().DurationVar(&interval, "interval", defaultInboxInterval, "How long to wait between two looks (at least 5s)")
	cmd.Flags().BoolVar(&noState, "no-state", false, "Neither read nor write the state file")
	cmd.Annotations = map[string]string{noTimeout: "true"}
	return cmd
}

// mrWatchState is the state file of mr watch.
type mrWatchState struct {
	Ref    string    `json:"ref"`
	Cursor string    `json:"cursor"`
	At     time.Time `json:"at"`
}

// onStateKey renders --on for the state file name of mr watch. merge_checks
// named in --on counts on any merge request, and only on mine by default
// (see selects): those are two watches, even with the same list.
func onStateKey(on []string, onSet bool) string {
	k := stateKey(on)
	if onSet && slices.Contains(on, "merge_checks") {
		k += "+all"
	}
	return k
}

// loadLegacyMRState reads the state file that the same mr watch had
// before merge_checks joined the default --on: when on is that default,
// the file of the old default. An explicit --on with merge_checks did not
// exist before: the file of the same --on without merge_checks is another
// watch's, whose cursor may be days old.
func loadLegacyMRState(name string, on []string, onSet, includeMine bool, ignore []string, st *mrWatchState) (bool, error) {
	if onSet || stateKey(on) != stateKey(mr.DefaultTriggers) {
		return false, nil
	}
	old := slices.DeleteFunc(slices.Clone(on), func(t string) bool { return t == "merge_checks" })
	path, err := state.Path("mr", name, stateKey(old), strconv.FormatBool(includeMine), stateKey(ignore))
	if err != nil {
		return false, nil
	}
	ok, err := state.Load(path, st)
	if !ok || err != nil {
		return ok, err
	}
	// That watch did not print merge_checks: a cursor it saved with
	// blockers (a newer glcli, with that --on given explicitly) would hide
	// those that block now.
	c, err := mr.DecodeCursor(st.Cursor)
	if err != nil {
		return false, err
	}
	c.Blockers = nil
	st.Cursor = c.Encode()
	return true, nil
}

func newMRWatch(rt *cli.Runtime) *cobra.Command {
	var (
		cursor      string
		on          []string
		includeMine bool
		maxChars    int
		ignore      []string
		interval    time.Duration
		noState     bool
	)
	cmd := &cobra.Command{
		Use:   "watch <mr>",
		Short: "Print one line per event on a merge request until it is merged or closed",
		Long: `Look at a merge request every --interval (1m) and print one line of JSON
per event, the events of mr wait (see "glcli mr wait --help"):

  push      new commits whose changes differ ("rebase_only": false)
  rebase    a push that keeps the same changes (printed with kind "push"
            and "rebase_only": true)
  comment   a new comment by someone else (bots left out)
  thread    a thread resolved or reopened (kind resolved, unresolved)
  approval  an approval given or withdrawn (kind approved, unapproved)
  state     merged, closed or reopened
  pipeline  the head pipeline reaching a final status
  merge_checks
            the merge request becoming unmergeable for a reason only its
            author can fix, the reasons changing, or clearing again
            ("blocked": false): "why" lists behind_ff (the target branch
            moved on a fast-forward or semi-linear project without
            automatic rebase), conflict, need_rebase; with merge_method,
            behind (commits of the target the source lacks) and status
            (detailed_merge_status, which shows only the first failing
            check)

--on selects them (default push,comment,thread,approval,state,
merge_checks, with merge_checks only on my own merge requests); my own
actions are left out unless --include-mine. Each line is flushed on its
own; nothing else goes to stdout. Meant to run under a monitor that
turns each line into a notification.

It runs until the merge request is merged or closed: it prints that
"state" line (whatever --on and --include-mine say) and exits 0. GitLab
being unreachable or failing is noted on stderr and the watch goes on; a
rejected token prints {"kind":"error",...} and exits 1.

Resuming: the cursor of what was printed is saved in a state file
(~/.local/state/glcli/mr/, one per merge request and --on/--include-mine/
--ignore-author), so the same command run again prints only the events
after the previous run, including those that happened while nothing was
running. Without a state file (the first run), it starts from now, except
that failing merge checks are printed at once (they are a state, not an
event): a merge request already behind its target says so. --cursor
(from mr get or mr wait) starts from that cursor instead (and then keeps
the state file up to date); --no-state neither reads nor writes it.

Each line: {kind, ref, at, by, mine, sha, rebase_only, commits, commit,
discussion_id, reply, thread_mine, file, line, body, state, status,
blocked, why, merge_method, behind, url}
(only the fields of its kind), with bodies cut after --max-chars. url is
the comment, the thread, the compare view of a push, the pipeline, or the
merge request.`,
		Example: `  glcli mr watch https://gitlab.com/group/project/-/merge_requests/123
  glcli mr watch group/project!123 --on push,comment,pipeline
  glcli mr watch !123 --cursor eyJzIjoi... --no-state`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if interval < 5*time.Second {
				return usagef("--interval must be at least 5s, got %s", interval)
			}
			for _, t := range on {
				if !slices.Contains(mr.Triggers, t) {
					return usagef("--on %q: valid values are %s", t, strings.Join(mr.Triggers, ", "))
				}
			}
			var prev mr.Cursor
			haveCursor := cursor != ""
			if haveCursor {
				var err error
				if prev, err = mr.DecodeCursor(cursor); err != nil {
					return usageError{err}
				}
			}
			// Only the reference is read here: the token's user (GET /user
			// for a token from the environment) is read in the loop, so
			// that a network down at start is waited out like any other.
			r, err := rt.MR(args[0])
			if err != nil {
				return usageError{err}
			}
			// GitLab paths ignore case: Group/Project!1 is group/project!1.
			name := strings.ToLower(r.Host + "/" + r.String())
			path := ""
			if !noState {
				if path, err = state.Path("mr", name, onStateKey(on, cmd.Flags().Changed("on")), strconv.FormatBool(includeMine), stateKey(ignore)); err != nil {
					return endWatch(rt, err)
				}
			}
			fromState := false
			if !haveCursor && path != "" {
				var st mrWatchState
				ok, err := state.Load(path, &st)
				if err == nil && !ok {
					// The state file of the same watch before merge_checks
					// joined --on: its cursor has no blockers, so the
					// current ones, if any, are printed once.
					ok, err = loadLegacyMRState(name, on, cmd.Flags().Changed("on"), includeMine, ignore, &st)
				}
				if err == nil && ok {
					prev, err = mr.DecodeCursor(st.Cursor)
				}
				switch {
				case err != nil:
					rt.Notef("cannot read the state file %s, starting from now: %v", path, err)
				case ok:
					haveCursor, fromState = true, true
				}
			}
			save := func(c mr.Cursor) {
				if path == "" {
					return
				}
				if err := state.Save(path, mrWatchState{Ref: name, Cursor: c.Encode(), At: rt.Now().Round(0)}); err != nil {
					rt.Notef("cannot save the state file %s: %v", path, err)
				}
			}
			var (
				m      *mrContext
				d      *mr.Differ
				warned warningsOnce
			)
			looked := false
			err = rt.Watch(ctx, interval, func() error {
				if m == nil {
					mc, err := openMR(ctx, rt, args[0], ignore)
					if err != nil {
						return err
					}
					m, d = mc, &mr.Differ{Client: mc.client, People: mc.people, MaxBodyChars: 0}
				}
				s, err := mr.Fetch(ctx, m.client, m.ref)
				if err != nil {
					return err
				}
				warnTruncated(rt, s)
				warned.note(rt, rt.TakeWarnings())
				final := s.MR.State == "merged" || s.MR.State == "closed"
				if fromState {
					// A state file that names another merge request (the
					// project was moved and its path reused) would stop
					// every run on the same usage error: start from now.
					fromState = false
					if err := prev.Check(s); err != nil {
						rt.Notef("the state file %s is about another merge request, starting from now", path)
						haveCursor = false
					}
				}
				if !haveCursor {
					// The first look without a cursor: start from now.
					if s.Unsettled {
						return nil // a push is landing: start once it has
					}
					prev, haveCursor, looked = mr.NewCursor(s), true, true
					// Unlike events, failing merge checks are a state: a
					// merge request already behind its target is said so.
					if e, ok := mr.MergeChecksEvent(nil, s); ok && selects(on, cmd.Flags().Changed("on"), e, s, m.people.Me) {
						if err := printLine(rt, mr.Brief(e, s.Ref.String(), s.MR.WebURL, maxChars)); err != nil {
							return err
						}
					}
					save(prev)
					if final {
						rt.Notef("the merge request is already %s: nothing more will happen to it", s.MR.State)
						if err := printLine(rt, mr.Line{Kind: "state", Ref: s.Ref.String(), State: s.MR.State, URL: s.MR.WebURL}); err != nil {
							return err
						}
						return errWatchDone
					}
					return nil
				}
				if err := prev.Check(s); err != nil {
					return usageError{err}
				}
				looked = true
				if s.Unsettled {
					return nil // a push is landing: look again next time
				}
				events, err := d.Events(ctx, prev, s)
				if err != nil {
					return err
				}
				printedState := false
				for _, e := range events {
					endsIt := e.Kind == "state" && final
					if !endsIt && (!selects(on, cmd.Flags().Changed("on"), e, s, m.people.Me) || (e.Mine && !includeMine)) {
						continue
					}
					printedState = printedState || endsIt
					if err := printLine(rt, mr.Brief(e, s.Ref.String(), s.MR.WebURL, maxChars)); err != nil {
						return err
					}
				}
				prev = mr.NewCursor(s)
				save(prev)
				if final {
					if !printedState {
						// Already merged or closed when the cursor was taken.
						rt.Notef("the merge request is already %s: nothing more will happen to it", s.MR.State)
						if err := printLine(rt, mr.Line{Kind: "state", Ref: s.Ref.String(), State: s.MR.State, URL: s.MR.WebURL}); err != nil {
							return err
						}
					}
					return errWatchDone
				}
				return nil
			}, func(err error) bool {
				return errors.Is(err, errWatchDone) || stopsWatch(err) || (!looked && !gitlab.IsTransient(err))
			})
			if ctx.Err() != nil {
				return err
			}
			return endWatch(rt, err)
		},
	}
	cmd.Flags().StringVar(&cursor, "cursor", "", "Start from this cursor (from mr get or mr wait) instead of the state file")
	cmd.Flags().StringSliceVar(&on, "on", mr.DefaultTriggers, "Kinds of event to print: "+strings.Join(mr.Triggers, ", "))
	cmd.Flags().BoolVar(&includeMine, "include-mine", false, "Also print my own pushes, approvals, resolves and merges")
	cmd.Flags().IntVar(&maxChars, "max-chars", 240, "Cut comment bodies after this many characters")
	cmd.Flags().StringSliceVar(&ignore, "ignore-author", nil, "Usernames whose comments do not count (bots are already left out); repeatable")
	cmd.Flags().DurationVar(&interval, "interval", defaultMRInterval, "How long to wait between two looks (at least 5s)")
	cmd.Flags().BoolVar(&noState, "no-state", false, "Neither read nor write the state file")
	cmd.Annotations = map[string]string{noTimeout: "true"}
	return cmd
}
