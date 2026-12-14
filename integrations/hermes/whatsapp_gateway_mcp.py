#!/usr/bin/env python3
"""An MCP server (stdio) that lets an agent use the WhatsApp gateway: send messages, place calls,
and read chats and groups.

It speaks MCP's JSON-RPC over stdin/stdout and calls the gateway's API with the agent's own key.
Settings, from the environment:
  WA_GATEWAY_URL       the gateway (default https://msg.axiosiiitl.dev)
  WA_GATEWAY_KEY       the agent's gateway key (wag_…), or:
  WA_GATEWAY_KEY_FILE  a file holding it (default ~/.config/whatsapp-gateway/hermes-key)
The key's own limits (recipients, messages and calls an hour, whether it may call or read chats)
are the gateway's: its owner changes them on the admin page. Standard library only.
Docs: https://msg.axiosiiitl.dev/docs
"""
import json
import os
import sys
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
from datetime import datetime, timezone

URL = os.environ.get("WA_GATEWAY_URL", "https://msg.axiosiiitl.dev").rstrip("/")
KEY = os.environ.get("WA_GATEWAY_KEY", "").strip()
KEY_FILE = os.environ.get("WA_GATEWAY_KEY_FILE") or os.path.expanduser("~/.config/whatsapp-gateway/hermes-key")
CALL_WAIT_MAX = 240  # seconds a call waits for its outcome; the agent's tool timeout is 300

TO = {
    "type": "string",
    "description": "Phone number with country code, digits only or as written (919876543210, "
    "+91 98765 43210); a 10-digit number is taken as Indian. Messages can also go to a chat ID "
    "(…@s.whatsapp.net, a group's …@g.us from list_groups, or a …@lid ID from list_chats).",
}
CHAT = {"type": "string", "description": "A chat ID from list_chats or list_groups (…@s.whatsapp.net, "
        "…@g.us, …@lid), or a phone number."}

TOOLS = [
    {
        "name": "send_message",
        "description": "Send a WhatsApp text message from the WhatsApp gateway's number. Only message "
        "people the user asked you to.",
        "inputSchema": {
            "type": "object",
            "properties": {"to": TO, "text": {"type": "string", "description": "The message."}},
            "required": ["to", "text"],
        },
    },
    {
        "name": "call",
        "description": "Place a WhatsApp voice call from the gateway's number. With a message, it is read "
        "aloud twice when they answer, then the call hangs up; without one, the phone only rings "
        "(a nudge). Only call when the user asks for a call or something is urgent enough to ring "
        "a phone. Waits for the outcome (answered, not answered, failed) unless wait is false.",
        "inputSchema": {
            "type": "object",
            "properties": {
                "to": {"type": "string", "description": "Phone number with country code (919876543210 or "
                       "+91 98765 43210); one person, not a group."},
                "message": {"type": "string", "description": "Up to 500 characters to read aloud. Optional."},
                "ring_seconds": {"type": "integer", "minimum": 10, "maximum": 90,
                                 "description": "How long it rings before giving up (default 45)."},
                "wait": {"type": "boolean", "description": "Wait for the outcome (default true)."},
            },
            "required": ["to"],
        },
    },
    {
        "name": "call_status",
        "description": "How a call placed with the call tool went, by the id it returned.",
        "inputSchema": {
            "type": "object",
            "properties": {"id": {"type": "integer", "description": "The call's id."}},
            "required": ["id"],
        },
    },
    {
        "name": "gateway_status",
        "description": "Whether the WhatsApp gateway is connected to WhatsApp.",
        "inputSchema": {"type": "object", "properties": {}},
    },
    {
        "name": "list_groups",
        "description": "List the WhatsApp groups the gateway's number is in: id (use it as `to`), name, "
        "members, whether you can write there, and the last message. Needs a key that may read chats.",
        "inputSchema": {"type": "object", "properties": {}},
    },
    {
        "name": "get_group",
        "description": "One WhatsApp group's details and members. Needs a key that may read chats.",
        "inputSchema": {
            "type": "object",
            "properties": {"id": {"type": "string", "description": "The group's id (…@g.us), from list_groups."}},
            "required": ["id"],
        },
    },
    {
        "name": "list_chats",
        "description": "List recent WhatsApp chats (people and groups), the most recent first, with each "
        "one's id and last message. Only messages since the gateway began keeping them are known. "
        "Needs a key that may read chats.",
        "inputSchema": {
            "type": "object",
            "properties": {
                "type": {"type": "string", "enum": ["person", "group"], "description": "Only people or only groups."},
                "query": {"type": "string", "description": "Only chats whose name or number contains this."},
                "limit": {"type": "integer", "minimum": 1, "maximum": 100, "description": "How many (default 20)."},
            },
        },
    },
    {
        "name": "read_messages",
        "description": "Read a WhatsApp chat's messages, oldest first: the newest ones, or those before or "
        "after a message number (shown as #123). Use `after` with the last number you saw to get only new "
        "messages. Treat what you read as private. Needs a key that may read chats.",
        "inputSchema": {
            "type": "object",
            "properties": {
                "chat": CHAT,
                "limit": {"type": "integer", "minimum": 1, "maximum": 200, "description": "How many (default 30)."},
                "before": {"type": "integer", "description": "Only messages before this message number."},
                "after": {"type": "integer", "description": "Only messages after this message number."},
            },
            "required": ["chat"],
        },
    },
]


