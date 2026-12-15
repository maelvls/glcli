---
name: glcli
description: "GitLab CLI for agents: what waits on the user across all projects (review requests, replies, pushes on MRs they review, comments and failed pipelines on their MRs, to-do items), the compact state of a merge request with a cursor, the events since a cursor (pushes told apart from rebases, human comments, resolved threads, approvals, merges), its threads, a pipeline with its downstream pipelines and failed-job logs, and commands that wait for or stream (one line per event, for a Monitor) any of these. Use instead of polling glab in a loop."
---

# glcli

Use `glcli` from `$PATH`. If it is missing, tell the user: `go install github.com/maelvls/glcli/cmd/glcli@latest`, then `glcli skills install`. This skill is embedded in the binary: after an upgrade, `glcli skills install --overwrite` updates it.

`glcli --help` and each subcommand's `--help` are authoritative: they document every flag and the JSON each command prints. If a capability named here is absent from the installed help, report version skew, with the output of `glcli version` (a glcli that does not know `version` is older than this skill; `glcli skills list`, which only reads, says whether the skill installed in `~/.claude/skills`, or in `--dir`, differs from the binary's), instead of guessing.

glcli reads glab's hosts and tokens (`~/.config/glab-cli/config.yml`), whether glab logged in with a token or with OAuth: if a token is missing or rejected, glcli's error on stderr says what the user must run; tell them that. It is `glab auth status --hostname <host>` for an expired OAuth token (glab renews it, glcli never does; then run the same glcli command again), `glab auth login --hostname <host> --insecure-storage` or `GLCLI_TOKEN` for a token that glab keeps in the keyring (glcli does not read it), and `glab auth login --hostname <host>` otherwise, with `--insecure-storage` if glab is 1.111.0 or later (without it, such a glab puts the token in the keyring and glcli fails again). `glcli auth status` lists the hosts without calling GitLab.

## Safety

glcli v1 only reads. For writes (comments, replies, resolving threads, approving), use `glab` and follow the user's instructions about it. Never merge.

## Workflow

1. Name a merge request by its URL (quote it), `group/project!123`, or `!123` inside a checkout of the project. A pipeline is its URL, or the merge request whose head pipeline you want.
2. Choose the narrowest command: `inbox` for what waits on the user, `mr get` for one merge request, `mr discussions` for its threads, `pipeline get` for CI.
3. To wait for something, use a wait command, never your own `sleep` loop: `inbox wait`, `mr wait`, `pipeline wait`. Run it in the background (it has no time limit unless `--timeout`), and you are told when it exits. To be told of every event as it comes, without a turn per restart, run `inbox watch` or `mr watch` under the Monitor tool (see below).
4. Never write `glcli … 2>&1 | jq …`: errors are plain text on stderr and jq hides them. Write `glcli … 2>err.txt | jq …` and read `err.txt` when the exit code is not 0 or the output is empty.
5. Read `warnings` and `hints` in the JSON: they say what was left out and what to run next.

## Use cases

**Was I asked for a review, or answered, anywhere?** `glcli inbox` lists, newest first, the open merge requests I review (`review_requested` until I comment, approve or request changes: a push of mine is not a review; `new_commits` pushed by someone else after my review (on GitLab 18.2+, a rebase that keeps the patch ID does not count and `at` is when the unseen change arrived; older GitLab: every push counts), `new_replies` in my threads or mentioning me, after my last comment or push of mine with new commits (on GitLab 18.2+, a push of mine that only rebased does not answer a reply; older GitLab or no patch ID: every push of mine answers)), my own merge requests (`new_comments`, `pipeline_failed`, `needs_rebase` when the target branch moved in a fast-forward-only project, `conflict`, `ready_to_merge`), and my pending to-do items (`todo:<action>`; merged into the merge request they are about). It looks at the last 14 days unless `--since`. To be told of the next one: `glcli inbox wait --since <checked_at of the previous inbox>`, in the background (it reads again only the merge requests whose `updated_at` changed, so a push that leaves no "added N commits" note can be reported up to 20 minutes late).

**Watch a merge request for comments or pushes.** `glcli mr get <mr>` prints the state and a `cursor`. Then `glcli mr wait <mr> --cursor <cursor>` in the background: it exits on a push that changes the code, a comment by someone else, a resolved or reopened thread, an approval, a merge or a close (`--on` changes the list; my own actions do not count unless `--include-mine`). It prints every `event` since the cursor and `mr.cursor`, the cursor to wait again from: pass it to the next `mr wait` so that nothing is missed. On `--timeout` it prints `timed_out: true` and the cursor it started from.

**Stream events under the Monitor tool.** `glcli inbox watch` and `glcli mr watch <mr>` print one short JSON line per new event and never exit on their own (`mr watch` exits 0 after the merge or close, printing that `state` line). Run them with Monitor, `timeout_ms: 1800000`; when the monitor ends, re-arm it with the *same* command, unchanged: a state file (`~/.local/state/glcli`, one per host or merge request and per filter flags) makes the new run print only what came after the previous one, including what happened while nothing ran. Do not pass `--since`/`--cursor` when re-arming (they override the state file); use them only to start from an explicit point. The first run starts from now: run `glcli inbox` or `glcli mr get` for what already happened.

