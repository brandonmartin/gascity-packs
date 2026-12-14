#!/usr/bin/env python3
"""Upload a file to a named Slack channel or the session's binding.

Bound uploads use gc by default. Named channels use the same gc-first
routing as publish-to-channel. Only a pre-post refusal permits fallback
to the adapter, where there is no transcript or peer fanout.

Either path delegates to the adapter (``adapter/``, pack-relative),
which handles Slack's three-step files-upload-v2 protocol
(``files.getUploadURLExternal`` → ``POST`` bytes →
``files.completeUploadExternal``).

The bot token must hold the ``files:write`` scope. Without it, the
adapter returns ``failure_kind=auth`` with ``error=missing_scope`` and
the post falls through cleanly (no exception); the user can grant the
scope without restarting anything and the next upload picks it up.

Files post under the bot's default identity, NOT the per-session
``chat:write.customize`` identity — Slack's file-upload API doesn't
honor that override on the file post itself. Use a chat reply
(``gc slack reply-current``) when identity matters more than the file
preview, or pair an upload with a follow-up reply.
"""

from __future__ import annotations

import argparse
import json
import os
import pathlib
import re
import sys

import slack_intake_common as common
import slack_mrkdwn


def _resolve_conversation(session_id: str) -> dict[str, str]:
    binding = common.look_up_binding(session_id)
    if not binding:
        raise SystemExit(
            f"session {session_id!r} has no active extmsg binding; "
            f"run `gc slack bind-dm` or `gc slack bind-room` first")
    return {
        "scope_id": binding.get("scope_id", common.gc_city_name()),
        "provider": binding.get("provider", "slack"),
        "account_id": binding.get("account_id",
                                  os.environ.get("SLACK_WORKSPACE_ID", "")),
        "conversation_id": binding.get("conversation_id", ""),
        "kind": binding.get("kind", "dm"),
    }


def _share_details(result: dict, via: str, channel: str, thread_ts: str) -> dict:
    """Keep the original result and expose one shape across both transports."""
    delivered, _ = common.interpret_publish_receipt(result)
    if not delivered:
        return {}
    receipt = result.get("Receipt") or result.get("receipt") or result
    file_id = receipt.get("FileID") or receipt.get("file_id")
    if not file_id:
        return {}
    details = {"file_id": file_id, "status": "accepted, not confirmed"}
    if via == "gc" and not (receipt.get("MessageID") or receipt.get("message_id")):
        receipt = common.lookup_upload_receipt(file_id, channel, thread_ts)
    ts = receipt.get("MessageID") or receipt.get("message_id")
    if (receipt.get("status", "confirmed") == "confirmed" and isinstance(ts, str)
            and re.fullmatch(r"[0-9]+[.][0-9]+", ts) and ts != thread_ts):
        details.update(message_ts=ts, status="confirmed")
    if receipt.get("reference_marker"):
        details["reference_marker"] = receipt["reference_marker"]
    return details