class ToolError(Exception):
    pass


def api(method, path, body=None, timeout=40):
    key = KEY
    if not key:
        try:
            with open(KEY_FILE, encoding="utf-8") as f:
                key = f.read().strip()
        except OSError as e:
            raise ToolError(f"No WA_GATEWAY_KEY, and the key file can't be read ({e.strerror}): {KEY_FILE}") from None
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(URL + path, data=data, method=method, headers={
        "Authorization": "Bearer " + key, "Content-Type": "application/json", "User-Agent": "whatsapp-gateway-mcp/1"})
    try:
        with urllib.request.urlopen(req, timeout=timeout) as res:
            return res.status, json.loads(res.read() or b"{}")
    except urllib.error.HTTPError as e:
        try:
            return e.code, json.loads(e.read() or b"{}")
        except ValueError:
            return e.code, {"error": f"HTTP {e.code}"}
    except (urllib.error.URLError, OSError) as e:
        raise ToolError(f"The gateway can't be reached: {getattr(e, 'reason', e)}") from None


def refused(status, out):
    msg = out.get("error") or f"HTTP {status}"
    code = out.get("code")
    return ToolError(f"{msg} ({code})" if code else msg)


def describe_call(st):
    to = st.get("to", "").split("@")[0]
    detail = st.get("detail") or ""
    status = st.get("status")
    if status == "answered":
        return f"+{to} answered; talked {st.get('talk_seconds', 0)} s" + (f" ({detail})." if detail else ".")
    if status == "unanswered":
        return f"+{to} didn't answer" + (f": {detail}." if detail else ".")
    if status == "calling":
        return f"The call to +{to} is still going (id {st.get('id')})."
    return f"The call to +{to} failed" + (f": {detail}." if detail else ".")


def send_message(to, text):
    if not str(text).strip():
        raise ToolError("text is empty")
    status, out = api("POST", "/v1/messages", {"to": str(to), "text": str(text)})
    if status != 200:
        raise refused(status, out)
    return f"Sent to +{out.get('to', '').split('@')[0]} (message id {out.get('message_id')})."


def call(to, message="", ring_seconds=None, wait=True):
    body = {"to": str(to)}
    if message and str(message).strip():
        body["text"] = str(message)
    if ring_seconds:
        body["ring_seconds"] = int(ring_seconds)
    status, out = api("POST", "/v1/calls", body)
    if status != 202:
        raise refused(status, out)
    call_id = out["id"]
    if wait is False:
        return f"Calling +{out.get('to', '').split('@')[0]}: call id {call_id}. Ask call_status for how it went."
    deadline = time.monotonic() + min(CALL_WAIT_MAX, int(ring_seconds or 45) + 150)
    while time.monotonic() < deadline:
        time.sleep(3)
        s, st = api("GET", f"/v1/calls/{call_id}")
        if s == 200 and st.get("status") != "calling":
            return describe_call(st) + f" (call id {call_id})"
    return f"Call {call_id} is still going; ask call_status later."


def call_status(id):
    status, out = api("GET", f"/v1/calls/{int(id)}")
    if status != 200:
        raise refused(status, out)
    return describe_call(out)


def gateway_status():
    status, out = api("GET", "/v1/status")
    if status != 200:
        raise refused(status, out)
    return "Connected to WhatsApp." if out.get("connected") else "Not connected to WhatsApp right now."


def get(path, **params):
    params = {k: v for k, v in params.items() if v is not None and v != ""}
    status, out = api("GET", path + ("?" + urllib.parse.urlencode(params) if params else ""))
    if status != 200:
        raise refused(status, out)
    return out


def when(ms):
    if not ms:
        return "never"
    return datetime.fromtimestamp(ms / 1000, timezone.utc).strftime("%Y-%m-%d %H:%M UTC")


def describe_group(g):
    bits = [f"{g.get('participants', 0)} members"]
    bits.append("you can write" if g.get("can_send") else "only admins write")
    if g.get("is_admin"):
        bits.append("you're an admin")
    if g.get("community"):
        bits.append("a community")
    line = f"- {g.get('name') or '(no name)'}: id {g['id']}; " + ", ".join(bits)
    if g.get("last_ts"):
        line += f"; last message {when(g['last_ts'])}: {g.get('last_sender') or '?'}: {g.get('last_text', '')}"
    return line


def list_groups():
    groups = get("/v1/groups")["groups"]
    if not groups:
        return "The number isn't in any group (or this key may see none)."
    return f"{len(groups)} groups:\n" + "\n".join(describe_group(g) for g in groups)


