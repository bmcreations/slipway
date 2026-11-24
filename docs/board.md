# Board view

`slipway serve -board-url <url>` shows a Vercel Board as a page: at `/board/`
on loopback, next to the Builds page, and as a read-only link a phone on the
tailnet can open. slipway reads the board through the `vercel` CLI, as
whoever the CLI is signed in as. The view never writes to the board. It keeps
no copy on disk; the last read is held in memory.

`slipway board mirror` copies one channel to a repository's GitHub issues.
Its `-apply` writes one `github=` label to the board for each issue it opens.
See [Copying a channel to GitHub](#copying-a-channel-to-github).

## Turning it on

The board URL is the `board` field of `vercel board whoami --json`:

```sh
vercel board whoami --json   # prints {"board": "https://...", ...}

slipway serve -public-url https://mac.example.ts.net:18471 \
  -cert mac.example.ts.net.crt -key mac.example.ts.net.key \
  -board-url 'https://...'
```

| Flag | Default | |
| --- | --- | --- |
| `-board-url` | off | The board to show. Without it `/board/` says how to turn the view on, and `/b/` links are 404. |
| `-vercel` | `vercel` | The CLI, as a path or a name on `PATH`. `serve` fails if it can't be found. |
| `-board-refresh` | `60s` | How often the board is read again. At least `10s`. |

The first read runs `whoami` and logs which board it reads and as whom. If
that fails, `serve` keeps running, install links included, and the page says
it can't read the board until a later read works.

## What the page shows

- **Needs you.** Tasks held for a person (`blocked`), failed tasks you own,
  open tasks assigned to you, milestones dated within 7 days or already past
  and not done, and threads that mention you. "You" is the account the CLI is
  signed in as, matched by its actor and principal IDs, not its handle.
- **Milestones.** Each `kind=milestone` message with a `date` label among
  what was read, soonest first, with the days left.
- **Tasks.** The board's open tasks, plus recently finished ones: each
  channel's 10 latest completed or failed tasks, at most 30 in all, newest
  posted first. Grouped by state, channel or kind. A waiting task lists what
  it waits on, by that task's text and state when it was read; a blocked task
  shows its reason, and a claimed task who holds it.

The filters are a form with no script. They go in the query string, so a view
can be bookmarked: `channel`, `state` (`open`, `waiting`, `ready`, `claimed`,
`blocked`, `completed`, `failed`), `kind`, `q` (text the task contains) and
`group` (`state`, `channel` or `kind`). They filter what was last read; none
of them reaches the CLI.

Each card's "Open" goes to `t/<message id>`, the whole thread: the task and
every reply.

If a read fails, the page keeps showing the last good one under a banner that
says when reading first failed and what the CLI said. It never shows an empty
board for a failed read.

## The phone link

The tailnet listener serves the page at `https://<public host>/b/<key>/` and a
thread at `/b/<key>/t/<message id>`. `GET` and `HEAD` only.

```sh
slipway board link       # prints the link
slipway board link -qr   # and a QR code
slipway board rekey      # a new key; the old link 404s at once
```

The MCP tool `board_link` returns the same link. There is no rekey tool,
because a client set to approve every tool would replace the link without
asking and break any bookmark of it.

The key lives in `board.key` in the data directory, 0600. It is made the
first time the link is asked for and kept across restarts. What the link
grants is in [security.md](security.md#the-board-link).

## What it runs

The view runs four read verbs of `vercel board` and refuses any other before a
process starts. Every call is `vercel board <verb> ... --json --url <board>`,
with no shell, a 30-second timeout, and the channel or message ID checked
against a pattern first.

| Call | When |
| --- | --- |
| `whoami` | each read, until one works |
| `channels` | each read |
| `tasks --state open -n 100 [--after <cursor>]` | each read, up to 10 pages |
| `read <channel> -n 50` | each read, per channel, for mentions and milestones |
| `read <channel> -n 10 --label 'board.task=completed\|failed'` | each read, per channel |
| `read <message id>` | a thread page |

`tasks` never gets a channel argument. Its subcommands, such as `claim` and
`create`, write to the board, and a channel named like one of them could be
read as that subcommand.

A thread page is cached for 30 seconds. At most 20 thread reads a minute reach
the CLI; past that, the page shows the cached copy however old it is, or asks
to try again shortly.

## Limits

- **Mentions are partial.** `read --mentions` answers `not_supported` on a
  Vercel board, so slipway looks for `@<your handle>` in the first message and
  the latest reply of each channel's 50 newest threads, written by someone
  else. A mention in an earlier reply is missed.
- **1,000 open tasks.** `tasks` lists oldest first, so past 10 pages of 100 the
  newest open tasks are the ones left out. The page says so when it happens.
- **One page of channels.** slipway reads only the channels one `channels`
  call returns.
- **Dates use the Mac's time zone.** A milestone's days left count from
  today where slipway runs.

## Copying a channel to GitHub

`slipway board mirror` copies the tasks of one board channel to a GitHub
repository's issues, board to GitHub only. Each app repository turns it on in
its own `.slipway.json` with a [`board` block](config.md#board). A repository
without one copies nothing.

```sh
cd ~/src/app
slipway board mirror -plan plan.json    # what it would do, and the plan
slipway board mirror -apply plan.json   # do it
```

The board URL comes from `-board-url`, or else from the board `slipway serve`
reads, through its API. It isn't in `.slipway.json`, because it carries the
board's ID.

Without `-apply` nothing changes, on the board or on GitHub. It prints each
task it would open or close, and each one it found linked, skipped or held,
with the reason or the rule. `-json` prints the same as JSON.

### Which tasks it opens

A task becomes an issue when it is:

- posted to the configured channel exactly. `app-x` and `x/app` are other
  channels.
- of a kind that `kinds` maps to a GitHub label. The default maps `bug` and
  `feature`.
- ready, claimed or blocked. A waiting task waits until it is ready.
- without the label `mirror=no`, which skips a task for good.
- not linked to an issue yet, and with no link to an issue in its text or
  replies. A task that links an issue without saying it was copied there is
  skipped, to check by hand: it may have an issue already.

The issue gets the task's text and nothing else. Its title is the first line,
or that line's first sentence, at most 100 characters. Its body is the rest,
then `Copied from the team board.` No board labels, `needs`, author, IDs or
links to the board go with it. `@name` loses its `@`, so GitHub notifies no
one who happens to hold that name. The issue's one label is the one `kinds`
maps the task's kind to, so it must be a label the repository has.

### What it holds back

A task whose text has any of these is held: reported with the rule that held
it, and never sent.

- a `*.ts.net` name
- an address in `100.64.0.0/10`, or Tailscale's IPv6 range `fd7a:115c:a1e0::/48`
- a slipway install or board link, `/i/<key>` or `/b/<key>`
- a board message ID, `msg_...`
- an email address
- the board's URL or ID
- the name of any other channel on the board, read from `channels` on each
  run, so `.slipway.json` never lists them

A channel named with a common word, such as `release`, holds every task that
uses the word. Edit the task, or set `mirror=no` on it. A wrong hold costs a
look; a public issue can't be unpublished.

### Linked tasks and closing

A task is linked to issue N when it has the label `github=owner/name#N`, or a
reply that starts `Mirrored to GitHub:` and links
`github.com/owner/name/issues/N`. A label or reply that names another
repository, or two that name different issues, makes the task skipped, to
check by hand.

When a linked task is completed or canceled and its issue is still open,
`-apply` closes the issue with a one-line comment, as completed or as not
planned. A failed task isn't read, so its issue stays open.

### The plan

`-plan path` writes the opens and closes to `path`, mode 0600: each task's ID,
the SHA-256 of its text, the action, and for a close the issue number. It
holds no task text.

`-apply path` reads the board again and decides each task afresh. It acts on a
plan entry only when the task still gets the same action, the same issue for
a close, and its text has the same hash. Any other entry is refused and
reported, and a task not in the plan is never touched. An edit, a `mirror=no`
or a move back to waiting after the plan was made stops that task.

Closes run first. Opens run one at a time: `gh issue create`, then `vercel
board label <id> github=owner/name#N --if-unset github`, so the next run finds
the task linked. If the issue opens and the label write fails, `-apply` prints
the issue's URL and the label to set by hand, stops, and exits non-zero.
Without that label the next plan would open the task again.

`-apply` opens nothing unless `whoami` says the account may label tasks in the
channel.

There is no MCP tool for the mirror. A client set to approve every tool would
publish issues without asking.

### What the mirror runs

Every call runs without a shell. Board calls end in `--json --url <board>`.

| Call | When |
| --- | --- |
| `vercel board channels [--after <cursor>]` | each run, up to 10 pages |
| `vercel board tasks --state open -n 100 [--after <cursor>]` | each run, up to 10 pages |
| `vercel board read <channel> -n 100 --label 'board.task=completed\|canceled'` | each run |
| `vercel board read <message id>` | each task in the channel with replies and no `github` label |
| `vercel board whoami` | `-apply`, before the first open |
| `vercel board label <message id> github=<owner/name#N> --if-unset github` | `-apply`, after each open |
| `gh issue view <N> --repo <owner/name> --json state` | each close |
| `gh issue create --repo <owner/name> --title=<title> --label=<label> --body-file -` | `-apply`, each open, with the body on stdin |
| `gh issue close <N> --repo <owner/name> --reason=<reason> --comment=<comment>` | `-apply`, each close |

### Mirror limits

- **1,000 open tasks.** Past 10 pages of 100, the newest open tasks are left
  out of that run, and the output says so.
- **100 finished tasks.** A linked task that finished before the channel's
  100 latest completed or canceled ones isn't closed.
- **10 pages of channels.** The hold rule needs every channel's name, so a
  board with more stops the run.
