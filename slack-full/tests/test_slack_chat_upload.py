"""Tests for slack upload's gc-vs-adapter routing path.

Mirror of ``test_slack_chat_reply_current``: by default ``gc slack
upload`` routes through gc's ``/extmsg/outbound-file`` so transcript
recording + peer fanout fire. ``--via adapter`` is preserved as the
diagnostic path that hits the local adapter directly.
"""

from __future__ import annotations

import json
import pathlib
import sys
import urllib.parse
from typing import Any

import pytest

PACK_DIR = pathlib.Path(__file__).resolve().parent.parent
SCRIPTS_DIR = PACK_DIR / "scripts"
sys.path.insert(0, str(SCRIPTS_DIR))


@pytest.fixture(autouse=True)
def _isolate_env(monkeypatch: pytest.MonkeyPatch, tmp_path: pathlib.Path) -> None:
    monkeypatch.setenv("GC_CITY_NAME", "test-city")
    monkeypatch.setenv("GC_CITY_PATH", str(tmp_path))
    monkeypatch.setenv("GC_API_BASE_URL", "http://127.0.0.1:8372")
    monkeypatch.setenv("SLACK_WORKSPACE_ID", "T0TESTWS")
    monkeypatch.setenv("GC_SESSION_ID", "gc-test-session")
    monkeypatch.delenv("GC_SLACK_ADAPTER_ENV", raising=False)


def _import_modules():
    for name in ("slack_chat_upload", "slack_intake_common"):
        sys.modules.pop(name, None)
    import slack_intake_common  # type: ignore
    import slack_chat_upload  # type: ignore
    return slack_chat_upload, slack_intake_common


def _fake_binding() -> dict[str, str]:
    return {
        "scope_id": "test-city",
        "provider": "slack",
        "account_id": "T0TESTWS",
        "conversation_id": "C0123ROOM",
        "kind": "room",
    }


def _make_file(tmp_path: pathlib.Path) -> pathlib.Path:
    p = tmp_path / "report.txt"
    p.write_text("payload bytes", encoding="utf-8")
    return p


def test_default_via_routes_through_gc_outbound_file(
    monkeypatch: pytest.MonkeyPatch,
    tmp_path: pathlib.Path,
    capsys: pytest.CaptureFixture[str],
) -> None:
    upload, common = _import_modules()
    captured: dict[str, Any] = {}

    def fake_request(method: str, url: str, body: dict[str, Any] | None = None,
                     *, csrf: bool = True, timeout: float = 30.0) -> dict[str, Any]:
        if method == "GET":
            assert "/publish-file?" in url and body is None
            return {}
        captured["method"] = method
        captured["url"] = url
        captured["body"] = body
        captured["csrf"] = csrf
        return {"Receipt": {"Delivered": True, "FileID": "F123"}}

    monkeypatch.setattr(common, "_request", fake_request)
    monkeypatch.setattr(common, "look_up_binding", lambda _sid: _fake_binding())

    file_path = _make_file(tmp_path)
    exit_code = upload.main([
        "--file", str(file_path),
        "--session", "gc-test-session",
        "--initial-comment", "hi peers",
    ])
    assert exit_code == 0
    assert captured["method"] == "POST"
    assert captured["url"] == (
        "http://127.0.0.1:8372/v0/city/test-city/extmsg/outbound-file"
    )
    assert captured["csrf"] is True
    body = captured["body"]
    assert body["session_id"] == "gc-test-session"
    assert body["conversation"]["conversation_id"] == "C0123ROOM"
    assert body["file_path"] == str(file_path.resolve())
    assert body["initial_comment"] == "hi peers"

    out = json.loads(capsys.readouterr().out)
    assert out["via"] == "gc"


def test_via_adapter_keeps_direct_adapter_path(
    monkeypatch: pytest.MonkeyPatch,
    tmp_path: pathlib.Path,
    capsys: pytest.CaptureFixture[str],
) -> None:
    upload, common = _import_modules()
    captured: dict[str, Any] = {}

    def fake_request(method: str, url: str, body: dict[str, Any] | None = None,
                     *, csrf: bool = True, timeout: float = 30.0) -> dict[str, Any]:
        if method == "GET":
            assert "/publish-file?" in url and body is None
            return {}
        captured["method"] = method
        captured["url"] = url
        captured["body"] = body
        captured["csrf"] = csrf
        return {"delivered": True, "file_id": "F999"}

    monkeypatch.setattr(common, "_request", fake_request)
    monkeypatch.setattr(common, "look_up_binding", lambda _sid: _fake_binding())

    file_path = _make_file(tmp_path)
    exit_code = upload.main([
        "--file", str(file_path),
        "--session", "gc-test-session",
        "--via", "adapter",
    ])
    assert exit_code == 0
    assert captured["url"].endswith("/publish-file")
    # No /extmsg/ prefix — adapter-direct path bypasses gc entirely.
    assert "/extmsg/" not in captured["url"]

    out = json.loads(capsys.readouterr().out)
    assert out["via"] == "adapter"
    assert captured["body"]["timeout_seconds"] == 58


