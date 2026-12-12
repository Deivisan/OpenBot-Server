#!/usr/bin/env python3
"""fake-agent — a minimal ACP agent used by tests/acp.sh.

The daemon runs `<bin> acp`, so argv is ignored. It answers `initialize`,
`session/new`, `session/set_config_option` and `session/prompt`.

On a prompt it deliberately does two things a real agent can do:

1. sends a thought chunk *and* a message chunk with the same `content.text`
   shape, so the host must keep only the message in the reply;
2. asks the client for a permission with **the same id as the pending prompt**
   (JSON-RPC id spaces are independent), and records the reply in
   $FAKE_AGENT_LOG. An id collision in the client shows up as an unanswered
   request or as the prompt being resolved with `{}`.

Every `session/prompt` params object is also recorded in $FAKE_AGENT_LOG
as a `prompt {...}` line, so tests can assert what text a turn carried
(e.g. a compaction handoff prefix).
"""

import json
import os
import sys
import time

LOG = os.environ.get("FAKE_AGENT_LOG") or "/dev/null"


def emit(message):
    sys.stdout.write(json.dumps(message) + "\n")
    sys.stdout.flush()


def note(text):
    try:
        with open(LOG, "a", encoding="utf-8") as handle:
            handle.write(text + "\n")
    except OSError:
        pass


def chunk(kind, text):
    emit(
        {
            "jsonrpc": "2.0",
            "method": "session/update",
            "params": {
                "sessionId": "fake-1",
                "update": {
                    "sessionUpdate": kind,
                    "content": {"type": "text", "text": text},
                },
            },
        }
    )


def main():
    # Tests can select pipe faults by launching the checked-in executable
    # through a symlink. No freshly written file is passed to exec.
    mode = os.path.basename(sys.argv[0])
    if mode == "fake-agent-wedged":
        time.sleep(30)
        return
    if mode == "fake-agent-closed-stdin":
        request = json.loads(sys.stdin.readline())
        assert request["method"] == "initialize"
        os.close(0)
        emit({"jsonrpc": "2.0", "id": request["id"], "result": {"protocolVersion": 1}})
        time.sleep(30)
        return

    pending_prompt = None
    hang = os.environ.get("FAKE_AGENT_HANG") == "1"
    for raw in sys.stdin:
        raw = raw.strip()
        if not raw:
            continue
        try:
            message = json.loads(raw)
        except ValueError:
            note("unreadable: " + raw[:200])
            continue

        method = message.get("method")
        if method == "initialize":
            emit(
                {
                    "jsonrpc": "2.0",
                    "id": message["id"],
                    "result": {
                        "protocolVersion": 1,
                        "agentCapabilities": {
                            "promptCapabilities": {"image": False, "audio": False}
                        },
                    },
                }
            )
        elif method == "session/new":
            emit(
                {
                    "jsonrpc": "2.0",
                    "id": message["id"],
                    "result": {
                        "sessionId": "fake-1",
                        "models": {
                            "availableModels": [
                                {"modelId": "fake/model", "name": "Fake"}
                            ],
                            "currentModelId": "fake/model",
                        },
                    },
                }
            )
        elif method == "session/set_config_option":
            emit({"jsonrpc": "2.0", "id": message["id"], "result": {}})
        elif method == "session/prompt":
            note("prompt " + json.dumps(message.get("params"), sort_keys=True))
            chunk("agent_thought_chunk", "THOUGHT-MUST-NOT-APPEAR")
            chunk("agent_message_chunk", "REPLY-OK")
            if hang:
                # Hold the turn until session/cancel: exercises interrupt paths.
                pending_prompt = message["id"]
                continue
            emit(
                {
                    "jsonrpc": "2.0",
                    "id": message["id"],
                    "method": "session/request_permission",
                    "params": {
                        "sessionId": "fake-1",
                        "toolCall": {"toolCallId": "t1", "title": "fake tool"},
                        "options": [
                            {
                                "optionId": "reject-1",
                                "name": "Reject",
                                "kind": "reject_once",
                            },
                            {
                                "optionId": "allow-1",
                                "name": "Allow",
                                "kind": "allow_once",
                            },
                        ],
                    },
                }
            )
            pending_prompt = message["id"]
        elif method == "session/cancel":
            note("cancel " + json.dumps(message.get("params"), sort_keys=True))
            if pending_prompt is not None:
                chunk("agent_message_chunk", "CANCELLED-OK")
                emit(
                    {
                        "jsonrpc": "2.0",
                        "id": pending_prompt,
                        "result": {"stopReason": "cancelled"},
                    }
                )
                pending_prompt = None
        elif method is None and "id" in message:
            note("permission-reply " + json.dumps(message, sort_keys=True))
            if pending_prompt is not None:
                emit(
                    {
                        "jsonrpc": "2.0",
                        "id": pending_prompt,
                        "result": {"stopReason": "end_turn"},
                    }
                )
                pending_prompt = None
        else:
            emit(
                {
                    "jsonrpc": "2.0",
                    "id": message.get("id"),
                    "error": {"code": -32601, "message": "fake agent: " + str(method)},
                }
            )


if __name__ == "__main__":
    main()
