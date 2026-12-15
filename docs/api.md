# WhatsApp gateway API

> An HTTP API that sends WhatsApp messages, places WhatsApp voice calls, and reads chats and
> groups, all from one WhatsApp number, for other apps and AI agents. Each app gets its own API
> key, with its own limits and permissions.

Base URL: **`%%BASE%%`**%%OTHER_ORIGINS%%. Gateway version %%VERSION%%.

This document is public and needs no sign-in. It's also served as plain Markdown at
`%%BASE%%/docs.md` and `%%BASE%%/llms.txt` (the same text, for agents), and as an OpenAPI 3.1
description at `%%BASE%%/openapi.json`.

## For AI agents: the short version

- Every request (except `GET /health`) needs a key: `Authorization: Bearer wag_…`. You can't
  make a key yourself: the gateway's owner creates one on the admin page and gives it to you.
  Read it from an environment variable or a secrets file, never from a prompt or a public place.
- Send a message: `POST /v1/messages` with JSON `{"to": "919876543210", "text": "…"}`. `to` is a
  phone number with its country code, or a chat ID such as a group's `…@g.us`.
- Call someone: `POST /v1/calls` with `{"to": "919876543210", "text": "read this out"}`, then
  `GET /v1/calls/{id}` until `status` isn't `calling`.
- Read chats and groups: `GET /v1/groups`, `GET /v1/groups/{id}`, `GET /v1/chats` and
  `GET /v1/chats/{id}/messages`.
- Calls, and reading chats and groups, each work only if the owner turned them on for the key.
  A key may also be limited to some recipients. A `403` says which rule refused it.
- Every answer is JSON. A failure is `{"ok": false, "error": "…", "code": "…"}`: act on `code`.
- Messages come from a real person's number. Only message or call people who expect it, and
  never loop over many recipients: the limits are low on purpose, and spam gets numbers banned.