def test_thread_ts_and_idempotency_propagate_through_gc_path(
    monkeypatch: pytest.MonkeyPatch,
    tmp_path: pathlib.Path,
) -> None:
    upload, common = _import_modules()
    captured: dict[str, Any] = {}

    def fake_request(method: str, url: str, body: dict[str, Any] | None = None,
                     *, csrf: bool = True, timeout: float = 30.0) -> dict[str, Any]:
        if method == "GET":
            assert "/publish-file?" in url and body is None
            return {}
        captured["body"] = body
        return {"Receipt": {"Delivered": True, "FileID": "F1"}}

    monkeypatch.setattr(common, "_request", fake_request)
    monkeypatch.setattr(common, "look_up_binding", lambda _sid: _fake_binding())

    file_path = _make_file(tmp_path)
    upload.main([
        "--file", str(file_path),
        "--session", "gc-test-session",
        "--thread-ts", "1700000.000100",
        "--idempotency-key", "up-42",
        "--title", "Run 7",
        "--filename", "out.txt",
    ])
    body = captured["body"]
    assert body["reply_to_message_id"] == "1700000.000100"
    assert body["idempotency_key"] == "up-42"
    assert body["title"] == "Run 7"
    assert body["filename"] == "out.txt"


def _upload_thread_current(
    monkeypatch: pytest.MonkeyPatch,
    tmp_path: pathlib.Path,
    lookup: Any,
) -> dict[str, Any]:
    """Run `upload --thread-current` against a stubbed thread lookup."""
    upload, common = _import_modules()
    captured: dict[str, Any] = {}

    def fake_request(method: str, url: str, body: dict[str, Any] | None = None,
                     *, csrf: bool = True, timeout: float = 30.0) -> dict[str, Any]:
        if method == "GET":
            assert "/publish-file?" in url and body is None
            return {}
        captured["body"] = body
        return {"Receipt": {"Delivered": True, "FileID": "F2"}}

    monkeypatch.setattr(common, "_request", fake_request)
    monkeypatch.setattr(common, "look_up_binding", lambda _sid: _fake_binding())
    monkeypatch.setattr(
        common, "find_latest_inbound_thread_for_session", lookup)

    file_path = _make_file(tmp_path)
    upload.main([
        "--file", str(file_path),
        "--session", "gc-test-session",
        "--thread-current",
    ])
    return captured["body"]


def test_thread_current_unwraps_helper_tuple(
    monkeypatch: pytest.MonkeyPatch,
    tmp_path: pathlib.Path,
) -> None:
    """Regression for the gc-j8h live-smoke bug.

    The lookup returns a tuple; the upload script must extract the ts
    rather than passing the whole tuple as `thread_ts`. Without the
    unpack, gc rejects the request with a 422 because
    `reply_to_message_id` arrives on the wire as a list instead of a
    string.
    """
    body = _upload_thread_current(
        monkeypatch, tmp_path,
        lambda _sid: ("1777779766.848799", "", _fake_binding()))
    # Critical: a plain string, NOT the lookup tuple.
    assert body["reply_to_message_id"] == "1777779766.848799"
    assert isinstance(body["reply_to_message_id"], str)


def test_thread_current_anchors_at_thread_root(
    monkeypatch: pytest.MonkeyPatch,
    tmp_path: pathlib.Path,
) -> None:
    """`upload --thread-current` anchors at the ROOT ts of a thread-reply
    inbound, matching `reply-current --thread-current`.

    upload/help.md promises "same logic as `gc slack reply-current`". While
    upload consumed the mid-only wrapper, a thread-reply inbound anchored
    the upload at the child's own ts — Slack hangs threads off the parent,
    so the file stranded outside the thread the human was reading (gp-i62)
    and the parity claim was false.
    """
    body = _upload_thread_current(
        monkeypatch, tmp_path,
        lambda _sid: ("1786291407.960839", "1786250478.963679", _fake_binding()))
    assert body["reply_to_message_id"] == "1786250478.963679"


