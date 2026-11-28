import sqlite3

import main
import whatsapp

CHAT = "123456789@g.us"


def make_store(tmp_path, with_receipts: bool) -> str:
    path = tmp_path / "messages.db"
    conn = sqlite3.connect(path)
    if with_receipts:
        conn.execute(
            "CREATE TABLE receipts (message_id TEXT, chat_jid TEXT, reader TEXT, type TEXT, timestamp TIMESTAMP)"
        )
        conn.executemany(
            "INSERT INTO receipts VALUES (?, ?, ?, ?, ?)",
            [
                ("m1", CHAT, "12025550100", "delivered", "2026-10-20 21:00:00+00:00"),
                ("m1", CHAT, "12025550100", "read", "2026-10-20 21:05:00+00:00"),
                ("m1", CHAT, "12025550101", "delivered", "2026-10-20 21:00:02+00:00"),
                ("m2", CHAT, "12025550100", "read", "2026-10-20 22:00:00+00:00"),
                ("m1", "other@g.us", "12025550102", "read", "2026-10-20 23:00:00+00:00"),
            ],
        )
    conn.commit()
    conn.close()
    return str(path)


def test_each_reader_has_delivered_and_read_times(tmp_path, monkeypatch):
    monkeypatch.setattr(whatsapp, "MESSAGES_DB_PATH", make_store(tmp_path, with_receipts=True))
    monkeypatch.setattr(whatsapp, "get_sender_name", lambda jid: {"12025550100": "Ann"}.get(jid, jid))
    got = whatsapp.get_message_receipts("m1", CHAT)
    assert got == [
        {
            "chat_jid": CHAT,
            "reader_phone": "12025550100",
            "reader_name": "Ann",
            "status": "read",
            "delivered_at": "2026-10-20 21:00:00+00:00",
            "read_at": "2026-10-20 21:05:00+00:00",
            "played_at": None,
        },
        {
            "chat_jid": CHAT,
            "reader_phone": "12025550101",
            "reader_name": "12025550101",
            "status": "delivered",
            "delivered_at": "2026-10-20 21:00:02+00:00",
            "read_at": None,
            "played_at": None,
        },
    ]


def test_chat_jid_is_optional(tmp_path, monkeypatch):
    monkeypatch.setattr(whatsapp, "MESSAGES_DB_PATH", make_store(tmp_path, with_receipts=True))
    monkeypatch.setattr(whatsapp, "get_sender_name", lambda jid: jid)
    assert {r["chat_jid"] for r in whatsapp.get_message_receipts("m1")} == {CHAT, "other@g.us"}
    assert [r["reader_phone"] for r in whatsapp.get_message_receipts("m1", "other@g.us")] == ["12025550102"]
    assert whatsapp.get_message_receipts("nope") == []


def test_store_without_receipts_table(tmp_path, monkeypatch):
    monkeypatch.setattr(whatsapp, "MESSAGES_DB_PATH", make_store(tmp_path, with_receipts=False))
    assert whatsapp.get_message_receipts("m1", CHAT) == []


def test_receipts_are_read_only(tmp_path, monkeypatch):
    """The lookup opens the store read-only, so it can never write or create a store."""
    monkeypatch.setattr(whatsapp, "MESSAGES_DB_PATH", str(tmp_path / "missing.db"))
    try:
        whatsapp.get_message_receipts("m1")
    except FileNotFoundError:
        pass
    else:
        raise AssertionError("opened a store that does not exist")
    assert not (tmp_path / "missing.db").exists()


def test_tool_wraps_receipts(tmp_path, monkeypatch):
    monkeypatch.setattr(whatsapp, "MESSAGES_DB_PATH", make_store(tmp_path, with_receipts=True))
    monkeypatch.setattr(whatsapp, "get_sender_name", lambda jid: jid)
    out = main.get_message_receipts("m2")
    assert [r["status"] for r in out["receipts"]] == ["read"]
