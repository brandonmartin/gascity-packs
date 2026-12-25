#!/usr/bin/env python3
"""Read-only diagnostics for the slack pack: adapters, bindings, recent traffic.

Replaces the curl-jq one-liners that pile up while debugging:

    GET /extmsg/adapters
    GET /extmsg/bindings?session_id=...
    GET /events?type=extmsg.inbound
    GET /events?type=extmsg.outbound

Default output is a human-readable summary. ``--json`` prints the same
data as a single object for scripting. ``--session`` narrows the
binding + recent-activity views to one session.

The reads run at the same time under one ``--timeout`` for the whole
command. Without ``--since`` each event list starts with a short window
and widens while time is left; the output names the window really read.
"""

from __future__ import annotations

import argparse
import json
import sys
import threading
import time
from datetime import datetime, timezone
from typing import Any, Callable

import slack_intake_common as common

# Well below the 50 to 60 s a caller usually allows: a command that is killed
# from outside prints nothing, not even why it could not read.
_DEFAULT_TIMEOUT_S = 20.0

# Event windows tried in order when --since is not given.
_DEFAULT_WINDOWS = (*common._INBOUND_SCAN_WINDOWS, "168h")


# Every read below returns (items, error). Returning a bare [] for both "the
# city has none of these" and "the read failed" is what made dr-3lhmr's outage
# unreadable from its own output: a status tool reported zero inbound events
# while the events endpoint had not answered at all, and zero is a measurement
# nobody took. The two answers are kept apart from here to the rendered line.


def _read(fetch) -> tuple[list[dict[str, Any]], str]:
    """Run one API read. Returns (items, "") or ([], why it could not be read)."""
    try:
        res = fetch()
    except common.GCAPIError as exc:
        return [], str(exc)
    items = res.get("items", ()) if isinstance(res, dict) else ()
    if items is None:
        items = []
    if not isinstance(items, list) or not all(isinstance(item, dict) for item in items):
        return [], f"unexpected response shape: {json.dumps(res)[:200]}"
    return list(items), ""


class _Reader(threading.Thread):
    """One section's reads, on a thread the command is free to leave behind.

    ``windows`` are read in order until one returns ``limit`` items, the
    deadline passes or a read fails. ``answer`` keeps the widest read that
    succeeded, so a wider read that does not finish costs only the widening.
    The thread is a daemon: a socket timeout bounds each socket operation,
    not the whole read, so only leaving the thread bounds the command.
    """

    def __init__(self, url_for: Callable[[Any], str], *, windows: tuple,
                 limit: int, deadline: float, timeout: float) -> None:
        super().__init__(daemon=True)
        self._url_for = url_for
        self._windows = windows
        self._limit = limit
        self._deadline = deadline
        self._timeout = timeout
        self.answer: tuple[list[dict[str, Any]], Any] | None = None
        self.error = ""
        self.finished = False
        self.start()

    def run(self) -> None:
        try:
            for window in self._windows:
                url = self._url_for(window)
                items, error = _read(lambda: common._request(
                    "GET", url, csrf=False, timeout=self._timeout))
                if error:
                    self.error = error
                    break
                self.answer = (items, window)
                # A full slice is already the newest ``limit`` events; a wider
                # window would only return them again.
                if len(items) >= self._limit or time.monotonic() >= self._deadline:
                    break
        except Exception as exc:  # reported as unreadable, never lost in a thread
            self.error = f"{type(exc).__name__}: {exc}"
        self.finished = True

    def result(self) -> tuple[tuple[list[dict[str, Any]], Any] | None, str]:
        """Wait up to the deadline. Returns (answer or None, why it stopped)."""
        self.join(max(0.0, self._deadline - time.monotonic()))
        finished = self.finished  # read first: once set, the rest is final
        answer, error = self.answer, self.error
        if not finished or not error:
            error = (f"timed out after {self._timeout:g}s "
                     "(--timeout bounds the whole command)")
        return answer, error


