# Board view

`slipway serve -board-url <url>` shows a Vercel Board as a page: at `/board/`
on loopback, next to the Builds page, and as a read-only link a phone on the
tailnet can open. slipway reads the board through the `vercel` CLI, as
whoever the CLI is signed in as, and never writes to it. It keeps no copy on
disk; the last read is held in memory.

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

slipway runs four read verbs of `vercel board` and refuses any other before a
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
