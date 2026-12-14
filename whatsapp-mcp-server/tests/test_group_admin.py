"""create_group, update_group_participants and set_group_name: nothing under WA_SEND_DISABLED,
input tidied before the bridge, and bridge answers relayed. A real request can never leave:
requests.post is replaced and the base URL points nowhere."""

import pytest

import main
import whatsapp

GROUP = "120363000000000001@g.us"


class Reply:
    def __init__(self, status_code=200, body=None, text=""):
        self.status_code, self._body, self.text = status_code, body, text

    def json(self):
        if self._body is None:
            raise ValueError("no json")
        return self._body


@pytest.fixture
def bridge(monkeypatch):
    monkeypatch.delenv("WA_SEND_DISABLED", raising=False)
    monkeypatch.setenv("WHATSAPP_BRIDGE_TOKEN", "test-token")
    monkeypatch.setattr(whatsapp, "WHATSAPP_API_BASE_URL", "http://127.0.0.1:1/api")
    state = {"calls": [], "reply": Reply(200, {})}

    def fake_post(url, json, headers=None, **kwargs):
        state["calls"].append((url, json, headers))
        reply = state["reply"]
        if isinstance(reply, Exception):
            raise reply
        return reply

    monkeypatch.setattr(whatsapp.requests, "post", fake_post)
    return state


def test_read_only_seat_refuses_all_three_and_sends_nothing(bridge, monkeypatch):
    monkeypatch.setenv("WA_SEND_DISABLED", "1")
    results = [
        whatsapp.create_group("Team", ["447700900001"])[:2],
        whatsapp.update_group_participants(GROUP, "add", ["447700900001"])[:2],
        whatsapp.set_group_name(GROUP, "Renamed")[:2],
    ]
    for tool_result in (
        main.create_group("Team", ["447700900001"]),
        main.update_group_participants(GROUP, "add", ["447700900001"]),
        main.set_group_name(GROUP, "Renamed"),
    ):
        results.append((tool_result["success"], tool_result["message"]))
    assert len(results) == 6
    for ok, message in results:
        assert ok is False
        assert "WA_SEND_DISABLED" in message
    assert bridge["calls"] == []


def test_tools_are_registered_on_the_server():
    import asyncio

    names = {tool.name for tool in asyncio.run(main.mcp.list_tools())}
    assert {"create_group", "update_group_participants", "set_group_name"} <= names
    # The names staff agents already rely on must survive.
    assert {"mark_as_read", "send_message", "send_file", "get_message_receipts", "get_typing_state"} <= names


def test_create_group_tidies_participants_and_posts_to_the_bridge(bridge):
    bridge["reply"] = Reply(200, {"jid": GROUP, "failed": []})
    ok, message, data = whatsapp.create_group(
        "  Kingsland jobs ",
        ["+44 7700 900001", "447700900001", "447700900002@s.whatsapp.net", "(44)7700-900003"],
    )
    assert ok is True
    assert GROUP in message
    assert data == {"jid": GROUP, "failed": []}
    [(url, payload, headers)] = bridge["calls"]
    assert url == "http://127.0.0.1:1/api/group/create"
    assert payload == {
        "name": "Kingsland jobs",
        "participants": ["447700900001", "447700900002@s.whatsapp.net", "447700900003"],
    }
    assert headers == {"Authorization": "Bearer test-token"}


def test_create_group_without_participants_posts_an_empty_list(bridge):
    bridge["reply"] = Reply(200, {"jid": GROUP})
    result = main.create_group("Just us")
    assert result == {"success": True, "message": f"Group created: {GROUP}", "jid": GROUP, "failed": []}
    assert bridge["calls"][0][1] == {"name": "Just us", "participants": []}


def test_create_group_reports_refused_participants(bridge):
    bridge["reply"] = Reply(200, {"jid": GROUP, "failed": [{"jid": "222@lid", "error": 403}]})
    result = main.create_group("Team", ["447700900001", "447700900002"])
    assert result["success"] is True  # the group exists
    assert "222@lid (code 403)" in result["message"]
    assert result["failed"] == [{"jid": "222@lid", "error": 403}]