def collect_status(*, session: str, since: str | None, limit: int,
                   timeout: float = _DEFAULT_TIMEOUT_S) -> dict[str, Any]:
    """Gather the read-only state used by both human and JSON renderers.

    ``since=None`` widens through _DEFAULT_WINDOWS; any string, including
    "" for the full history, is read exactly as given.
    """
    deadline = time.monotonic() + timeout
    city = f"{common.gc_api_base()}/v0/city/{common.gc_city_name()}"
    windows = _DEFAULT_WINDOWS if since is None else (since,)

    def _reader(url_for: Callable[[Any], str], read_windows: tuple = (None,)) -> _Reader:
        return _Reader(url_for, windows=read_windows, limit=limit,
                       deadline=deadline, timeout=timeout)

    def _events(event_type: str) -> _Reader:
        def url_for(window: str) -> str:
            qs = [f"type={event_type}", f"limit={limit}"]
            if window:
                qs.append(f"since={window}")
            return f"{city}/events?" + "&".join(qs)
        return _reader(url_for, windows)

    # All reads start before any is waited for, and each is recorded on its
    # own, so one endpoint that cannot answer costs its own line and nothing
    # else (dr-3lhmr, gp-o1422k).
    readers = {
        "adapters": _reader(lambda _: f"{city}/extmsg/adapters"),
        "events.inbound": _events("extmsg.inbound"),
        "events.outbound": _events("extmsg.outbound"),
    }
    if session:
        readers["bindings"] = _reader(
            lambda _: f"{city}/extmsg/bindings?session_id={session}")

    sections: dict[str, list[dict[str, Any]]] = {}
    unreadable: dict[str, str] = {}
    read_windows: dict[str, str | None] = {}
    not_widened: dict[str, str] = {}
    for name, reader in readers.items():
        answer, stopped = reader.result()
        if answer is None:
            sections[name] = []
            unreadable[name] = stopped
            continue
        sections[name], window = answer
        if not name.startswith("events."):
            continue
        read_windows[name.removeprefix("events.")] = window or None
        if since is None and window != windows[-1] and len(sections[name]) < limit:
            not_widened[name] = stopped

    inbound = sections["events.inbound"]
    outbound = sections["events.outbound"]
    if session:
        inbound = [
            e for e in inbound
            if (e.get("payload") or {}).get("target_session") == session
        ]
        outbound = [
            e for e in outbound
            if (e.get("payload") or {}).get("session") == session
        ]

    if since is None:
        # The narrowest window read, so the one key never claims more than
        # either list covers; ``windows`` has each list's own.
        shown = min(read_windows.values(), key=windows.index, default=None)
    else:
        shown = since or None

    return {
        "adapters": sections["adapters"],
        "session": session,
        "bindings": sections.get("bindings", []),
        "events": {
            "since": shown,
            "windows": read_windows,
            "not_widened": not_widened,
            "limit": limit,
            "inbound": inbound,
            "outbound": outbound,
        },
        "unreadable": unreadable,
    }


def _event_time(evt: dict[str, Any]) -> datetime | None:
    """Return an event's timestamp normalized to UTC, when available."""
    for field in ("ts", "emitted_at", "created_at"):
        value = evt.get(field)
        if not isinstance(value, str) or not value:
            continue
        try:
            parsed = datetime.fromisoformat(value.replace("Z", "+00:00"))
        except ValueError:
            continue
        if parsed.tzinfo is None:
            parsed = parsed.replace(tzinfo=timezone.utc)
        return parsed.astimezone(timezone.utc)
    return None


def _event_sort_key(evt: dict[str, Any]) -> datetime:
    """Sort parseable events by timestamp; keep undated events first."""
    return _event_time(evt) or datetime.min.replace(tzinfo=timezone.utc)


def _fmt_event(direction: str, evt: dict[str, Any]) -> str:
    payload = evt.get("payload") or {}
    event_time = _event_time(evt)
    if event_time is None:
        raw_time = next((evt.get(field) for field in ("ts", "emitted_at", "created_at")
                         if isinstance(evt.get(field), str) and evt.get(field)), "")
        timestamp = raw_time[11:19]
    elif event_time.date() != datetime.now(timezone.utc).date():
        timestamp = event_time.strftime("%Y-%m-%d %H:%M:%S")
    else:
        timestamp = event_time.strftime("%H:%M:%S")
    conv = payload.get("conversation_id") or "?"
    if direction == "in":
        target = payload.get("target_session") or payload.get("actor") or "?"
        return f"in   {timestamp:>19}  {conv}  → {target}"
    target = payload.get("session") or evt.get("subject") or "?"
    return f"out  {timestamp:>19}  {conv}  ← {target}"


