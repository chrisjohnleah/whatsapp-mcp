"""edit_message and delete_message: only messages we sent, nothing under WA_SEND_DISABLED,
bridge refusals relayed, and list_messages showing the edited or deleted state."""

import sqlite3

import pytest

import main
import whatsapp

CHAT = "12025551234@s.whatsapp.net"
OTHER_CHAT = "19995550000@s.whatsapp.net"
MINE = "3AMINE00000000001"
THEIRS = "3ATHEIRS0000000002"
SIGN = "- Test Staff (Model - high)"


class Reply:
    def __init__(self, status_code=200, text="{}"):
        self.status_code, self.text = status_code, text


@pytest.fixture
def bridge(monkeypatch, tmp_path):
    """A throwaway store, and a recorder in place of the bridge. A real request can never
    leave: requests.post is replaced and the base URL points nowhere."""
    db = tmp_path / "messages.db"
    con = sqlite3.connect(db)
    con.executescript(
        """
        CREATE TABLE chats (jid TEXT PRIMARY KEY, name TEXT, last_message_time TIMESTAMP);
        CREATE TABLE messages (
            id TEXT, chat_jid TEXT, sender TEXT, content TEXT, timestamp TIMESTAMP,
            is_from_me BOOLEAN, media_type TEXT, filename TEXT, quoted_message_id TEXT,
            edited_at TIMESTAMP, original_content TEXT, deleted_at TIMESTAMP,
            PRIMARY KEY (id, chat_jid)
        );
        """
    )
    con.execute("INSERT INTO chats VALUES (?, 'Test', '2024-01-15 10:31:00+00:00')", (CHAT,))
    rows = [(MINE, "see you at 4", 1, "2024-01-15 10:30:00+00:00"), (THEIRS, "ok", 0, "2024-01-15 10:31:00+00:00")]
    for mid, text, mine, ts in rows:
        con.execute(
            "INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me) VALUES (?, ?, ?, ?, ?, ?)",
            (mid, CHAT, CHAT, text, ts, mine),
        )
    con.commit()
    con.close()
    monkeypatch.setattr(whatsapp, "MESSAGES_DB_PATH", str(db))
    monkeypatch.setattr(whatsapp, "WHATSAPP_API_BASE_URL", "http://127.0.0.1:1/api")
    monkeypatch.setattr(whatsapp, "get_sender_name", lambda jid: jid)
    monkeypatch.delenv("WA_SEND_DISABLED", raising=False)
    monkeypatch.setenv("WHATSAPP_BRIDGE_TOKEN", "test-token")
    monkeypatch.setenv("HW_STAFF_SIGNOFF", SIGN)
    state = {"calls": [], "reply": Reply()}

    def fake_post(url, json, headers=None):
        state["calls"].append((url, json))
        return state["reply"]

    monkeypatch.setattr(whatsapp.requests, "post", fake_post)
    return state


def test_send_disabled_blocks_both_and_sends_nothing(bridge, monkeypatch):
    monkeypatch.setenv("WA_SEND_DISABLED", "1")
    for ok, message in (
        whatsapp.edit_message(CHAT, MINE, "see you at 5"),
        whatsapp.delete_message(CHAT, MINE),
        (main.edit_message(CHAT, MINE, "x")["success"], "wrapper"),
        (main.delete_message(CHAT, MINE)["success"], "wrapper"),
    ):
        assert ok is False
        assert message == "wrapper" or "WA_SEND_DISABLED" in message
    assert bridge["calls"] == []


@pytest.mark.parametrize(
    ("chat", "message_id", "why"),
    [
        (CHAT, "MSG-0001", "fixture"),
        (CHAT, "3AUNKNOWN00000009", "not in chat"),
        (CHAT, THEIRS, "not sent by us"),
        (OTHER_CHAT, MINE, "not in chat"),
    ],
)
def test_refuses_what_we_did_not_send(bridge, chat, message_id, why):
    for ok, message in (whatsapp.edit_message(chat, message_id, "x"), whatsapp.delete_message(chat, message_id)):
        assert ok is False and message.startswith("refused:") and why in message
    assert bridge["calls"] == []


def test_edit_posts_signed_text_to_the_bridge(bridge):
    ok, message = whatsapp.edit_message("12025551234", MINE, "see you at 5")  # bare number is normalised
    assert (ok, message) == (True, "Message edited")
    [(url, payload)] = bridge["calls"]
    assert url == "http://127.0.0.1:1/api/edit"
    assert payload == {"chat_jid": CHAT, "message_id": MINE, "text": f"see you at 5\n\n{SIGN}"}


def test_delete_posts_a_revoke(bridge):
    ok, message = whatsapp.delete_message(CHAT, MINE)
    assert (ok, message) == (True, "Message deleted for everyone")
    assert bridge["calls"] == [("http://127.0.0.1:1/api/revoke", {"chat_jid": CHAT, "message_id": MINE})]


def test_edit_refuses_empty_and_protocol_text(bridge):
    assert whatsapp.edit_message(CHAT, MINE, "  ")[0] is False
    ok, message = whatsapp.edit_message(CHAT, MINE, "WAKE_RESULT: done")
    assert ok is False and "internal protocol" in message
    assert bridge["calls"] == []


@pytest.mark.parametrize("status", [400, 403, 404, 409])
def test_bridge_refusal_is_relayed(bridge, status):
    bridge["reply"] = Reply(status, "Too late: WhatsApp allows this within 15 minutes of sending\n")
    ok, message = whatsapp.edit_message(CHAT, MINE, "x")
    assert ok is False and message == "refused: Too late: WhatsApp allows this within 15 minutes of sending"


def test_bridge_failure_is_not_reported_as_a_refusal(bridge):
    bridge["reply"] = Reply(500, '{"error":"boom"}')
    ok, message = whatsapp.delete_message(CHAT, MINE)
    assert ok is False and message.startswith("Error: HTTP 500")


def test_list_messages_shows_edited_and_deleted_state(bridge):
    con = sqlite3.connect(whatsapp.MESSAGES_DB_PATH)
    con.execute(
        "UPDATE messages SET content='see you at 5', original_content='see you at 4', edited_at=? WHERE id=?",
        ("2024-01-15 10:35:00+00:00", MINE),
    )
    con.execute("UPDATE messages SET deleted_at=? WHERE id=?", ("2024-01-15 10:40:00.123456789+00:00", MINE))
    con.commit()
    con.close()
    by_id = {m["id"]: m for m in whatsapp.list_messages(chat_jid=CHAT, include_context=False)}
    assert by_id[MINE]["content"] == "see you at 5" and by_id[MINE]["original_content"] == "see you at 4"
    assert by_id[MINE]["edited_at"].startswith("2024-01-15T10:35")
    assert by_id[MINE]["deleted_at"].startswith("2024-01-15T10:40")
    assert by_id[THEIRS]["edited_at"] is None and by_id[THEIRS]["deleted_at"] is None
    ctx = whatsapp.get_message_context(MINE, before=0, after=1)
    assert ctx.message.deleted_at is not None and ctx.after[0].deleted_at is None


def test_store_without_deleted_at_still_reads(bridge):
    con = sqlite3.connect(whatsapp.MESSAGES_DB_PATH)
    con.execute("ALTER TABLE messages DROP COLUMN deleted_at")
    con.commit()
    con.close()
    msgs = whatsapp.list_messages(chat_jid=CHAT, include_context=False)
    assert {m["id"] for m in msgs} == {MINE, THEIRS} and all(m["deleted_at"] is None for m in msgs)