- `inbox watch` lines: `{kind, reasons, ref, title, author, at, draft, pipeline, body, url}`. An item is printed when it starts waiting on the user, when its `at` moves, or when it gets a new reason.
- `mr watch` lines: `{kind, ref, at, by, mine, ...}` with, per kind, `sha`/`rebase_only`/`commits`/`commit` (push), `discussion_id`/`reply`/`thread_mine`/`file`/`line`/`body` (comment, resolved, unresolved), `state` (state), `status` (pipeline), `failing`/`added`/`cleared` (merge_checks), and a `url` to fetch the details from. `--on` and `--include-mine` work as for `mr wait`, but `mr watch` also prints `merge_checks` by default.
- A `merge_checks` line, `{"kind":"merge_checks", ref, at, "failing":[...], "added":[...], "cleared":[...], url}`, comes whenever the set of failing merge checks changes: `added: ["NEED_REBASE"]` means the target branch moved and the merge request must be rebased before it can merge; `CONFLICT`, `CI_MUST_PASS`, `DISCUSSIONS_NOT_RESOLVED`, `NOT_APPROVED`, `DRAFT_STATUS`... are GitLab's identifiers. No `failing` (empty lists are left out) means nothing blocks the merge any more. A resumed watch does not print the same set again; a watch that starts from now (no state file) first prints the checks already failing, all in `added`.
- Bodies are cut short: fetch the `url`, or run `glcli mr discussions`, for the full text.
- Network errors are noted on stderr and the watch goes on. A line `{"kind":"error",...}` (the token was rejected) is the last one: the command exits 1; tell the user to run `glab auth login`.

**Why can't it merge?** `glcli mr get <mr>` has `blocked_by` (every failing merge check, e.g. `["NEED_REBASE","NOT_APPROVED"]`), `merge_checks` (`[{identifier, status}]`, the checks not disabled in the project) and `diverged_commits_count` (how far behind the target branch). `merge_status` names only the first failing check: `not_approved` hides `need_rebase`, so read `blocked_by`. `mr wait --on merge_checks` waits for that set to change.

**Was that push just a rebase?** A `push` event has `rebase_only: true` when the changes of the merge request are the same as before (rebase, reword): no need to review again. Such pushes do not end `mr wait` unless `--on rebase`. On GitLab 18.2+ it is told from GitLab's own patch IDs, which one change gets past: a push that rebases and also moves a change to another place of its file where the lines around it are the same. On older GitLab glcli compares the two diffs itself and only identical diffs count, so a rebase onto a target branch that added or removed lines anywhere above a change in the same file, or changed the lines next to it, reads as a push. `rebase_only` is absent when the push could not be compared (diff too large, binary file, commits gone, GitLab failing to compare): take it for a real change, as `mr wait` does.

**Reply to the new comments.** Each `comment` event has the `discussion_id` to reply to, the `body`, the `file`/`line` of a diff comment, and `in_thread` (the first note of the thread it answers, `mine: true` when I started it). `glcli mr discussions <mr> --unresolved` (or `--mine`, or `--cursor <cursor>` for threads with new notes) lists the threads with their notes.

**Wait for CI after a push.** `glcli pipeline wait <mr>` in the background: it waits for GitLab to create the pipeline of the head commit, then for it and its downstream pipelines (trigger jobs such as devstack e2e) to finish, and prints `failed_jobs` with the end of each log (`--log-lines`). Exit code 0 whatever the pipeline status: read `pipeline.status`, `failed_jobs` and `warnings` (a pipeline your token cannot read, in a downstream project or in the fork of the merge request, has `unreadable: true`: its status is there, `downstream[].status` for a downstream one, but not its failed jobs, and its own downstream pipelines were not waited for). When GitLab creates no pipeline within `--create-timeout` (5m), it prints `no_pipeline: true`: nothing ran for this commit (no CI configuration, `[skip ci]`, or rules that create no pipeline). Read that field first: with it, `running: false` and an empty `failed_jobs` do not mean that CI passed.

**Do something once a merge request is merged.** `glcli mr wait <mr> --on state` exits when it is merged or closed; the `state` event has `state`, `by` and the merge `sha`.

## Non-obvious behaviour

- Output is one line of JSON (indented only on a terminal); empty fields are left out, but top-level lists (`items`, `events`, `discussions`, `failed_jobs`) are always present.
- Comments by bots (`project_123_bot_…`, service accounts `service_account_…`, `*-bot`, GitLab's own such as `GitLab-Security-Bot`) and system notes do not count as human comments; `--ignore-author` leaves out more usernames, and `--include-author` brings a bot back (a reviewer that runs under a service account). GitLab Duo reviews count: `--ignore-author GitLabDuo` leaves them out.
- Commands are cut after 30 s (exit 124; `GLCLI_COMMAND_TIMEOUT_MS`), except the wait and watch commands. The wait commands keep trying while GitLab cannot be reached (closed lid, VPN down) and stop on any other error. Exit 130 when interrupted.
- `--host` picks another instance (such as `code.pan.run`) for `inbox` and short references; a URL carries its host.
- `GLCLI_DEBUG=1` traces each API call with its duration on stderr.