def main(argv: list[str]) -> int:
    parser = argparse.ArgumentParser(
        description="Upload a file to a named or bound Slack channel "
                    "via the local adapter (files-upload-v2)",
    )
    parser.add_argument("--file", dest="file_path", required=True,
                        help="Path to the local file to upload.")
    parser.add_argument("--session", default="",
                        help="Session to credit for this upload. "
                             "Defaults to the current session ($GC_SESSION_ID).")
    parser.add_argument("--filename", default="",
                        help="Override the displayed filename. Defaults to "
                             "basename(--file).")
    parser.add_argument("--title", default="",
                        help="Display title in Slack. Defaults to filename.")
    parser.add_argument("--initial-comment", default="",
                        help="Comment posted alongside the file (acts as the "
                             "message body for threading purposes).")
    parser.add_argument("--thread-ts", default="",
                        help="Slack message ts to thread under. Mutually "
                             "exclusive with --thread-current.")
    parser.add_argument("--thread-current", action="store_true",
                        help="Thread under the latest inbound for this session, "
                             "at that inbound's thread root when it was itself "
                             "a thread reply (same logic as `gc slack "
                             "reply-current`). Mutually exclusive with "
                             "--thread-ts.")
    parser.add_argument("--idempotency-key", default="",
                        help="Use a unique key per upload. Check Slack before "
                             "retrying after 2 minutes or an adapter restart.")
    parser.add_argument(
        "--raw", action="store_true",
        help=("Send --initial-comment verbatim, skipping the accidental-"
              "mrkdwn guard (by default, tildes that would pair into "
              "unintended Slack strikethrough are neutralized; deliberate "
              "~word~ wrapping and code spans always pass through)."))
    common.add_channel_routing(parser, required=False)
    args = parser.parse_args(argv)

    if args.thread_ts and args.thread_current:
        raise SystemExit("pass --thread-ts OR --thread-current, not both")

    named = args.conversation_id is not None
    if named and args.thread_current:
        raise SystemExit("use --thread-ts with --conversation-id, not --thread-current")
    if not named and (args.kind or args.via == "auto"):
        raise SystemExit("--kind and --via auto require --conversation-id")

    file_path = pathlib.Path(args.file_path).expanduser().resolve()
    if not file_path.exists():
        raise SystemExit(f"file not found: {file_path}")
    if not file_path.is_file():
        raise SystemExit(f"not a regular file: {file_path}")

    session_id = (args.session or "").strip()
    if not session_id:
        try:
            session_id = common.current_session_id()
        except common.GCAPIError as exc:
            raise SystemExit(str(exc)) from exc

    if named:
        conv = common.named_conversation(args.conversation_id, args.kind)
    else:
        conv = _resolve_conversation(session_id)
    if not conv.get("conversation_id"):
        raise SystemExit(
            f"session {session_id!r} binding has no conversation_id "
            "(corrupt binding record?)")

    initial_comment = args.initial_comment
    if initial_comment and not args.raw:
        # gp-o42: the comment renders as mrkdwn alongside the file.
        initial_comment = slack_mrkdwn.escape_accidental_mrkdwn(initial_comment)

    thread_ts = args.thread_ts.strip()
    if args.thread_current:
        match = common.find_latest_inbound_thread_for_session(session_id)
        if not match:
            raise SystemExit(
                f"session {session_id!r} has no inbound to thread under; "
                "pass --thread-ts <ts> explicitly or omit threading")
        mid, thread_root, _conv = match
        # Same anchoring as `gc slack reply-current --thread-current`, which
        # help.md promises: a thread-reply inbound anchors at its thread
        # ROOT, since a thread_ts pointing at a child strands the upload
        # outside the thread the human is reading (gp-i62). An unthreaded
        # inbound still anchors at its own ts.
        thread_ts = thread_root or mid

    def via_gc() -> dict:
        return common.upload_via_gc_outbound_file(
            session_id=session_id, **conv, file_path=str(file_path),
            filename=args.filename, initial_comment=initial_comment,
            thread_ts=thread_ts, title=args.title, idempotency_key=args.idempotency_key,
        )

    def via_adapter() -> dict:
        return common.upload_via_adapter(
            session_id=session_id, conversation_id=conv["conversation_id"],
            kind=conv["kind"], file_path=str(file_path), filename=args.filename,
            initial_comment=initial_comment, thread_ts=thread_ts, title=args.title,
            idempotency_key=args.idempotency_key,
        )

    if named:
        via, result = common.route_named_channel(
            args.via or "auto", conv["conversation_id"], via_gc, via_adapter)
    else:
        via = args.via or "gc"
        try:
            result = via_adapter() if via == "adapter" else via_gc()
        except (common.AdapterError, common.GCAPIError) as exc:
            raise SystemExit(str(exc)) from exc

    print(json.dumps({
        "session_id": session_id,
        "conversation_id": conv["conversation_id"],
        "kind": conv["kind"],
        "file_path": str(file_path),
        "thread_ts": thread_ts,
        "via": via,
        **_share_details(result, via, conv["conversation_id"], thread_ts),
        "result": result,
    }, indent=2))
    if named:
        delivered, failure = common.interpret_publish_receipt(result)
        if not delivered:
            print(f"slack upload failed: delivered=false failure_kind={failure or 'unknown'}",
                  file=sys.stderr)
            return 1
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