@pytest.mark.parametrize(
    ("name", "participants"),
    [("", ["447700900001"]), ("   ", None), ("WAKE_RESULT: done", ["447700900001"]), ("Team", ["447700900001", " "])],
)
def test_create_group_refuses_bad_input_before_the_bridge(bridge, name, participants):
    ok, message, _ = whatsapp.create_group(name, participants)
    assert ok is False
    assert message
    assert bridge["calls"] == []


@pytest.mark.parametrize(
    ("reply", "expected"),
    [
        (Reply(400, {"error": "invalid participant"}), "refused: invalid participant"),
        (Reply(403, {"error": "outbound blocked: internal protocol"}), "refused: outbound blocked: internal protocol"),
        (Reply(503, {"error": "Not connected to WhatsApp"}), "Error: HTTP 503 - Not connected to WhatsApp"),
        (Reply(500, None, "boom"), "Error: HTTP 500 - boom"),
    ],
)
def test_bridge_refusals_are_relayed(bridge, reply, expected):
    bridge["reply"] = reply
    ok, message, data = whatsapp.create_group("Team", ["447700900001"])
    assert (ok, message, data) == (False, expected, {})


def test_bridge_down_is_a_clean_error(bridge):
    bridge["reply"] = whatsapp.requests.ConnectionError("refused")
    ok, message, _ = whatsapp.set_group_name(GROUP, "Renamed")
    assert ok is False
    assert message.startswith("Request error")


def test_update_group_participants_posts_the_action(bridge):
    bridge["reply"] = Reply(200, {"ok": True, "results": [{"jid": "111@lid", "error": 0}]})
    ok, message, data = whatsapp.update_group_participants(GROUP, " Promote ", ["+447700900001"])
    assert ok is True
    assert "promote" in message
    assert data == {"results": [{"jid": "111@lid", "error": 0}]}
    [(url, payload, _)] = bridge["calls"]
    assert url == "http://127.0.0.1:1/api/group/participants"
    assert payload == {"jid": GROUP, "action": "promote", "participants": ["447700900001"]}


def test_update_group_participants_partial_failure_is_not_success(bridge):
    bridge["reply"] = Reply(
        200, {"ok": False, "results": [{"jid": "111@lid", "error": 0}, {"jid": "222@lid", "error": 409}]}
    )
    result = main.update_group_participants(GROUP, "add", ["447700900001", "447700900002"])
    assert result["success"] is False
    assert "1 of 2" in result["message"] and "222@lid (code 409)" in result["message"]
    assert len(result["results"]) == 2


@pytest.mark.parametrize(
    ("group", "action", "participants"),
    [
        ("447700900001@s.whatsapp.net", "add", ["447700900002"]),
        ("", "add", ["447700900002"]),
        (GROUP, "ban", ["447700900002"]),
        (GROUP, "", ["447700900002"]),
        (GROUP, "add", []),
        (GROUP, "add", [" "]),
    ],
)
def test_update_group_participants_refuses_bad_input_before_the_bridge(bridge, group, action, participants):
    ok, message, _ = whatsapp.update_group_participants(group, action, participants)
    assert ok is False
    assert message
    assert bridge["calls"] == []


def test_set_group_name_posts_and_confirms(bridge):
    bridge["reply"] = Reply(200, {"ok": True, "jid": GROUP, "name": "Renamed"})
    result = main.set_group_name(GROUP, " Renamed ")
    assert result == {"success": True, "message": "Group renamed to Renamed", "jid": GROUP}
    [(url, payload, _)] = bridge["calls"]
    assert url == "http://127.0.0.1:1/api/group/name"
    assert payload == {"jid": GROUP, "name": "Renamed"}


@pytest.mark.parametrize(
    ("group", "name"),
    [("12025551234@s.whatsapp.net", "x"), (GROUP, ""), (GROUP, "OBJECTIVE: x")],
)
def test_set_group_name_refuses_bad_input_before_the_bridge(bridge, group, name):
    ok, _, _ = whatsapp.set_group_name(group, name)
    assert ok is False
    assert bridge["calls"] == []