def format_status(status: dict[str, Any]) -> str:
    lines: list[str] = []
    unreadable = status.get("unreadable") or {}

    adapters = status["adapters"]
    if "adapters" in unreadable:
        lines.append(f"Adapters:  (UNREADABLE: {unreadable['adapters']})")
    elif adapters:
        lines.append("Adapters:")
        for a in adapters:
            provider = a.get("provider") or "?"
            account = a.get("account_id") or "?"
            name = a.get("name") or ""
            tail = f" (name={name})" if name else ""
            lines.append(f"  {provider}/{account}{tail}")
    else:
        lines.append("Adapters:  (none registered — slack inbound + outbound publishing won't work)")

    events = status["events"]
    inbound = events["inbound"]
    outbound = events["outbound"]
    windows = events["windows"]
    distinct = set(windows.values())
    lines.append("")
    if len(distinct) == 1:
        window = distinct.pop() or f"last {events['limit']}"
        lines.append(f"Events ({window}):")
    else:
        lines.append("Events:")
    for label, key, items in (("inbound: ", "events.inbound", inbound),
                              ("outbound:", "events.outbound", outbound)):
        if key in unreadable:
            lines.append(f"  {label} (UNREADABLE: {unreadable[key]})")
        else:
            line = f"  {label} {len(items)}"
            notes = []
            if len(set(windows.values())) > 1:
                notes.append(f"since {windows[key.removeprefix('events.')]}")
            if key in events["not_widened"]:
                notes.append(f"wider window not read: {events['not_widened'][key]}")
            if notes:
                line += f"  ({'; '.join(notes)})"
            lines.append(line)

    if status["session"]:
        lines.append("")
        lines.append(f"Session {status['session']}:")
        bindings = status["bindings"]
        if "bindings" in unreadable:
            lines.append(f"  bindings: (UNREADABLE: {unreadable['bindings']})")
        elif not bindings:
            lines.append("  bindings: (none)")
        else:
            lines.append("  bindings:")
            for b in bindings:
                conv = b.get("Conversation") or {}
                cid = conv.get("conversation_id") or "?"
                kind = conv.get("kind") or "?"
                bstatus = b.get("Status") or "?"
                lines.append(f"    {cid}  kind={kind}  status={bstatus}")

    recent = []
    for evt in sorted(inbound, key=_event_sort_key)[-5:]:
        recent.append(("in", evt))
    for evt in sorted(outbound, key=_event_sort_key)[-5:]:
        recent.append(("out", evt))
    recent.sort(key=lambda pair: _event_sort_key(pair[1]))
    if recent:
        lines.append("")
        lines.append("Recent activity:")
        for direction, evt in recent[-10:]:
            lines.append("  " + _fmt_event(direction, evt))

    return "\n".join(lines)


def main(argv: list[str]) -> int:
    parser = argparse.ArgumentParser(
        description="Show slack pack status: adapters, bindings, recent traffic",
    )
    parser.add_argument("--session", default="",
                        help="Restrict bindings + activity to a single session id")
    # Bounded by default: the events endpoint walks newest-first and stops only
    # at --limit matches, which rare Slack traffic never reaches, so an empty
    # window read the whole history and every archive past the client timeout.
    parser.add_argument("--since", default=None,
                        help="Event window (e.g. 5m, 1h), read as given. "
                             f"Default: try {', '.join(_DEFAULT_WINDOWS)} in turn "
                             "while fewer than --limit events match and time is "
                             "left. Pass --since '' to read the full history.")
    parser.add_argument("--timeout", type=float, default=_DEFAULT_TIMEOUT_S,
                        help="Seconds for all reads together. What has not answered "
                             f"is reported as unreadable. Default: {_DEFAULT_TIMEOUT_S:g}")
    parser.add_argument("--limit", type=int, default=50,
                        help="Max events to scan per direction. Default: 50")
    parser.add_argument("--json", dest="as_json", action="store_true",
                        help="Emit machine-readable JSON")
    args = parser.parse_args(argv)

    if args.limit < 1:
        raise SystemExit("--limit must be a positive integer")
    if not 0 < args.timeout <= 3600:  # also refuses nan
        raise SystemExit("--timeout must be more than 0 and at most 3600 seconds")

    try:
        status = collect_status(
            session=args.session.strip(),
            since=None if args.since is None else args.since.strip(),
            limit=args.limit,
            timeout=args.timeout,
        )
    except common.GCAPIError as exc:
        raise SystemExit(str(exc)) from exc

    if args.as_json:
        print(json.dumps(status, indent=2, sort_keys=True))
    else:
        print(format_status(status))

    # 0 every section was read, 2 at least one could not be. A status tool that
    # exits 0 while blind to a section is asserting a state it never observed;
    # the sections it DID read are still printed above, because the failure of
    # one read is not a reason to withhold the others.
    return 2 if status.get("unreadable") else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
