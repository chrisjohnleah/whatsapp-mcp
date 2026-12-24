import signal

import main


def test_shutdown_handler_hard_exits_without_system_exit(monkeypatch):
    calls = []
    monkeypatch.setattr(main.os, "_exit", lambda code: calls.append(code))
    main.shutdown_handler(signal.SIGTERM, None)
    assert calls == [0]