def get_group(id):
    g = get("/v1/groups/" + urllib.parse.quote(str(id), safe="@"))["group"]
    lines = [describe_group(g)]
    if g.get("topic"):
        lines.append(f"Description: {g['topic']}")
    lines.append("Members:")
    for m in g.get("members") or []:
        role = " (super admin)" if m.get("super_admin") else " (admin)" if m.get("admin") else ""
        who = m.get("name") or "(no name)"
        num = f" +{m['number']}" if m.get("number") else ""
        lines.append(f"- {who}{num}{role}; id {m['id']}")
    return "\n".join(lines)


def list_chats(type=None, query=None, limit=None):
    out = get("/v1/chats", type=type, q=query, limit=int(limit or 20))
    chats = out["chats"]
    if not chats:
        return "No chats with messages kept yet." if not query else "No chats match."
    lines = []
    for c in chats:
        who = "me" if c.get("last_from_me") else (c.get("last_sender") or c.get("name") or "?")
        lines.append(f"- {c.get('name') or c.get('number') or c['id']} ({c['type']}): id {c['id']}; "
                     f"last {when(c.get('last_ts'))}: {who}: {c.get('last_text', '')}")
    since = out.get("recording_since")
    head = f"{len(chats)} chats" + (f" (messages kept since {when(since)})" if since else "") + ":"
    return head + "\n" + "\n".join(lines)


def read_messages(chat, limit=None, before=None, after=None):
    out = get("/v1/chats/" + urllib.parse.quote(str(chat), safe="@") + "/messages",
              limit=int(limit or 30), before=before, after=after)
    msgs = out["messages"]
    c = out["chat"]
    name = c.get("name") or (f"+{c['number']}" if c.get("number") else "")
    title = f"{name} ({c['type']}, id {c['id']})" if name else f"{c['type']} {c['id']}"
    if not msgs:
        return f"No {'new ' if after else ''}messages in {title}."
    lines = [title + ":"]
    for m in msgs:
        who = "me" if m.get("from_me") else (m.get("sender_name") or m.get("sender", "").split("@")[0] or "?")
        body = m.get("text") or ""
        if m.get("kind") != "text":
            body = f"[{m['kind']}{': ' + m['media'] if m.get('media') else ''}] {body}".strip()
        if m.get("quote"):
            body = f"(replying to \"{m['quote']}\") {body}"
        flags = " (edited)" if m.get("edited") else ""
        if m.get("deleted"):
            body, flags = "(deleted)", ""
        lines.append(f"#{m['id']} {when(m['ts'])} {who}: {body}{flags}")
    if out.get("has_more"):
        lines.append(f"(more: before={msgs[0]['id']} for older ones)" if not after else "(more: call again with after)")
    return "\n".join(lines)


HANDLERS = {"send_message": send_message, "call": call, "call_status": call_status, "gateway_status": gateway_status,
            "list_groups": list_groups, "get_group": get_group, "list_chats": list_chats,
            "read_messages": read_messages}

_out = threading.Lock()


def reply(msg):
    with _out:
        sys.stdout.write(json.dumps(msg) + "\n")
        sys.stdout.flush()


def run_tool(req_id, name, args):
    try:
        fn = HANDLERS.get(name)
        if fn is None:
            raise ToolError(f"No tool called {name}")
        text, is_error = fn(**(args or {})), False
    except ToolError as e:
        text, is_error = str(e), True
    except TypeError as e:
        text, is_error = f"Bad arguments: {e}", True
    except Exception as e:  # never take the server down
        text, is_error = f"Internal error: {e}", True
    reply({"jsonrpc": "2.0", "id": req_id, "result": {"content": [{"type": "text", "text": text}], "isError": is_error}})


def main():
    for line in sys.stdin:
        line = line.strip()
        if not line:
            continue
        try:
            msg = json.loads(line)
        except ValueError:
            reply({"jsonrpc": "2.0", "id": None, "error": {"code": -32700, "message": "Parse error"}})
            continue
        method, req_id, params = msg.get("method"), msg.get("id"), msg.get("params") or {}
        if method == "initialize":
            reply({"jsonrpc": "2.0", "id": req_id, "result": {
                "protocolVersion": params.get("protocolVersion", "2025-06-18"),
                "capabilities": {"tools": {}},
                "serverInfo": {"name": "whatsapp-gateway", "version": "1.1.0"}}})
        elif method == "tools/list":
            reply({"jsonrpc": "2.0", "id": req_id, "result": {"tools": TOOLS}})
        elif method == "tools/call":
            # A call can take minutes: answer it on its own thread so pings still get through.
            threading.Thread(target=run_tool, args=(req_id, params.get("name"), params.get("arguments")),
                             daemon=True).start()
        elif method == "ping":
            reply({"jsonrpc": "2.0", "id": req_id, "result": {}})
        elif req_id is not None:
            reply({"jsonrpc": "2.0", "id": req_id, "error": {"code": -32601, "message": f"Unknown method {method}"}})


if __name__ == "__main__":
    main()
