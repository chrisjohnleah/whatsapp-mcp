"""A converted voice note must land where the bridge is allowed to read it."""

import os

import pytest

import audio


def test_converts_inside_the_media_root_and_refuses_other_files(tmp_path, monkeypatch):
    root = tmp_path / "outbox"
    root.mkdir()
    monkeypatch.setenv("WHATSAPP_MEDIA_ROOTS", str(root))
    monkeypatch.setattr(audio, "convert_to_opus_ogg", lambda src, dst, *a, **k: dst)
    inside, outside = root / "a.mp3", tmp_path / "b.mp3"
    inside.write_bytes(b"x")
    outside.write_bytes(b"x")
    out = audio.convert_to_opus_ogg_temp(str(inside))
    assert os.path.dirname(os.path.realpath(out)) == os.path.realpath(root)
    with pytest.raises(ValueError):
        audio.convert_to_opus_ogg_temp(str(outside))