- An MCP server gives agents all of this as tools: see [MCP](#mcp-server-for-ai-agents).

## Getting and keeping an API key

1. Ask the gateway's owner for a key, and say what it's for: which numbers or groups it will
   message, roughly how many messages an hour, and whether it needs to **make calls** or **read
   chats and groups** (both are off unless the owner turns them on).
2. The key (`wag_` and 43 more characters) is shown once, when it's made. Only a hash of it is
   stored, so a lost key can't be shown again: ask for a new one.
3. Keep it on a server: an environment variable (`WA_GATEWAY_KEY`) or your platform's secrets
   (GitHub Actions secrets, a `.env` file that isn't committed, a secret manager). **Never put it
   in a web page, a mobile app or a public repository**: anyone who has it can send from the number.
4. If it leaks, tell the owner, who can disable or delete it at once on the admin page.

A key can be limited by the owner to:

- **Addresses** it may be used from (IP addresses or ranges). From anywhere else: `403 address_not_allowed`.
- **Recipients** it may message, call and read (numbers, groups or chat IDs). Anything else:
  `403 recipient_not_allowed`, and lists of chats and groups only show those.
- **Hourly limits**: messages an hour (default 60) and messages an hour to one recipient
  (default 10), and calls an hour (default 5) if it may call.
- **Permissions**: *Can make calls* and *Can read chats and groups*.

## Authentication

Send the key in one of these headers:

```http
Authorization: Bearer wag_…
X-API-Key: wag_…
```

(The original API's `key: wag_…` header works too.) No key, or a wrong one, gets `401 unauthorized`.
20 requests with a wrong key from one address within 15 minutes lock that address out for 15
minutes (`429 locked_out`). Only wrong keys are locked out: a request with a right key from the
same address still works. An IPv6 address is counted with the rest of its /64.

## Recipients and chat IDs

`to` (and the `{id}` in chat URLs) takes:

| You give | Means |
| --- | --- |
| `919876543210`, `+91 98765 43210`, `+1 (415) 555-0100` | A phone number with its country code. Spaces, `-`, `(`, `)` and `.` are ignored. |
| `9876543210`, `09876543210` | A 10-digit number (or 11 digits starting with 0) is taken as **Indian** (`91`). |
| `919876543210@s.whatsapp.net` or `919876543210@c.us` | A person's chat ID. |
| `120363012345678901@g.us` | A group's chat ID, from `GET /v1/groups`. |
| `123456789012345@lid` | A hidden chat ID WhatsApp uses for some people, from `GET /v1/chats`. |

Answers always give the canonical form, such as `919876543210@s.whatsapp.net`. In a URL,
encode the ID (`encodeURIComponent`); `@` may also be left as it is.

## Endpoints

| Method and path | What it does | Needs |
| --- | --- | --- |
| `GET /health` | Whether the gateway is up and connected to WhatsApp | nothing |
| `GET /v1/status` | The same, checking your key | a key |
| `POST /v1/messages` | Send a text message to a person or a group | a key |
| `POST /v1/calls` | Place a voice call that rings, and can read a text out | *Can make calls* |
| `GET /v1/calls/{id}` | How a call went | *Can make calls* (your own calls) |
| `GET /v1/groups` | Every group the number is in | *Can read chats and groups* |
| `GET /v1/groups/{id}` | One group, with its members | *Can read chats and groups* |
| `GET /v1/chats` | Recent chats, most recent first | *Can read chats and groups* |
| `GET /v1/chats/{id}/messages` | A chat's messages | *Can read chats and groups* |
| `POST /api/sendText`, `GET /api/isConnected` | The original API, kept for older apps | a key |

### GET /health

No key. Always `200`:

```json
{"status": "ok", "whatsapp": "connected"}
```

`whatsapp` is `connected` or `disconnected`. Use it for uptime checks.

### GET /v1/status

```sh
curl %%BASE%%/v1/status -H "Authorization: Bearer $WA_GATEWAY_KEY"
```

```json
{"ok": true, "connected": true}
```

It checks the key (and its address limit), so it's a good first call to test a new key. It isn't
logged and doesn't count towards any limit.

### POST /v1/messages

Sends a text message.

```sh
curl -X POST %%BASE%%/v1/messages \
  -H "Authorization: Bearer $WA_GATEWAY_KEY" \
  -H "Content-Type: application/json" \
  -d '{"to": "919876543210", "text": "Your order has shipped"}'
```

| Field | Type | |
| --- | --- | --- |
| `to` | string | Required. A number or chat ID ([see above](#recipients-and-chat-ids)), including a group's `…@g.us`. |
| `text` | string | Required, not blank, up to %%MAX_TEXT%% characters. WhatsApp formatting works: `*bold*`, `_italic_`, `~strike~`, `` `code` ``, and line breaks as `\n`. |

`200`:

```json
{"ok": true, "id": 1234, "message_id": "3EB0A1B2C3D4E5F6", "to": "919876543210@s.whatsapp.net"}
```

`id` is the gateway's log entry, `message_id` WhatsApp's. The gateway waits until WhatsApp's
server has the message (up to 30 seconds), so give your HTTP client a timeout of 35 seconds or
more. `200` means WhatsApp accepted it, not that it was delivered or read. Only text can be sent:
no photos, files or reactions.

In a group, the number must be allowed to write: see `can_send` in [GET /v1/groups](#get-v1groups).

### POST /v1/calls

Places a WhatsApp voice call from the number. The key needs *Can make calls*.

```sh
curl -X POST %%BASE%%/v1/calls \
  -H "Authorization: Bearer $WA_GATEWAY_KEY" \
  -H "Content-Type: application/json" \
  -d '{"to": "919876543210", "text": "The payments server is down. Please check.", "ring_seconds": 45}'
```

| Field | Type | |
| --- | --- | --- |
| `to` | string | Required. One person's number: not a group or a `…@lid` ID. |
| `text` | string | Optional, up to 500 characters. When they answer, a voice reads it out twice, then the call ends. Without it, the phone only rings (a nudge), and the call ends 1.5 seconds after an answer. |
| `ring_seconds` | integer | Optional, 10 to 90 (default 45): how long it rings before giving up. |

It answers at once, while the phone rings: `202`:

```json
{"ok": true, "id": 42, "call_id": "C8F1…", "to": "919876543210@s.whatsapp.net", "status": "calling"}
```

Each call counts towards the limits, answered or not, and at most 2 calls run at once on the
whole gateway (`429 too_many_calls`). Calls aren't recorded: nobody can listen to them later.

### GET /v1/calls/{id}

How a call placed with your key went (another key's call is `404 not_found`).

```json
{"ok": true, "id": 42, "call_id": "C8F1…", "to": "919876543210@s.whatsapp.net",
 "status": "answered", "detail": "", "talk_seconds": 14, "created_at": 1765700000000}
```

| `status` | Means |
| --- | --- |
| `calling` | Still ringing, or still talking. Ask again in a few seconds. |
| `answered` | They answered. `talk_seconds` is how long it lasted. |
| `unanswered` | Declined, or not answered within `ring_seconds`; `detail` says which. |
| `failed` | It couldn't be placed or broke off; `detail` says why. |

A call takes at most `ring_seconds` plus the read-out, usually under 2 minutes. Poll every 3 to 5
seconds.

### GET /v1/groups

Every group the number is in (refreshed from WhatsApp at most every 2 minutes). The key needs
*Can read chats and groups*; a key limited to some recipients sees only those groups.

```sh
curl %%BASE%%/v1/groups -H "Authorization: Bearer $WA_GATEWAY_KEY"
```

```json
{"ok": true, "groups": [
  {"id": "120363012345678901@g.us", "name": "Team", "topic": "Deploys and alerts",
   "participants": 12, "is_admin": false, "announce_only": false, "can_send": true,
   "community": false, "created": 1735689600000,
   "last_ts": 1765700000000, "last_text": "On my way", "last_sender": "Asha"}
]}
```

| Field | |
| --- | --- |
| `id` | The group's chat ID: use it as `to`. |
| `name`, `topic` | Its name and description. |
| `participants` | How many members it has. |
| `is_admin` | Whether the gateway's number is an admin there. |
| `announce_only` | Only admins may write. |
| `can_send` | Whether sending there will work: false when only admins may write and the number isn't one, and for a community itself. |
| `community`, `community_id` | Whether it's a community itself; the community a group belongs to. |
| `created` | When it was made, Unix milliseconds. |
| `last_ts`, `last_text`, `last_sender` | The last message the gateway kept from it, if any. |

### GET /v1/groups/{id}

One group, as above, with its members. `{id}` is the group's `…@g.us`.

```json
{"ok": true, "group": {"id": "120363012345678901@g.us", "name": "Team", "participants": 2, "…": "…",
  "members": [
    {"id": "919876543210@s.whatsapp.net", "number": "919876543210", "name": "Asha", "admin": true, "super_admin": false},
    {"id": "123456789012345@lid", "name": "", "admin": false, "super_admin": false}
  ]}}
```

`name` is the name the number has saved for the member, or the member's own WhatsApp name,
or empty. `number` is missing when WhatsApp hides it. A group the number isn't in is
`404 not_found`.

### GET /v1/chats

Chats with messages the gateway has kept, the most recent first.

```sh
curl "%%BASE%%/v1/chats?type=person&limit=20" -H "Authorization: Bearer $WA_GATEWAY_KEY"
```

| Query | |
| --- | --- |
| `type` | `person` or `group`; both if left out. |
| `q` | Only chats whose name or number contains this. |
| `limit` | How many (default 50, at most 500). |

```json
{"ok": true, "chats": [
  {"id": "919876543210@s.whatsapp.net", "name": "Asha", "type": "person", "number": "919876543210",
   "last_ts": 1765700000000, "last_text": "See you at 6", "last_from_me": false, "last_sender": "Asha"}
 ], "recording_since": 1765650000000, "retention_days": %%CHAT_RETENTION%%}
```

`id` is what to use as `to` and in `GET /v1/chats/{id}/messages`. `recording_since` is when the
oldest message kept was stored (0 if none yet). See [what's kept](#what-the-gateway-keeps).

### GET /v1/chats/{id}/messages

A chat's messages, **oldest first**. `{id}` is a chat ID or a phone number.

```sh
curl "%%BASE%%/v1/chats/120363012345678901@g.us/messages?limit=20" -H "Authorization: Bearer $WA_GATEWAY_KEY"
```

| Query | |
| --- | --- |
| `limit` | How many (default 50, at most 200). |
| `before` | Only messages before this message `id`: the page before. |
| `after` | Only messages stored after this message `id`: use it to poll for new ones. |

With neither, you get the newest `limit` messages. `before` and `after` can't be used together.

```json
{"ok": true,
 "chat": {"id": "120363012345678901@g.us", "name": "Team", "type": "group", "…": "…"},
 "messages": [
  {"id": 812, "chat": "120363012345678901@g.us", "message_id": "3EB0…", "ts": 1765700000000,
   "from_me": false, "sender": "919876543210@s.whatsapp.net", "sender_name": "Asha",
   "kind": "text", "text": "On my way", "media": "", "quote": "", "via": "",
   "edited": false, "deleted": false}
 ],
 "has_more": true}
```

| Field | |
| --- | --- |
| `id` | The gateway's number for the message, increasing: the cursor for `before` and `after`. |
| `message_id` | WhatsApp's ID for it. |
| `ts` | When it was sent, Unix milliseconds. |
| `from_me` | Sent by the gateway's number (from the phone or through the gateway). |
| `sender`, `sender_name` | Who wrote it (in a group, the member). |
| `kind` | `text`, `image`, `video`, `gif`, `audio`, `voice`, `document`, `sticker`, `location`, `contact`, `poll`, `event`, `invite` or `other`. |
| `text` | The text, a photo's or video's caption, or a poll's question. |
| `media` | What the attachment was: a file name, a length, coordinates, a poll's options. The file itself isn't kept. |
| `quote` | The start of the message it replies to. |
| `via` | Set when the gateway sent it: `key <name>`, `admin page`, …. Digits in such messages are hidden as `•`. |
| `edited`, `deleted` | It was edited (the text is the new one), or deleted for everyone (the text is gone). |

`has_more` is true when there may be more in that direction (the page was full).

### The original API

Kept so older apps keep working; new apps should use `/v1`.

- `POST /api/sendText` with header `key: wag_…` and body `{"chatId": "919876543210@c.us", "text": "…"}`
  answers `{"success": "true", "messageId": "…"}`, or `{"error": "…"}` with a status code (a failed
  send is `500`).
- `GET /api/isConnected` with the same header answers `{"connected": true}`.

## Errors

Every refusal from `/v1` is JSON with an HTTP status (only an unknown path or a wrong method gets
a plain `404` or `405`):

```json
{"ok": false, "error": "This API key's limit of 60 messages an hour is used up", "code": "rate_limited"}
```

`error` is for people; `code` is for programs.

| HTTP | `code` | Means | What to do |
| --- | --- | --- | --- |
| 400 | `bad_request` | The body or a query value is wrong | Fix the request |
| 400 | `bad_recipient` | `to` or the chat ID isn't valid, or (for calls) isn't one person | Fix it |
| 400 | `not_on_whatsapp` | The number to call has no WhatsApp | Don't retry |
| 400 | `text_too_long` | Over %%MAX_TEXT%% characters (500 for a call) | Shorten it |
| 401 | `unauthorized` | No key, or an unknown or deleted one | Check the key |
| 403 | `key_disabled` | The owner disabled the key | Ask the owner |
| 403 | `address_not_allowed` | The key can't be used from this address | Ask the owner |
| 403 | `recipient_not_allowed` | The key can't message, call or read this recipient | Ask the owner |
| 403 | `calls_not_allowed` | The key can't make calls | Ask the owner |
| 403 | `chats_not_allowed` | The key can't read chats and groups | Ask the owner |
| 404 | `not_found` | No such call for this key; no such group, or the number isn't in it | |
| 429 | `rate_limited` | An hourly limit is used up (the message says which) | Wait; it's a rolling hour |
| 429 | `too_many_calls` | 2 calls are already in progress | Retry in a minute |
| 429 | `locked_out` | Too many wrong keys from this address | Send the right key, or wait 15 minutes |
| 500 | `internal` | The gateway failed | Retry later |
| 502 | `send_failed` | WhatsApp refused or failed the message | See below |
| 502 | `whatsapp_failed` | WhatsApp failed a group or chat lookup | Retry later |
| 502 | `call_failed` | Placing the call failed | Retry later |
| 503 | `whatsapp_unavailable` | The gateway isn't connected to WhatsApp right now | Retry in a minute or two |
| 503 | `calls_unavailable` | The calling device isn't connected | Retry later, or send a message |

A `429` whose body isn't JSON comes from the web server in front, which allows about 10 requests
a second from one address (with bursts of 40).

**Retrying sends.** There's no idempotency key, so a message retried after a timeout or a `502`
may arrive twice. Retry `429`, `503` and connection errors (before any answer) after waiting;
retry a `502` at most once; never retry `4xx` errors other than `429`.

## Limits

Each key has its own hourly limits (see [keys](#getting-and-keeping-an-api-key)). On top, the
whole gateway sends at most **%%GLOBAL_HOURLY%% messages an hour**, and **%%GLOBAL_PER_RECIPIENT%%
an hour to one recipient**, for all apps together, and places at most **%%GLOBAL_CALLS%% calls an
hour** and **%%GLOBAL_CALLS_PER_RECIPIENT%% to one number**, with at most 2 at once. Limits count
over the last 60 minutes, not by clock hour. Only messages sent (or being sent) count;
refused ones don't. Every call placed counts. Status checks and reads have no hourly limit
(beyond the web server's 10 a second).

## What the gateway keeps

- **A log** of every request: time, key, address, recipient, result, and the first 120
  characters of a message with every run of 3 or more digits hidden (so sign-in codes aren't
  stored). The owner sees it on the admin page. Reads of chats are logged once per key and chat
  every 10 minutes.
- **Chats' messages**, for `GET /v1/chats`: what the number receives in its chats and groups,
  what's sent from its phone, and what apps send through the gateway, kept %%CHAT_RETENTION%% days.
  WhatsApp gives the gateway no older history: chats begin when the gateway started keeping
  them (`recording_since`). Messages sent through the gateway are kept with digits hidden, so a
  key that reads chats can't read back another app's codes. Photos, voice notes and files aren't
  downloaded. Status updates and channels aren't kept.

There are **no webhooks**. To react to new messages, poll (see the examples).

## Examples

All examples read the key from the `WA_GATEWAY_KEY` environment variable.

### Shell: an alert from a script or cron job

```sh
#!/bin/sh
# notify.sh "message": sends a WhatsApp message; exits non-zero if it wasn't sent.
set -eu
TO="${WA_TO:-919876543210}"
body=$(jq -n --arg to "$TO" --arg text "$1" '{to: $to, text: $text}')
curl -sS --fail-with-body --max-time 40 -X POST %%BASE%%/v1/messages \
  -H "Authorization: Bearer $WA_GATEWAY_KEY" -H "Content-Type: application/json" -d "$body"
```

`jq` builds the JSON, so quotes and line breaks in the message are safe.

### GitHub Actions: tell a group when a deploy fails

Add the key as a repository secret `WA_GATEWAY_KEY`, and the group's ID as a variable `WA_GROUP`.

```yaml
      - name: Tell the team on WhatsApp
        if: failure()
        env:
          WA_GATEWAY_KEY: ${{ secrets.WA_GATEWAY_KEY }}
          TEXT: "❌ ${{ github.repository }}: ${{ github.workflow }} failed on ${{ github.ref_name }}\n${{ github.server_url }}/${{ github.repository }}/actions/runs/${{ github.run_id }}"
        run: |
          jq -n --arg to "${{ vars.WA_GROUP }}" --arg text "$(printf '%b' "$TEXT")" '{to: $to, text: $text}' |
          curl -sS --fail-with-body --max-time 40 -X POST %%BASE%%/v1/messages \
            -H "Authorization: Bearer $WA_GATEWAY_KEY" -H "Content-Type: application/json" -d @-
```

The runner's address must be allowed by the key: GitHub's own runners use many addresses, so
such a key usually has no address limit, and should then be limited to that group.

### TypeScript or JavaScript (Node 18+, Deno, Bun)

A small typed client with no dependencies (it uses `fetch`). Use it on a server only.

```ts
// whatsapp-gateway.ts
const BASE = "%%BASE%%";
const KEY = process.env.WA_GATEWAY_KEY!; // wag_…

export interface Chat {
  id: string; // use it as `to`
  name: string;
  type: "person" | "group";
  number?: string;
  last_ts: number; // Unix ms
  last_text: string;
  last_from_me: boolean;
  last_sender: string;
}

export interface Group {
  id: string; // "120363…@g.us"
  name: string;
  topic: string;
  participants: number;
  is_admin: boolean;
  announce_only: boolean;
  can_send: boolean;
  community: boolean;
  community_id?: string;
  created: number;
  last_ts: number;
  last_text: string;
  last_sender: string;
  members?: { id: string; number?: string; name: string; admin: boolean; super_admin: boolean }[];
}

export interface Message {
  id: number; // the cursor for `before` and `after`
  chat: string;
  message_id: string;
  ts: number; // Unix ms
  from_me: boolean;
  sender: string;
  sender_name: string;
  kind: "text" | "image" | "video" | "gif" | "audio" | "voice" | "document" | "sticker"
    | "location" | "contact" | "poll" | "event" | "invite" | "other";
  text: string;
  media: string;
  quote: string;
  via: string;
  edited: boolean;
  deleted: boolean;
}

export interface Call {
  id: number;
  call_id: string;
  to: string;
  status: "calling" | "answered" | "unanswered" | "failed";
  detail?: string;
  talk_seconds?: number;
  created_at?: number;
}

export class GatewayError extends Error {
  status: number;
  code: string;
  constructor(status: number, code: string, message: string) {
    super(message);
    this.status = status;
    this.code = code;
  }
}

async function wa<T>(path: string, init: RequestInit = {}): Promise<T> {
  const res = await fetch(BASE + path, {
    ...init,
    headers: { Authorization: `Bearer ${KEY}`, "Content-Type": "application/json", ...init.headers },
    signal: AbortSignal.timeout(40_000),
  });
  const body = await res.json().catch(() => ({}));
  if (!res.ok) throw new GatewayError(res.status, body.code ?? "http_" + res.status, body.error ?? res.statusText);
  return body as T;
}

const query = (params: Record<string, string | number | undefined>) =>
  new URLSearchParams(
    Object.entries(params).filter(([, v]) => v !== undefined).map(([k, v]) => [k, String(v)]),
  ).toString();

/** Sends a text to a number ("919876543210"), a group ("120363…@g.us") or any chat's id. */
export const sendMessage = (to: string, text: string) =>
  wa<{ ok: true; id: number; message_id: string; to: string }>("/v1/messages", {
    method: "POST",
    body: JSON.stringify({ to, text }),
  });

/** Rings a number; with text, reads it out when answered. Resolves when the call is over. */
export async function call(to: string, text?: string, ringSeconds = 45): Promise<Call> {
  const placed = await wa<Call>("/v1/calls", {
    method: "POST",
    body: JSON.stringify({ to, text, ring_seconds: ringSeconds }),
  });
  for (;;) {
    await new Promise((r) => setTimeout(r, 4_000));
    const c = await wa<Call>(`/v1/calls/${placed.id}`);
    if (c.status !== "calling") return c;
  }
}

export const isConnected = () => wa<{ connected: boolean }>("/v1/status").then((r) => r.connected);

/** Every group the gateway's number is in. */
export const listGroups = () => wa<{ groups: Group[] }>("/v1/groups").then((r) => r.groups);

/** One group, with its members. */
export const getGroup = (id: string) =>
  wa<{ group: Group }>(`/v1/groups/${encodeURIComponent(id)}`).then((r) => r.group);

/** Chats with messages kept, the most recent first. */
export const listChats = (opts: { type?: "person" | "group"; q?: string; limit?: number } = {}) =>
  wa<{ chats: Chat[] }>(`/v1/chats?${query(opts)}`).then((r) => r.chats);

/** A chat's messages, oldest first: the newest ones, or `before` / `after` a message's id. */
export const readMessages = (chat: string, opts: { limit?: number; before?: number; after?: number } = {}) =>
  wa<{ chat: Chat; messages: Message[]; has_more: boolean }>(
    `/v1/chats/${encodeURIComponent(chat)}/messages?${query(opts)}`,
  );
```

Using it:

```ts
import { sendMessage, call, listGroups, readMessages, GatewayError } from "./whatsapp-gateway.ts";

// Send to a group found by its name.
const team = (await listGroups()).find((g) => g.name === "Team");
if (team?.can_send) await sendMessage(team.id, "Deploy finished ✅");

// Handle refusals by their code.
try {
  await sendMessage("919876543210", "Your code is 123456");
} catch (e) {
  if (e instanceof GatewayError && e.code === "rate_limited") console.warn("over the limit:", e.message);
  else throw e;
}

// Call, and find out whether they answered.
const result = await call("919876543210", "The payments server is down.");
console.log(result.status, result.talk_seconds);

// Watch a chat for new messages, and answer "ping".
if (team) {
  let after = (await readMessages(team.id, { limit: 1 })).messages.at(-1)?.id ?? 0;
  setInterval(async () => {
    const { messages } = await readMessages(team.id, { after });
    for (const m of messages) {
      after = Math.max(after, m.id);
      if (!m.from_me && m.text.trim().toLowerCase() === "ping") await sendMessage(team.id, "pong");
    }
  }, 15_000);
}
```

### Python (standard library only)

```python
# whatsapp_gateway.py
import json, os, time, urllib.error, urllib.parse, urllib.request

BASE = "%%BASE%%"
KEY = os.environ["WA_GATEWAY_KEY"]


class GatewayError(Exception):
    def __init__(self, status, code, message):
        super().__init__(message)
        self.status, self.code = status, code


def wa(method, path, body=None, **params):
    url = BASE + path
    params = {k: v for k, v in params.items() if v is not None}
    if params:
        url += "?" + urllib.parse.urlencode(params)
    req = urllib.request.Request(url, method=method, data=json.dumps(body).encode() if body is not None else None,
                                 headers={"Authorization": "Bearer " + KEY, "Content-Type": "application/json"})
    try:
        with urllib.request.urlopen(req, timeout=40) as res:
            return json.load(res)
    except urllib.error.HTTPError as e:
        try:
            out = json.load(e)
        except ValueError:
            out = {}
        raise GatewayError(e.code, out.get("code", f"http_{e.code}"), out.get("error", str(e))) from None


def send_message(to, text):
    return wa("POST", "/v1/messages", {"to": to, "text": text})


def call(to, text=None, ring_seconds=45):
    placed = wa("POST", "/v1/calls", {"to": to, "text": text or "", "ring_seconds": ring_seconds})
    while True:
        time.sleep(4)
        c = wa("GET", f"/v1/calls/{placed['id']}")
        if c["status"] != "calling":
            return c


def list_groups():
    return wa("GET", "/v1/groups")["groups"]


def get_group(group_id):
    return wa("GET", "/v1/groups/" + urllib.parse.quote(group_id))["group"]


def list_chats(type=None, q=None, limit=None):
    return wa("GET", "/v1/chats", type=type, q=q, limit=limit)["chats"]


def read_messages(chat, limit=None, before=None, after=None):
    return wa("GET", "/v1/chats/" + urllib.parse.quote(chat) + "/messages", limit=limit, before=before, after=after)


if __name__ == "__main__":
    print(send_message("919876543210", "Hello from Python"))
    for g in list_groups():
        print(g["id"], g["name"], g["participants"], "members")
```

### Go

```go
package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"time"
)

const base = "%%BASE%%"

var client = &http.Client{Timeout: 40 * time.Second}

// Send sends text to a number or chat ID and returns WhatsApp's message ID.
func Send(ctx context.Context, to, text string) (string, error) {
	body, _ := json.Marshal(map[string]string{"to": to, "text": text})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+os.Getenv("WA_GATEWAY_KEY"))
	req.Header.Set("Content-Type", "application/json")
	res, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	var out struct {
		MessageID string `json:"message_id"`
		Error     string `json:"error"`
		Code      string `json:"code"`
	}
	_ = json.NewDecoder(res.Body).Decode(&out)
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("whatsapp gateway: %s (%s, HTTP %d)", out.Error, out.Code, res.StatusCode)
	}
	return out.MessageID, nil
}
```

### No-code tools (n8n, Zapier, Make, Pipedream) and anything with an HTTP step

Use an HTTP request step with:

- Method `POST`, URL `%%BASE%%/v1/messages`
- Headers `Authorization: Bearer <your key>` (store it as a credential, not in plain text) and
  `Content-Type: application/json`
- JSON body `{"to": "919876543210", "text": "…"}`, mapping fields from earlier steps

To react to incoming messages, use a schedule trigger (every minute or so) that calls
`GET /v1/chats/{id}/messages?after=<last id>` and remembers the last `id` it saw.

### Alerts from monitoring (Alertmanager, Grafana, Uptime Kuma, …)

These send their own webhook formats, which the gateway doesn't read. Either use the tool's
generic "custom HTTP / webhook" notifier with a body template that produces
`{"to": "…", "text": "…"}` (Grafana and Uptime Kuma can), or run a few lines of code that turn
the webhook into a `POST /v1/messages`.

### OpenAPI: Postman, code generators, GPT actions

`%%BASE%%/openapi.json` describes every endpoint here, with the bearer key as its security
scheme. Import it into Postman or Insomnia, generate a client with any OpenAPI generator, or give
it to an agent framework that turns OpenAPI operations into tools.

## MCP server (for AI agents)

An [MCP](https://modelcontextprotocol.io) server gives an agent (Claude Code, Claude Desktop,
Cursor, Hermes and any other MCP client) these tools: `send_message`, `call`, `call_status`,
`gateway_status`, `list_groups`, `get_group`, `list_chats` and `read_messages`. It's one Python
file using only the standard library (Python 3.8+), talking over stdio.

```sh
mkdir -p ~/.local/share/whatsapp-gateway
curl -fsSL %%BASE%%/docs/whatsapp_gateway_mcp.py -o ~/.local/share/whatsapp-gateway/whatsapp_gateway_mcp.py
```

Its settings come from the environment:

| Variable | |
| --- | --- |
| `WA_GATEWAY_URL` | The gateway, `%%BASE%%` (the default). |
| `WA_GATEWAY_KEY` | The agent's key. |
| `WA_GATEWAY_KEY_FILE` | Or a file holding it (mode 600), if the key shouldn't sit in the client's config. |

Claude Code:

```sh
claude mcp add --transport stdio --env WA_GATEWAY_KEY=wag_… whatsapp -- python3 ~/.local/share/whatsapp-gateway/whatsapp_gateway_mcp.py
```

Claude Desktop, Cursor and most other clients (`mcpServers` in their JSON config; use the full
path to the file):

```json
{
  "mcpServers": {
    "whatsapp": {
      "command": "python3",
      "args": ["/home/you/.local/share/whatsapp-gateway/whatsapp_gateway_mcp.py"],
      "env": {"WA_GATEWAY_KEY_FILE": "/home/you/.config/whatsapp-gateway/key"}
    }
  }
}
```

Give the agent a key limited to the people and groups it should reach, with low hourly limits,
and turn on calls or chat reading only if it needs them. The tools a key can't use answer with
the reason (for example `chats_not_allowed`).

## Good practice

- One key per app or agent, so each can be limited, watched and revoked on its own.
- Keep messages for people who expect them. Many messages to people who never wrote to the
  number, or identical messages to many people, get WhatsApp numbers banned.
- Check `GET /health` or `GET /v1/status` before a batch, and back off on `503`.
- Poll no more often than every 10 seconds, and use `after` so each poll returns only new messages.
- Treat what you read from chats as private: don't log it or pass it on further than needed.
