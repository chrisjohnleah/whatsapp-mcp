"""send_file and send_audio_message can quote a message, behind the same guards as send_message."""

import sqlite3

import pytest

import main
import whatsapp

CHAT = "12025551234@s.whatsapp.net"
QUOTED = "3AQUOTED000000001"


class DummyResponse:
    status_code = 200
    text = "OK"

    def json(self):
        return {"success": True, "message": "sent"}


@pytest.fixture
def bridge(monkeypatch, tmp_path):
    """A store holding QUOTED in CHAT, and a recorder in place of the bridge."""
    db = tmp_path / "messages.db"
    con = sqlite3.connect(db)
    con.execute("CREATE TABLE messages(id TEXT, chat_jid TEXT)")
    con.execute("INSERT INTO messages VALUES(?, ?)", (QUOTED, CHAT))
    con.commit()
    con.close()
    monkeypatch.setattr(whatsapp, "MESSAGES_DB_PATH", str(db))
    monkeypatch.delenv("WA_SEND_DISABLED", raising=False)
    monkeypatch.setenv("WHATSAPP_BRIDGE_TOKEN", "test-token")
    calls = []

    def fake_post(url, json, headers=None):
        calls.append(json)
        return DummyResponse()

    monkeypatch.setattr(whatsapp.requests, "post", fake_post)
    return calls


@pytest.fixture
def media(tmp_path):
    path = tmp_path / "note.ogg"  # .ogg skips the ffmpeg conversion
    path.write_bytes(b"OggS")
    return str(path)


def test_send_file_quotes(bridge, media):
    ok, _ = whatsapp.send_file(CHAT, media, "see this", QUOTED, "99887766@s.whatsapp.net")
    assert ok is True
    assert bridge[0]["quoted_message_id"] == QUOTED
    assert bridge[0]["quoted_sender_jid"] == "99887766@s.whatsapp.net"
    assert bridge[0]["message"] == "see this"


def test_send_audio_quotes(bridge, media):
    ok, _ = whatsapp.send_audio_message(CHAT, media, QUOTED)
    assert ok is True
    assert bridge[0]["quoted_message_id"] == QUOTED
    assert bridge[0]["quoted_sender_jid"] == ""


def test_media_without_quote_has_no_quote_fields(bridge, media):
    whatsapp.send_file(CHAT, media)
    whatsapp.send_audio_message(CHAT, media)
    assert all("quoted_message_id" not in p and "quoted_sender_jid" not in p for p in bridge)


@pytest.mark.parametrize("quoted", ["MSG-p01", "3AUNKNOWN0000000"])
def test_media_quote_must_be_a_real_message_in_the_chat(bridge, media, quoted):
    for ok, message in (
        whatsapp.send_file(CHAT, media, "", quoted),
        whatsapp.send_audio_message(CHAT, media, quoted),
    ):
        assert ok is False
        assert "outbound blocked" in message
    assert bridge == []


def test_media_quote_blocked_for_readonly_seat(bridge, media, monkeypatch):
    monkeypatch.setenv("WA_SEND_DISABLED", "1")
    for ok, message in (
        whatsapp.send_file(CHAT, media, "", QUOTED),
        whatsapp.send_audio_message(CHAT, media, QUOTED),
    ):
        assert ok is False
        assert "WA_SEND_DISABLED" in message
    assert bridge == []


def test_tools_forward_the_quote(bridge, media):
    assert main.send_file(CHAT, media, quoted_message_id=QUOTED)["success"] is True
    assert main.send_audio_message(CHAT, media, quoted_message_id=QUOTED)["success"] is True
    assert [p["quoted_message_id"] for p in bridge] == [QUOTED, QUOTED]
