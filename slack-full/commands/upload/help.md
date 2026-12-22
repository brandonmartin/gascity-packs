# gc slack upload

Upload a local file into the session's bound Slack channel or name the
destination with `--conversation-id`. Both routes try gc by default so
the room transcript and peer notifications include the upload.

A named destination bypasses session binding lookup, even if the session
has a different channel bound. Its default `--via auto` uses the same
rules as `publish-to-channel`. If gc refuses the target for lack of a
binding or room participation, or the connection to gc is refused, the
command warns and posts directly to the adapter. Room peers miss that
notification. Timeouts and unclear failures never trigger a second post.

Either way the local adapter handles Slack's three-step
files-upload-v2 protocol (`files.getUploadURLExternal` →
`POST bytes` → `files.completeUploadExternal`).

Use this instead of describing a file in text — Slack renders the
upload inline (image preview, syntax-highlighted snippet, etc.) and
keeps it discoverable in the channel's Files tab.

## Usage

```
# Plain upload into the bound channel, no thread
gc slack upload --file ./out/plot.png

# With a comment that acts as the message body
gc slack upload --file ./out/plot.png --initial-comment "latest run, n=512"

# Threaded under the most recent inbound (parallels reply-current)
gc slack upload --file ./out/plot.png --thread-current

# Threaded under a specific message ts
gc slack upload --file ./out/plot.png --thread-ts 1730000000.123456

# Upload directly into a specified thread with a retry key
gc slack upload --file ./out/plot.png --conversation-id C12345678 \
  --thread-ts 1730000000.123456 --idempotency-key plot-run-42

# Override displayed filename / title
gc slack upload --file /tmp/raw.csv --filename results.csv --title "Run 42 metrics"
```

## Flags

- `--file PATH` — local file to upload (required).
- `--session SID` — session to credit. Defaults to `$GC_SESSION_ID`.
- `--conversation-id ID` — explicit Slack destination. Requires
  `SLACK_WORKSPACE_ID`. Use `--thread-ts` to reply in this channel.
  `--thread-current` is available only for bound uploads.
- `--kind room|dm|thread` — conversation kind for a named destination.
  Defaults to `room`.
- `--filename NAME` — override displayed filename (defaults to
  `basename(--file)`).
- `--title TITLE` — display title in Slack (defaults to filename).
- `--initial-comment TEXT` — comment posted alongside the file. Acts
  as the message body for threading purposes.
- `--thread-ts TS` — Slack message ts to thread under. Mutually
  exclusive with `--thread-current`.
- `--thread-current` — thread under the latest inbound for this
  session, at that inbound's thread root when it was itself a thread
  reply — same logic as `gc slack reply-current`. That anchor is the
  conversation's newest inbound, not provably the message being
  answered: in a busy shared channel someone else's threaded message
  can arrive first and become the anchor. Pass `--thread-ts <ts>` when
  the anchor has to be exact.
- `--idempotency-key KEY` — give one logical upload a unique retry key.
- `--via auto|gc|adapter` — `auto` is for named destinations only. `gc`
  never falls back and remains the default for bound uploads. `adapter`
  bypasses gc room recording and peer fanout.

## Reading the receipt and retrying safely

The JSON includes the actual `via` route and raw `result`. On acceptance,
`file_id` identifies the file. A confirmed post also has `message_ts`,
the Slack timestamp to use for replies. `thread_ts` is the requested parent.
If the post is slow to appear or history cannot be read, the status is
**accepted, not confirmed**. Slack accepted the file. Do not send it again
to obtain a timestamp.

The adapter allows 28 seconds for a gc request and up to 58 seconds
when the CLI contacts it directly. The transfer leaves one second for
completion. Readback uses only the time remaining after Slack accepts the
upload. A timeout before the completion call leaves the retry key free.

With a key, the adapter remembers the result for **two minutes** in memory.
A matching retry shares the original upload and can recheck an unseen
message. A changed file, channel, thread or comment conflicts. If the final
Slack response was lost, completion is unknown. Check the channel and use
only the original key for a retry within that window. Unkeyed attempts
are independent uploads.

After expiry or an adapter restart, check Slack before sending again.
Look in the channel or the specified thread for the file and the comment
marker `_ref:<first 12 hex digits of SHA-256 of the key>_`. The marker
appears even with an empty comment. If it would exceed the text limit,
the original comment is sent and `reference_marker` is `skipped_too_long`.
An absent marker leaves delivery uncertain.

## Required Slack scope

The bot token needs **`files:write`**. Without it the adapter returns
`{delivered: false, failure_kind: "auth", error: "missing_scope"}`
and prints the receipt — no exception is raised. Steps to grant:

1. api.slack.com → your app → **OAuth & Permissions**
2. Bot Token Scopes → add `files:write`
3. **Reinstall to Workspace**

No restart needed; the next `gc slack upload` picks up the scope.

## Upload path

The adapter reads files only under `FILE_UPLOAD_ROOT`. An outside path or a
symlink that escapes the root returns `failure_kind: "invalid_path"`; the
command exits non-zero and the receipt names the configured root and requested
path. Slack authentication failures continue to use `failure_kind: "auth"`.

## Identity caveat

Files post under the bot's default identity, NOT the per-session
`chat:write.customize` identity. Slack's file-upload API doesn't
honor that override on the file post itself. If identity matters
more than the file preview, post the file with `gc slack upload`
and follow up with `gc slack reply-current` containing the
explanatory text — that reply will carry the per-session identity.

## How it works

1. Uses the named channel if supplied. Otherwise resolves the session's
   active extmsg binding.
2. **`--via gc`** — POSTs the file metadata to
   `/v0/city/{city}/extmsg/outbound-file`. gc verifies the binding,
   hands off to the adapter via the FileTransportAdapter interface,
   appends an outbound transcript entry, and emits an
   `extmsg.outbound` event so peer sessions receive a nudge.
3. **`--via adapter`** — POSTs `{session_id, conversation, file_path,
   filename, initial_comment, reply_to_message_id, title}` directly
   to the adapter's `/publish-file` endpoint. No transcript record,
   no peer fanout.
4. The adapter looks for the exact file ID in `conversations.history`
   or `conversations.replies` with bounded retries. For gc receipts that
   omit the timestamp, the CLI reads the cached details with a private
   GET to `/publish-file`. A lookup miss leaves the upload accepted.

## Examples

```bash
# PL session: upload a generated plot threaded under the human's request
gc slack upload --file out/snr_plot.png \
                --initial-comment "snr vs t for 50 inj/rec runs" \
                --thread-current

# cos session: post a status digest with attached CSV
gc slack upload --file /tmp/digest.csv --title "overnight digest"
```

Formatting guard: tildes that would accidentally pair into Slack
strikethrough (e.g. "~$58.5k … ~$16.5k" — tilde as "approximately") are
neutralized by default with a visually identical substitute (U+223C).
Deliberate tight-wrapped `~word~` strikethrough, code spans, lone
tildes, and every other formatting character pass through untouched.
"Lone" counts per line, though: two home-relative paths on one line
(`rsync ~/a ~/b`) can pair, so both are substituted — put twin paths in
a code span, or pass --raw to send --initial-comment byte-for-byte
verbatim.
