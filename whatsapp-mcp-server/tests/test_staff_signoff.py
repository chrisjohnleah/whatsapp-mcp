import json

import pytest

import staff_signoff


@pytest.fixture(autouse=True)
def _business_server(monkeypatch):
    monkeypatch.setenv("WA_STAFF_SIGNOFF", "1")


def test_personal_server_never_signs(monkeypatch):
    monkeypatch.delenv("WA_STAFF_SIGNOFF")
    monkeypatch.setenv("HW_STAFF_SIGNOFF", "- Webby (Gemini 4 Neon - medium)")
    assert staff_signoff.apply_staff_signoff("On it.", "447708073851@s.whatsapp.net") == "On it."


def test_replaces_legacy_face_signoff():
    out = staff_signoff.ensure_signed_message(
        "File is on the line.\n\n- Webby (Billy)",
        "- Webby (Luna - high)",
    )
    assert out.endswith("- Webby (Luna - high)")
    assert "- Webby (Billy)" not in out


def test_appends_when_unsigned():
    out = staff_signoff.ensure_signed_message("Done.", "- Hex (Grok 4.6 - low)")
    assert out == "Done.\n\n- Hex (Grok 4.6 - low)"


def test_leaves_empty_message_alone():
    assert staff_signoff.ensure_signed_message("", "- Hex (Grok 4.6 - low)") == ""
    assert staff_signoff.ensure_signed_message("   ", "- Hex (Grok 4.6 - low)") == "   "


def test_env_wins(monkeypatch):
    monkeypatch.setenv("HW_STAFF_SIGNOFF", "- Halo (Gemma 4 e4b)")
    monkeypatch.setenv("HW_CUSTOMERS_FILE", "/nonexistent/customers.json")
    assert staff_signoff.lookup_staff_signoff("120363@g.us") == "- Halo (Gemma 4 e4b)"
    out = staff_signoff.apply_staff_signoff("On it.", "120363@g.us")
    assert out.endswith("- Halo (Gemma 4 e4b)")


def test_kay_chat_names_persona_but_keeps_model(monkeypatch, tmp_path):
    """A Bark schedule signs Spark to Chris, then messages the lead as Kay.

    The persona changes the name only: the lead sees Kay plus the brain
    suffix, never Spark (Chris 2026-12-02: model on every sign-off).
    """
    path = tmp_path / "customers.json"
    path.write_text(
        json.dumps(
            {
                "customers": [
                    {
                        "chat_jid": "447932686877@s.whatsapp.net",
                        "signoff": "- Kay",
                        "show_model_in_signoff": False,
                    },
                    {
                        "chat_jid": "447817252183@s.whatsapp.net",
                        "signoff": "- Spark",
                    },
                ]
            }
        ),
        encoding="utf-8",
    )
    monkeypatch.setenv("HW_CUSTOMERS_FILE", str(path))
    monkeypatch.setenv("HW_STAFF_SIGNOFF", "- Spark (Grok 4.7 - high)")
    lead = "447932686877@s.whatsapp.net"
    assert staff_signoff.lookup_staff_signoff(lead) == "- Kay (Grok 4.7 - high)"
    assert staff_signoff.lookup_staff_signoff("447932686877") == "- Kay (Grok 4.7 - high)"
    stamped = staff_signoff.apply_staff_signoff(
        "Hi Inty, it's Kay from Happy Webs.\n\n- Spark (Grok 4.7 - high)",
        lead,
    )
    assert stamped.endswith("- Kay (Grok 4.7 - high)")
    assert "Spark" not in stamped
    boss = staff_signoff.apply_staff_signoff("Afternoon check.", "447817252183@s.whatsapp.net")
    assert boss.endswith("- Spark (Grok 4.7 - high)")


def test_state_file_by_jid(monkeypatch, tmp_path):
    path = tmp_path / "staff-signoff.json"
    path.write_text(
        json.dumps(
            {
                "120363412265017299@g.us": {
                    "signoff": "- Webby (Luna - high)",
                    "ts": 9999999999,
                }
            }
        ),
        encoding="utf-8",
    )
    monkeypatch.delenv("HW_STAFF_SIGNOFF", raising=False)
    monkeypatch.setenv("HW_STAFF_SIGNOFF_FILE", str(path))
    assert staff_signoff.lookup_staff_signoff("120363412265017299@g.us") == "- Webby (Luna - high)"
    assert staff_signoff.lookup_staff_signoff("other@g.us") == ""


def test_never_borrows_another_chats_signoff(monkeypatch, tmp_path):
    """A chat with no row of its own gets no stamp, never a neighbour's."""
    path = tmp_path / "staff-signoff.json"
    path.write_text(
        json.dumps(
            {
                "hex-chat@g.us": {"signoff": "- Hex (Sol 5.6 - high)", "ts": 9999999999},
                "webby-chat@g.us": {"signoff": "- Webby (Luna - high)", "ts": 9999999999},
            }
        ),
        encoding="utf-8",
    )
    monkeypatch.delenv("HW_STAFF_SIGNOFF", raising=False)
    monkeypatch.setenv("HW_STAFF_SIGNOFF_FILE", str(path))
    assert staff_signoff.lookup_staff_signoff("bbs-chat@g.us") == ""
    assert staff_signoff.apply_staff_signoff("On it.\n\n- Chris", "bbs-chat@g.us") == ("On it.\n\n- Chris")
    assert staff_signoff.lookup_staff_signoff("hex-chat@g.us") == "- Hex (Sol 5.6 - high)"


def test_internal_protocol_reason_blocks_wake_footer():
    leak = 'WAKE_RESULT: handled\nSENT: yes\nOPEN_ITEMS: #2276\nwhatsapp-business__send_message(content="Got it.")\n'
    assert staff_signoff.internal_protocol_reason(leak)
    assert not staff_signoff.internal_protocol_reason("Got it. Glad that sorted it.\n\n- Webby (Gemma 4 e4b)")