def test_thread_current_unthreaded_uses_own_ts(
    monkeypatch: pytest.MonkeyPatch,
    tmp_path: pathlib.Path,
) -> None:
    """A plain (unthreaded) inbound still anchors the upload at its own ts."""
    body = _upload_thread_current(
        monkeypatch, tmp_path,
        lambda _sid: ("1786291407.960839", "", _fake_binding()))
    assert body["reply_to_message_id"] == "1786291407.960839"


# --------------------------------------------------------------------------
# Accidental-mrkdwn guard (gp-o42) — --initial-comment renders as mrkdwn
# beside the file, so tilde pairs would strike it through.
# --------------------------------------------------------------------------

_RUNWAY_LINE = "• Total out: ~$58.5k → *~$16.5k left on Sep 30* from a $75k start."


def _capture_upload(monkeypatch: pytest.MonkeyPatch) -> dict[str, Any]:
    upload, common = _import_modules()
    captured: dict[str, Any] = {}

    def fake_request(method: str, url: str, body: dict[str, Any] | None = None,
                     *, csrf: bool = True, timeout: float = 30.0) -> dict[str, Any]:
        if method == "GET":
            assert "/publish-file?" in url and body is None
            return {}
        captured["body"] = body
        return {"Receipt": {"Delivered": True, "FileID": "F7"}}

    monkeypatch.setattr(common, "_request", fake_request)
    monkeypatch.setattr(common, "look_up_binding", lambda _sid: _fake_binding())
    captured["upload"] = upload
    return captured


def test_initial_comment_is_guarded_by_default(
    monkeypatch: pytest.MonkeyPatch,
    tmp_path: pathlib.Path,
) -> None:
    import slack_mrkdwn  # type: ignore
    captured = _capture_upload(monkeypatch)

    exit_code = captured["upload"].main([
        "--file", str(_make_file(tmp_path)),
        "--session", "gc-test-session",
        "--initial-comment", _RUNWAY_LINE,
    ])
    assert exit_code == 0
    comment = captured["body"]["initial_comment"]
    assert "~" not in comment  # no pairable ASCII tilde reaches Slack
    assert comment == _RUNWAY_LINE.replace("~", slack_mrkdwn.TILDE_SUBSTITUTE)


def test_initial_comment_raw_flag_skips_the_guard(
    monkeypatch: pytest.MonkeyPatch,
    tmp_path: pathlib.Path,
) -> None:
    captured = _capture_upload(monkeypatch)

    exit_code = captured["upload"].main([
        "--file", str(_make_file(tmp_path)),
        "--session", "gc-test-session",
        "--initial-comment", _RUNWAY_LINE,
        "--raw",
    ])
    assert exit_code == 0
    assert captured["body"]["initial_comment"] == _RUNWAY_LINE


def test_via_adapter_branch_is_guarded_too(
    monkeypatch: pytest.MonkeyPatch,
    tmp_path: pathlib.Path,
) -> None:
    # Upload guards inline in main() rather than in a shared body loader,
    # and both --via branches read the one guarded variable. Pin the
    # adapter branch as well so a future refactor cannot guard only the
    # default path while the suite stays green.
    import slack_mrkdwn  # type: ignore
    captured = _capture_upload(monkeypatch)

    exit_code = captured["upload"].main([
        "--file", str(_make_file(tmp_path)),
        "--session", "gc-test-session",
        "--via", "adapter",
        "--initial-comment", _RUNWAY_LINE,
    ])
    assert exit_code == 0
    assert captured["body"]["initial_comment"] == \
        _RUNWAY_LINE.replace("~", slack_mrkdwn.TILDE_SUBSTITUTE)


