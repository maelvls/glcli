# glcli

A GitLab CLI for AI agents. It prints compact JSON, and it has commands
that wait for what an agent is usually waiting on: a review request, a
reply, a push after a review, a merge, a pipeline.

It reuses glab's hosts and tokens (`~/.config/glab-cli/config.yml`), so
there is nothing to log in to.

```sh
glcli inbox                        # what waits on me across all projects
glcli inbox wait                   # block until something new waits on me
glcli inbox watch                  # one JSON line per new inbox item, never exits
glcli mr get <mr>                  # state of a merge request, with a cursor
glcli mr wait <mr> --cursor <c>    # block until a push, comment, resolve, approval or merge
glcli mr watch <mr>                # one JSON line per event, until merged or closed
glcli mr discussions <mr>          # threads
glcli pipeline wait <mr>           # block until the head pipeline and its downstream ones finish
```

A merge request is its URL, `group/project!123`, or `!123` inside a git
checkout of the project.

## Why

Agents that review or babysit merge requests kept rewriting the same
polling scripts around `glab`: filter out bots and myself, find notes
newer than a timestamp, wait for the pipeline of the commit just pushed,
and re-review after a force-push that turned out to be a plain rebase.
glcli does those once:

- `mr wait` computes events against a cursor, so nothing that happens
  between two commands is lost, and tells a rebase from a change by
  comparing the patch of the merge request before and after the push.
- `inbox` merges the to-do list with the merge requests I review or
  authored, and says why each one waits on me.
- `mr get` lists every failing merge check (`blocked_by`), not only the
  first one GitLab's `detailed_merge_status` names (`not_approved` hides
  `need_rebase`), and `mr watch` prints a `merge_checks` line when that
  set changes, such as when the target branch moves in a fast-forward-only
  project.
- `pipeline wait` follows trigger jobs into downstream pipelines and
  prints the end of the logs of the failed jobs.

## Streaming under a monitor

`inbox watch` and `mr watch` print one short line of JSON per new event,
flushed on its own, and keep going: run them under something that turns
each stdout line into a notification, such as Claude Code's Monitor tool:

```json
{"command": "glcli inbox watch", "description": "my GitLab inbox", "timeout_ms": 1800000}
{"command": "glcli mr watch https://gitlab.com/group/project/-/merge_requests/123", "description": "events on group/project!123", "timeout_ms": 1800000}
```

When the monitor ends after 30 minutes, start the same command again: a
state file under `~/.local/state/glcli` (one per host or merge request,
and per filter flags) remembers what was printed, so the new run prints
only what came after, including what happened in between. The first run
starts from now (`glcli inbox` lists what already waits). `--since`
(inbox) or `--cursor` (mr) starts from an explicit point instead, and
`--no-state` neither reads nor writes the state file.

A `mr watch` line when the target branch moved (`--on merge_checks`, on
by default):

```json
{"kind":"merge_checks","ref":"group/project!123","at":"2026-12-14T18:18:40Z","failing":["NEED_REBASE","NOT_APPROVED"],"added":["NEED_REBASE"],"url":"https://gitlab.com/group/project/-/merge_requests/123"}
```

`mr watch` exits 0 after printing the `state` line of a merge or close.
Network errors and GitLab failures are noted on stderr and the watch goes
on; a rejected token prints `{"kind":"error",...}` and exits 1.

## Install

```sh
go install github.com/maelvls/glcli/cmd/glcli@latest
glcli skills install    # the agent skill, embedded in the binary, into ~/.claude/skills/glcli
```

After upgrading, `glcli skills install --overwrite` updates the skill.
`--dir` installs it elsewhere (a project's `.claude/skills`, another
agent's skills directory). From a checkout, `make install` does both steps.
`glcli version` tells which glcli is installed (and from which commit, for
a build from a checkout).

To have the skill follow a checkout instead of a copy (`skills install`
then leaves the symlink alone):

```sh
ln -s "$PWD/skills/glcli" ~/.claude/skills/glcli
```

## Status

v1 reads and waits. Writes (comment, reply, resolve, approve) are next.
