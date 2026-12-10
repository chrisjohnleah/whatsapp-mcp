"""Stamp Happy Webs staff sign-off (face + model + effort) onto outbound text.

Chris 2026-08-28: every agent, every chat. Employee wakes export HW_STAFF_SIGNOFF
and write staff-signoff.json. send_message / send_file captions must apply it so
a model cannot ship `- Webby (Billy)` without the brain that actually wrote it.

Chris 2026-12-02: the model shows on EVERY staff sign-off, no exemptions.
A mapped persona chat (persona_signoff true, or the legacy
show_model_in_signoff false spelling — Bark leads are spoken to as Kay)
overrides only the name: the afternoon Bark job signs Spark to Chris, then
messages the lead as Kay, with the same brain suffix. The lead must not
inherit the Spark name, but the model still shows.
"""

from __future__ import annotations

import json
import os
import re
import time
from pathlib import Path

_SIGN_LINE = re.compile(r"^[-—–]\s+\S")
_PROTOCOL_RE = re.compile(
    r"(?im)"
    r"(^WAKE_RESULT\s*:)"
    r"|(^SENT\s*:\s*(yes|no)\b)"
    r"|(^VERIFIED\s*:)"
    r"|(^OPEN_ITEMS\s*:)"
    r"|(^ARTIFACTS\s*:)"
    r"|(^OBJECTIVE\s*:)"
    r"|(^EVIDENCE\s*:)"
    r"|(whatsapp-business__)"
    r"|(whatsapp__send)"
    r"|(send_message\s*\()"
    r"|(quoted_message_id\s*=)"
)


def internal_protocol_reason(message: str) -> str:
    """Staff-wake footer / fake MCP call — never a customer bubble.

    Staff-wake protocol was posted into a customer chat.
    """
    if not message:
        return ""
    m = _PROTOCOL_RE.search(message)
    if not m:
        return ""
    hit = next((g for g in m.groups() if g), m.group(0))
    return (hit or "").strip()[:80]


_STATE_DEFAULT = Path.home() / "Library/Application Support/happywebs-employees-runtime/staff-signoff.json"
_CUSTOMERS_DEFAULT = Path.home() / "Repositories/happywebs-employees/company/runtime/customers.json"
_MAX_AGE_S = 6 * 3600
_BARE = {"", "none", "null", "(none)"}


def _state_path() -> Path:
    override = os.getenv("HW_STAFF_SIGNOFF_FILE", "").strip()
    return Path(override) if override else _STATE_DEFAULT


def _customers_path() -> Path:
    override = os.getenv("HW_CUSTOMERS_FILE", "").strip()
    return Path(override) if override else _CUSTOMERS_DEFAULT


def _normalise_jid(recipient: str) -> str:
    jid = (recipient or "").strip()
    if jid and "@" not in jid:
        jid = f"{jid}@s.whatsapp.net"
    return jid


def chat_persona_signoff(recipient: str = "") -> str:
    """Persona name for a mapped chat (e.g. Kay on Bark leads). Empty if none."""
    jid = _normalise_jid(recipient)
    if not jid:
        return ""
    path = _customers_path()
    if not path.is_file():
        return ""
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError):
        return ""
    customers = data.get("customers") if isinstance(data, dict) else None
    if not isinstance(customers, list):
        return ""
    for row in customers:
        if not isinstance(row, dict):
            continue
        if str(row.get("chat_jid") or "").strip() != jid:
            continue
        if not (row.get("persona_signoff") is True or row.get("show_model_in_signoff") is False):
            return ""
        sign = str(row.get("signoff") or "").strip()
        return "" if sign.lower() in _BARE else sign
    return ""


def _brain_suffix(stamp: str) -> str:
    idx = stamp.find("(")
    return stamp[idx:] if idx >= 0 else ""


def _wake_stamp(recipient: str = "") -> str:
    env = os.getenv("HW_STAFF_SIGNOFF", "").strip()
    if env:
        return env
    path = _state_path()
    if not path.is_file():
        return ""
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError):
        return ""
    if not isinstance(data, dict):
        return ""
    now = time.time()
    recipient = (recipient or "").strip()
    row = data.get(recipient) if recipient else None
    if isinstance(row, dict):
        ts = float(row.get("ts") or 0)
        sign = str(row.get("signoff") or "").strip()
        if sign and now - ts <= _MAX_AGE_S:
            return sign
    # No row for this chat means no stamp. Borrowing another chat's sign-off
    # put "- Hex (Sol 5.6 - high)" on a message in a different chat.
    return ""


def lookup_staff_signoff(recipient: str = "") -> str:
    stamp = _wake_stamp(recipient)
    persona = chat_persona_signoff(recipient)
    if persona:
        # Persona overrides the name only; the model still shows
        # (Chris 2026-12-02: no bare-name exemptions).
        suffix = _brain_suffix(stamp)
        return f"{persona} {suffix}" if suffix and "(" not in persona else persona
    return stamp


def ensure_signed_message(message: str, signoff: str) -> str:
    msg = message or ""
    sign = (signoff or "").strip()
    if not sign or not msg.strip():
        return msg
    if sign in msg:
        return msg
    lines = msg.splitlines()
    while lines and lines[-1].strip() == "":
        lines.pop()
    if lines and _SIGN_LINE.match(lines[-1]):
        lines[-1] = sign
        return "\n".join(lines)
    body = "\n".join(lines) if lines else msg.strip()
    return f"{body}\n\n{sign}"


def apply_staff_signoff(message: str, recipient: str = "") -> str:
    # Chris 2026-12-10: Chris's personal number never carries a staff sign-off.
    # Both servers share staff-signoff.json keyed by chat, so a Webby wake on the
    # business number stamped a personal-number message to the same contact.
    # Only the business launcher (run-whatsapp-business-mcp.sh) opts in.
    if os.getenv("WA_STAFF_SIGNOFF", "").strip() != "1":
        return message
    return ensure_signed_message(message, lookup_staff_signoff(recipient))