@pytest.mark.parametrize("thread", ["", "171.001"])
@pytest.mark.parametrize("bound", [False, True])
def test_named_channel_does_not_consult_binding(monkeypatch, tmp_path, capsys, thread, bound):
    upload, common = _import_modules()
    lookups, requests = [], []

    def binding(sid):
        lookups.append(sid)
        return _fake_binding() if bound else None

    def request(method, url, body=None, **kwargs):
        requests.append((method, url, body))
        if method == "POST":
            return {"Receipt": {"Delivered": True, "FileID": "F123"}}
        assert kwargs["timeout"] <= 1
        query = urllib.parse.parse_qs(urllib.parse.urlsplit(url).query, keep_blank_values=True)
        assert query == {"conversation_id": ["CNEW"], "thread_ts": [thread], "file_id": ["F123"]}
        return {"conversation_id": "CNEW", "thread_ts": thread, "file_id": "F123",
                "message_id": "171.002", "status": "confirmed",
                "reference_marker": "skipped_too_long"}

    monkeypatch.setattr(common, "look_up_binding", binding)
    monkeypatch.setattr(common, "_request", request)
    argv = ["--file", str(_make_file(tmp_path)), "--conversation-id", "CNEW",
            "--initial-comment", "hi", "--idempotency-key", "retry-me"]
    if thread:
        argv += ["--thread-ts", thread]
    assert upload.main(argv) == 0
    assert not lookups
    assert [r[0] for r in requests] == ["POST", "GET"]
    assert requests[0][1].endswith("/extmsg/outbound-file")
    assert "/svc/slack/publish-file?" in requests[1][1]
    sent = requests[0][2]
    assert sent["conversation"] == {**_fake_binding(), "conversation_id": "CNEW"}
    assert sent["session_id"] == "gc-test-session"
    assert sent.get("reply_to_message_id", "") == thread
    assert sent["initial_comment"] == "hi"
    assert sent["idempotency_key"] == "retry-me"
    out = json.loads(capsys.readouterr().out)
    assert out["via"] == "gc"
    assert out["message_ts"] == "171.002"
    assert out["status"] == "confirmed"
    assert out["reference_marker"] == "skipped_too_long"


@pytest.mark.parametrize("reason", [
    ' -> 422: {"detail":"no active binding for conversation slack/DNEW"}',
    ' -> 422: {"detail":"session \\"mine\\" does not own binding for conversation slack/DNEW (bound to gc-2)"}',
    " failed: <urlopen error [Errno 111] Connection refused>",
])
def test_named_auto_fallback_preserves_destination(monkeypatch, tmp_path, capsys, reason):
    upload, common = _import_modules()
    calls = []

    def request(method, url, body=None, **kwargs):
        calls.append((url, body))
        assert method == "POST"
        if url.endswith("/extmsg/outbound-file"):
            raise common.GCAPIError(f"POST {url}{reason}")
        assert url.endswith("/publish-file")
        return {"delivered": True, "file_id": "F123", "message_id": "171.002"}

    monkeypatch.setattr(common, "_request", request)
    monkeypatch.setattr(common, "look_up_binding", lambda _: pytest.fail("binding lookup"))
    assert upload.main(["--file", str(_make_file(tmp_path)), "--conversation-id", "DNEW",
                        "--kind", "dm", "--thread-ts", "171.001", "--session", "mine",
                        "--via", "auto", "--idempotency-key", "retry-me"]) == 0
    assert len(calls) == 2
    assert "timeout_seconds" not in calls[0][1]
    assert {**calls[0][1], "timeout_seconds": 58} == calls[1][1]
    sent = calls[1][1]
    assert sent["conversation"]["conversation_id"] == "DNEW"
    assert sent["conversation"]["kind"] == "dm"
    assert sent["reply_to_message_id"] == "171.001"
    assert sent["idempotency_key"] == "retry-me"
    captured = capsys.readouterr()
    assert "will not see this post" in captured.err
    out = json.loads(captured.out)
    assert out["via"] == "adapter" and out["message_ts"] == "171.002"


@pytest.mark.parametrize("via,reason", [
    ("gc", ' -> 422: {"detail":"no active binding for conversation slack/CNEW"}'),
    ("auto", " timed out after 30s"),
    ("auto", " -> 500: Connection refused"),
    ("auto", ' -> 422: {"detail":"adapter publish: Connection refused"}'),
    ("auto", ' -> 422: {"detail":"adapter publish: no active binding for conversation slack/CNEW"}'),
    ("auto", " failed: connection reset"),
])
def test_no_second_post_on_uncertainty_or_forced_gc(monkeypatch, tmp_path, via, reason):
    upload, common = _import_modules()
    calls = []

    def request(method, url, body=None, **kwargs):
        calls.append(url)
        raise common.GCAPIError(f"POST {url}{reason}")

    monkeypatch.setattr(common, "_request", request)
    with pytest.raises(SystemExit, match="second copy"):
        upload.main(["--file", str(_make_file(tmp_path)), "--conversation-id", "CNEW", "--via", via])
    assert len(calls) == 1 and calls[0].endswith("/extmsg/outbound-file")


@pytest.mark.parametrize("miss", ["channel", "file", "thread", "timeout", "empty"])
def test_lookup_miss_remains_accepted(monkeypatch, tmp_path, capsys, miss):
    upload, common = _import_modules()
    calls = []

    def request(method, url, body=None, **kwargs):
        calls.append(method)
        if method == "POST":
            return {"receipt": {"delivered": True, "file_id": "F123"}}
        if miss == "timeout":
            raise common.GCAPIError("timeout")
        if miss == "empty":
            return {}
        return {"file_id": "Fbad" if miss == "file" else "F123",
                "conversation_id": "Cbad" if miss == "channel" else "CNEW",
                "thread_ts": "171.000" if miss == "thread" else "",
                "message_id": "171.002", "status": "confirmed"}

    monkeypatch.setattr(common, "_request", request)
    assert upload.main(["--file", str(_make_file(tmp_path)), "--conversation-id", "CNEW"]) == 0
    assert calls == ["POST", "GET"]
    captured = capsys.readouterr()
    assert not captured.err
    out = json.loads(captured.out)
    assert out["status"] == "accepted, not confirmed" and out["file_id"] == "F123"
    assert "message_ts" not in out


def test_named_adapter_only_and_rejection(monkeypatch, tmp_path, capsys):
    upload, common = _import_modules()
    calls = []

    def request(method, url, body=None, **kwargs):
        calls.append(method)
        assert url.endswith("/publish-file")
        return {"delivered": False, "failure_kind": "permanent", "error": "key conflict"}

    monkeypatch.setattr(common, "_request", request)
    assert upload.main(["--file", str(_make_file(tmp_path)), "--conversation-id", "CNEW",
                        "--via", "adapter"]) == 1
    assert calls == ["POST"]
    assert "failure_kind=permanent" in capsys.readouterr().err


def test_invalid_path_receipt_exits_nonzero(monkeypatch, tmp_path, capsys):
    upload, common = _import_modules()
    monkeypatch.setattr(common, "look_up_binding", lambda _sid: _fake_binding())
    receipt = {
        "delivered": False,
        "failure_kind": "invalid_path",
        "error": f"file must be under {tmp_path / 'outbox'}: {tmp_path / 'outside.txt'}",
    }

    def request(method, url, body=None, **kwargs):
        assert method == "POST"
        assert url.endswith("/publish-file")
        return receipt

    monkeypatch.setattr(common, "_request", request)
    assert upload.main(["--file", str(_make_file(tmp_path)), "--session", "gc-test-session",
                        "--via", "adapter"]) == 1
    captured = capsys.readouterr()
    assert "failure_kind=invalid_path" in captured.err
    assert json.loads(captured.out)["result"] == receipt


@pytest.mark.parametrize(("via", "receipt"), [
    ("gc", {"Receipt": {"Delivered": False, "FailureKind": "auth",
                         "FileID": "F123"}}),
    ("adapter", {"delivered": False, "failure_kind": "auth",
                  "file_id": "F123"}),
])
def test_bound_upload_non_delivery_exits_nonzero(
    monkeypatch: pytest.MonkeyPatch,
    tmp_path: pathlib.Path,
    capsys: pytest.CaptureFixture[str],
    via: str,
    receipt: dict[str, Any],
) -> None:
    upload, common = _import_modules()
    monkeypatch.setattr(common, "look_up_binding", lambda _sid: _fake_binding())
    calls: list[str] = []

    def request(method: str, url: str, body: dict[str, Any] | None = None,
                **kwargs: Any) -> dict[str, Any]:
        assert method == "POST"
        calls.append(url)
        if via == "gc":
            assert url.endswith("/extmsg/outbound-file")
        else:
            assert url.endswith("/publish-file")
        return receipt

    monkeypatch.setattr(common, "_request", request)
    argv = ["--file", str(_make_file(tmp_path)), "--session", "gc-test-session"]
    if via == "adapter":
        argv += ["--via", "adapter"]

    assert upload.main(argv) == 1
    assert len(calls) == 1
    captured = capsys.readouterr()
    assert captured.err == (
        "slack upload failed: delivered=false failure_kind=auth\n"
    )
    output = json.loads(captured.out)
    assert output["via"] == via
    assert output["result"] == receipt


@pytest.mark.parametrize("flags", [["--conversation-id", " "],
                                    ["--conversation-id", "CNEW", "--thread-current"],
                                    ["--via", "auto"], ["--kind", "dm"]])
def test_invalid_named_invocation_never_resolves_binding(monkeypatch, tmp_path, flags):
    upload, common = _import_modules()
    monkeypatch.setattr(common, "_request", lambda *a, **kw: pytest.fail("unexpected request"))
    with pytest.raises(SystemExit):
        upload.main(["--file", str(_make_file(tmp_path)), *flags])
