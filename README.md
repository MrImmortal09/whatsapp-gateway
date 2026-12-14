# WhatsApp gateway

Sends WhatsApp messages for other apps through one linked WhatsApp account, using
[whatsmeow](https://github.com/tulir/whatsmeow), and lets them read the account's chats and
groups. One Go binary with an embedded admin page, plus a small Node service for voice calls.
It runs as `whatsapp-gateway.service` at `https://msg.axiosiiitl.dev`, and also at
`https://api.whatsapp.axiosiiitl.dev`, an older address.

- **One key per app.** Each key can be limited to the addresses it's used from and to the
  recipients it may message, and has its own hourly limits. Only a SHA-256 of each key is
  stored, so a key is shown once, when it's made.
- **Admin page** at `https://msg.axiosiiitl.dev/admin/` (the bare address opens it too): every key's log (time,
  caller's address, recipient, result, the start of the text with digits hidden), the last
  24 hours' counts, making, editing, disabling and deleting keys, and sending a message yourself
  (logged as "admin page", within the gateway's limits). Signing in takes the
  admin password and then a 6-digit code sent by WhatsApp to `ADMIN_PHONE`.
- **Chats and groups** (since 1.1.0): the admin page's **Chats & groups** tab lists the recent
  chats and every group the number is in, shows a chat's messages (and a group's members), and
  sends to it. Apps can do the same with a key that has **Can read chats and groups** turned on,
  which is off for every key unless an admin turns it on.
- **Calls** (since 2026-12-13): WhatsApp voice calls from the same number, placed by
  `whatsapp-calls.service`, a second linked device ([baileys-voip](https://www.npmjs.com/package/baileys-voip)).
  From the admin page you can talk through the browser's microphone, have a message read out,
  or just ring. Apps can call only with a key that has **Can make calls** turned on, which is
  off for every key unless an admin turns it on.
- **The original API still works** (`POST /api/sendText` with a `key` header), so older apps
  need no change.

## For apps: sending a message

```sh
curl -X POST https://msg.axiosiiitl.dev/v1/messages \
  -H "Authorization: Bearer wag_…" \
  -H "Content-Type: application/json" \
  -d '{"to": "919876543210", "text": "Your code is 123456"}'
```

`to` takes `919876543210`, `+91 98765 43210`, a 10-digit Indian number, or a chat ID
(`…@s.whatsapp.net`, `…@c.us`, a group's `…@g.us`, or a `…@lid` ID from the chat list). The key
can also go in an `X-API-Key` header.

Success: `200 {"ok": true, "id": 123, "message_id": "3EB0…", "to": "919876543210@s.whatsapp.net"}`.
Failure: `{"ok": false, "error": "…", "code": "…"}` with

| HTTP | `code`                                   | Meaning                                              |
| ---- | ---------------------------------------- | ---------------------------------------------------- |
| 400  | `bad_request`, `bad_recipient`, `text_too_long` | Fix the request                               |
| 401  | `unauthorized`                           | No key, or an unknown or deleted one                 |
| 403  | `key_disabled`, `address_not_allowed`, `recipient_not_allowed` | The key may not do this     |
| 429  | `rate_limited`, `locked_out`             | A limit is used up; or 20 wrong keys from this address in 15 minutes locked it out for 15 minutes |
| 502  | `send_failed`                            | WhatsApp refused or failed                           |
| 503  | `whatsapp_unavailable`                   | The gateway isn't connected to WhatsApp              |

`GET /v1/status` (with a key) answers `{"ok": true, "connected": true}`. `GET /health`
needs no key: `{"status": "ok", "whatsapp": "connected"}`.

The original API: `POST /api/sendText`, header `key: <key>`, body
`{"chatId": "919876543210@c.us", "text": "…"}`, answering `{"success": "true", "messageId": "…"}`
or `{"error": "…"}`; and `GET /api/isConnected` → `{"connected": true}`. Any key works with
both APIs.

Keep keys in the app's server-side secrets, never in a browser or mobile app.

## For apps: chats and groups

Only with a key that has **Can read chats and groups** on (admin page → API keys → Edit, or
`wa-gateway keys create --chats`). A key limited to some recipients sees and reads only those
chats. To write to a group, or to any chat, send a message as above with the chat's `id` as `to`.

```sh
curl https://msg.axiosiiitl.dev/v1/groups -H "Authorization: Bearer wag_…"
# {"ok": true, "groups": [{"id": "120363…@g.us", "name": "Team", "participants": 12, "can_send": true, …}]}

curl -X POST https://msg.axiosiiitl.dev/v1/messages \
  -H "Authorization: Bearer wag_…" -H "Content-Type: application/json" \
  -d '{"to": "120363…@g.us", "text": "Deploy finished"}'

curl "https://msg.axiosiiitl.dev/v1/chats/120363…@g.us/messages?limit=20" -H "Authorization: Bearer wag_…"
# {"ok": true, "chat": {…}, "messages": [{"id": 812, "ts": 1765000000000, "from_me": false,
#   "sender_name": "Asha", "kind": "text", "text": "On my way", …}], "has_more": true}
```

| Request | Answers |
| --- | --- |
| `GET /v1/groups` | Every group the number is in: `id`, `name`, `topic`, `participants`, `is_admin`, `announce_only`, `can_send` (false where only admins write, unless the number is one, and for a community itself), `community`, and the last message kept (`last_ts`, `last_text`, `last_sender`). |
| `GET /v1/groups/{id}` | One group, with `members` (`id`, `number`, `name`, `admin`). |
| `GET /v1/chats` | Chats with messages kept, most recent first: `id` (use it as `to`), `name`, `type` (`person` or `group`), `number`, `last_ts`, `last_text`, `last_from_me`, `last_sender`. `?type=person\|group`, `?q=` part of a name or number, `?limit=` (50, up to 500). |
| `GET /v1/chats/{id}/messages` | Messages, oldest first: `id` (the cursor), `message_id`, `ts` (Unix ms), `from_me`, `sender`, `sender_name`, `kind` (`text`, `image`, `video`, `gif`, `audio`, `voice`, `document`, `sticker`, `location`, `contact`, `poll`, `event`, `invite`, `other`), `text` (or the caption), `media` (a file name, a length, coordinates), `quote` (what it replies to), `via`, `edited`, `deleted`; and `has_more`. `?limit=` (50, up to 200), `?before=<id>` for older ones, `?after=<id>` for those stored since (to poll for new ones). `{id}` takes a number too. |

Refusals are as for messages, plus 403 `chats_not_allowed` (reading is off for the key), 404
`not_found` (no such group, or the number isn't in it) and 502 `whatsapp_failed`. Reads are
logged (kind "read"), once per key and chat every 10 minutes.

**What's kept.** WhatsApp gives a linked device no chat history of its own, so the gateway
keeps the messages it sees from when it starts running 1.1.0: what people write in its chats
and groups, what's sent from the phone, and what apps send through the gateway. It keeps them
`CHAT_RETENTION_DAYS` (30) days. Messages the gateway sent are kept with every run of 3 or more
digits hidden, as in the log, so a key that reads chats can't read back the codes other apps
send. Photos, voice notes and files aren't downloaded: a message says what it was. Status
updates and channels aren't kept. On the admin page, **Ask the phone for older messages** asks
the phone (if it's online) for the 50 messages before the oldest one kept in a chat.

### TypeScript

A small client for Node 18+, Deno or Bun (it uses `fetch`), with examples; the admin page's
**How apps call it** tab has the same, with a copy button.

```ts
// whatsapp-gateway.ts: a small client for the WhatsApp gateway (Node 18+, Deno or Bun).
// Keep the key on your server (an environment variable), never in a browser or an app.
const BASE = "https://msg.axiosiiitl.dev";
const KEY = process.env.WA_GATEWAY_KEY!; // wag_…, from the admin page's API keys tab

export interface Chat {
  id: string; // use it as `to`: "919876543210@s.whatsapp.net", "120363…@g.us" or "…@lid"
  name: string;
  type: "person" | "group";
  number?: string;
  last_ts: number; // Unix ms
  last_text: string;
  last_from_me: boolean;
  last_sender: string;
}

export interface Group {
  id: string;
  name: string;
  topic: string;
  participants: number;
  is_admin: boolean;
  announce_only: boolean; // only admins may write
  can_send: boolean;
  community: boolean;
  last_ts: number;
  last_text: string;
  members?: { id: string; number?: string; name: string; admin: boolean }[];
}

export interface Message {
  id: number; // the cursor for `before` and `after`
  message_id: string;
  chat: string;
  ts: number; // Unix ms
  from_me: boolean;
  sender: string;
  sender_name: string;
  kind: "text" | "image" | "video" | "gif" | "audio" | "voice" | "document" | "sticker"
    | "location" | "contact" | "poll" | "event" | "invite" | "other";
  text: string; // the text, or a photo's caption
  media: string; // a file name, a length, coordinates
  quote: string; // the start of the message it replies to
  via: string; // set when the gateway sent it (digits are hidden then)
  edited: boolean;
  deleted: boolean;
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
  });
  const body = await res.json().catch(() => ({}));
  if (!res.ok || body.ok === false) throw new GatewayError(res.status, body.code ?? "http_" + res.status, body.error ?? res.statusText);
  return body as T;
}

const query = (params: Record<string, string | number | undefined>) =>
  new URLSearchParams(Object.entries(params).filter(([, v]) => v !== undefined).map(([k, v]) => [k, String(v)])).toString();

/** Sends a text to a number ("919876543210"), a group ("120363…@g.us") or any chat's id. */
export const sendMessage = (to: string, text: string) =>
  wa<{ ok: true; id: number; message_id: string; to: string }>("/v1/messages", {
    method: "POST",
    body: JSON.stringify({ to, text }),
  });

/** Every group the gateway's number is in. */
export const listGroups = () => wa<{ groups: Group[] }>("/v1/groups").then((r) => r.groups);

/** One group, with its members. */
export const getGroup = (id: string) =>
  wa<{ group: Group }>(`/v1/groups/${encodeURIComponent(id)}`).then((r) => r.group);

/** Chats with messages kept, the most recent first. */
export const listChats = (opts: { type?: "person" | "group"; q?: string; limit?: number } = {}) =>
  wa<{ chats: Chat[] }>("/v1/chats?" + query(opts)).then((r) => r.chats);

/** A chat's messages, oldest first: the newest ones, or `before` / `after` a message's id. */
export const readMessages = (chat: string, opts: { limit?: number; before?: number; after?: number } = {}) =>
  wa<{ chat: Chat; messages: Message[]; has_more: boolean }>(
    `/v1/chats/${encodeURIComponent(chat)}/messages?${query(opts)}`,
  );

// ---- Examples ----

// Send to a group, found by its name.
const groups = await listGroups();
const team = groups.find((g) => g.name === "Team");
if (!team) throw new Error("not in a group called Team");
if (team.can_send) await sendMessage(team.id, "Deploy finished ✅");

// Read its last 20 messages.
const { messages } = await readMessages(team.id, { limit: 20 });
for (const m of messages) {
  const who = m.from_me ? "me" : m.sender_name || m.sender;
  console.log(new Date(m.ts).toLocaleString(), who + ":", m.text || `[${m.kind}] ${m.media}`);
}

// The 10 most recent chats with people.
for (const c of await listChats({ type: "person", limit: 10 })) {
  console.log(c.name || c.number, "·", c.last_text);
}

// Watch the group for new messages, and answer "ping".
let after = messages.at(-1)?.id ?? 0;
setInterval(async () => {
  const r = await readMessages(team.id, { after });
  for (const m of r.messages) {
    after = Math.max(after, m.id);
    if (!m.from_me && m.text.trim().toLowerCase() === "ping") await sendMessage(team.id, "pong");
  }
}, 15_000);
```

## For apps: making a call

Only with a key that has **Can make calls** on (admin page → API keys → Edit).

```sh
curl -X POST https://msg.axiosiiitl.dev/v1/calls \
  -H "Authorization: Bearer wag_…" \
  -H "Content-Type: application/json" \
  -d '{"to": "919876543210", "text": "The server is down", "ring_seconds": 45}'
```

It rings `to` on WhatsApp. With a `text` (up to 500 characters), the call reads it out twice
when answered, then hangs up. The voice is the one set on the admin page's Calls tab (see
below); without one it only rings, and
hangs up 1.5 s after an answer. `ring_seconds` is 10 to 90 (default 45). Calls go to one
person, never a group, and the key's recipient limits apply.

The answer comes at once: `202 {"ok": true, "id": 42, "call_id": "…", "status": "calling"}`.
Then `GET /v1/calls/42` (same key) gives `{"ok": true, "status": "…", "detail": "…",
"talk_seconds": 9, …}`, where `status` is `calling`, `answered`, `unanswered` (declined or no
answer; `detail` says which) or `failed`. Refusals are as for messages, plus 403
`calls_not_allowed` (calls are off for the key) and 503 `calls_unavailable` (the calls device
isn't linked or connected).

### For agents: an MCP server

`integrations/hermes/whatsapp_gateway_mcp.py` is an MCP server (stdio, Python standard library
only) that gives an agent the tools `send_message`, `call`, `call_status` and `gateway_status`,
with the agent's own key read from `WA_GATEWAY_KEY_FILE`. It was written for a
[Hermes](https://github.com/NousResearch/hermes-agent) agent, as an MCP server in its
`config.yaml`, and works with any MCP client.

## Limits

Per key: messages an hour (default 60) and messages an hour to one recipient (default 10),
set on the admin page. For the whole gateway: `GLOBAL_HOURLY_LIMIT` (300) and
`GLOBAL_PER_RECIPIENT_HOURLY_LIMIT` (60), to keep the WhatsApp number from being flagged for
spam. Only messages sent (or being sent) count; refused ones don't.

Calls: per key, calls an hour (default 5, up to 100). For the whole gateway, the admin page's
calls included: `GLOBAL_CALLS_HOURLY_LIMIT` (20) and `GLOBAL_CALLS_PER_RECIPIENT_HOURLY_LIMIT`
(5). Every call placed counts, answered or not. At most 2 calls run at once.

## Running it

| What                     | Where                                                      |
| ------------------------ | ---------------------------------------------------------- |
| Service                  | `whatsapp-gateway.service`, user `wa-gateway`, sandboxed   |
| Binary                   | `/opt/whatsapp-gateway/current` → `releases/<time>-<commit>` |
| Settings and secrets     | `/etc/whatsapp-gateway/env` (root:wa-gateway, 640)         |
| WhatsApp session, database | `/var/lib/whatsapp-gateway/` (`session.db`, `gateway.db`; 700) |
| Socket nginx talks to    | `/run/whatsapp-gateway/gateway.sock` (`www-data` is in group `wa-gateway`) |
| nginx site               | `/etc/nginx/sites-available/api.whatsapp.axiosiiitl.dev` (both addresses), with `/etc/nginx/snippets/whatsapp-gateway.conf` |
| Commands                 | `sudo wa-gateway keys list` (and `create`, `delete`, `pair`) |
| Calls service            | `whatsapp-calls.service`, user `wa-calls`, sandboxed; Node 24 (`/usr/local/bin/node`) |
| Its code                 | `/opt/whatsapp-calls/current` → `releases/<time>` (`calls/` here, with its `node_modules` from `package-lock.json`) |
| Its linked device's keys | `/var/lib/whatsapp-calls/auth/` (700, `wa-calls`)          |
| Its voice settings and ElevenLabs key | `/var/lib/whatsapp-calls/tts.json` (600, `wa-calls`) |
| Its socket               | `/run/whatsapp-calls/calls.sock` (group `wa-calls`, which only `wa-gateway` is also in) |

Settings (`/etc/whatsapp-gateway/env`):

| Variable | Meaning |
| --- | --- |
| `LISTEN_ADDR` | `unix:/run/whatsapp-gateway/gateway.sock` |
| `ADMIN_PASSWORD_HASH` | bcrypt hash: `printf '%s\n' 'the password' \| sudo wa-gateway hash-password` |
| `ADMIN_PHONE` | where admin sign-in codes go |
| `PUBLIC_ORIGIN` | `https://msg.axiosiiitl.dev,https://api.whatsapp.axiosiiitl.dev`: the addresses the admin page may be used from (checked on admin requests); the first is the main one |
| `GLOBAL_HOURLY_LIMIT`, `GLOBAL_PER_RECIPIENT_HOURLY_LIMIT`, `MAX_TEXT_LENGTH`, `LOG_RETENTION_DAYS` | 300, 60, 16000, 90 |
| `CHAT_RETENTION_DAYS` | 30: how long chats' messages are kept; 0 keeps none (the chat list and reading chats then show nothing, groups still list) |
| `GLOBAL_CALLS_HOURLY_LIMIT`, `GLOBAL_CALLS_PER_RECIPIENT_HOURLY_LIMIT` | 20, 5 |
| `CALLS_SOCKET` | `/run/whatsapp-calls/calls.sock` |

If WhatsApp can't deliver an admin sign-in code, the code is written to
`/var/lib/whatsapp-gateway/admin-code.log` instead (`sudo cat` it).

### Building and deploying

```sh
cd ~/whatsapp-gateway
/usr/local/go/bin/go test ./...
sudo deploy/install.sh        # builds, installs a release, repoints current, restarts
sudo deploy/install-calls.sh  # the calls service: npm ci from the lockfile, new release, restart
```

Restarting `whatsapp-calls` drops any call in progress; the device stays linked.

### The calls device

Calls come from a second linked device on the same number (it shows on the phone under
Linked devices as Chrome on Mac OS). It's separate from the gateway's own session, so linking,
unlinking or losing it never affects messages. Link it on the admin page, in the **Calls** tab:
**Link with a QR code** (scan it from WhatsApp → Settings → Linked devices → Link a device) or
**Link with a phone number** (type the code shown into the phone). **Unlink** there, or
removing it on the phone, stops calls. Incoming calls are left alone: the phone rings as
always.

### The voice that reads messages out

Without an ElevenLabs key, espeak-ng (a robotic, local voice, through ffmpeg) reads messages.
With one, saved on the Calls tab (**Voice for read-out calls**), ElevenLabs does, in one of its
free default voices (the only ones a free account may use over the API): **Bella -
Professional, Bright, Warm** unless another is picked there, with Multilingual v2 (it reads
Hindi too) or Flash v2.5 (quicker, half the credits). The tab lists the voices (even before a
key is saved), plays ElevenLabs' own samples (free), and reads a sentence of yours in the chosen
voice (uses credits; at most 20 tries an hour). It shows the credits used this month if the key
may read them.

- The key needs "Text to Speech" access and "Voices" read access ("User" read too, for the
  credits). It's checked with ElevenLabs before it's saved, and never shown again (only its
  last 4 characters).
- The speech is made while the phone rings, so it's ready when they answer; a phone that never
  rings costs nothing. The last 10 texts are kept, so the same message again costs nothing.
- If ElevenLabs fails (credits used up, the key refused, "unusual activity", which ElevenLabs
  says of many free accounts used from cloud servers), espeak-ng reads the message and the
  call's log says why. The tab shows the last failure.
- Each message read out is sent to ElevenLabs, digits included.

### Linking a phone again

Only one copy of a session may run: two knock each other off. If WhatsApp logs the gateway
out (the admin page says so), link it again:

```sh
sudo systemctl stop whatsapp-gateway
sudo mv /var/lib/whatsapp-gateway/session.db /var/lib/whatsapp-gateway/session.db.old   # only if it's still there
sudo wa-gateway pair          # scan the QR code: WhatsApp → Linked devices → Link a device
sudo systemctl start whatsapp-gateway
```

## Security

- The server listens only on a Unix socket that nginx can reach; it believes nginx's
  `X-Real-IP` only there. nginx serves only the API's paths and the admin page (`/` sends you
  there); everything else is 404.
- Keys have 256 random bits and are stored as SHA-256 hashes. Wrong keys lock an address out
  (20 in 15 minutes → 15 minutes).
- Admin sign-in: bcrypt password, then a one-time 6-digit code (5 minutes, 5 tries) by
  WhatsApp; 5 failures lock the address out for 15 minutes, and nginx rate-limits both steps.
  Sessions last 12 hours, in an `HttpOnly`, `Secure`, `SameSite=Strict` `__Host-` cookie.
  Changes need a custom header and our own origin (no cross-site requests), and the page has a
  strict Content Security Policy.
- The log keeps 90 days. It never stores a message's text: only its first 120 characters with
  every run of 3 or more digits blanked, so codes don't end up in it.
- Chats: the messages of the account's chats are kept for `CHAT_RETENTION_DAYS` (30), in
  `gateway.db`, readable by the service's user and root only. Messages the gateway sent are kept
  with their digits blanked. Only the admin page and keys with **Can read chats and groups**
  (off unless turned on, and limited to a key's recipients) can read them, and every read by a
  key is logged.
- The service runs as its own user with a tight systemd sandbox; its state is readable by
  that user and root only.
- Calls: off for every key unless an admin turns them on, with their own limits. The calls
  service listens only on a socket the gateway can reach (not nginx). A call's audio from the
  admin page goes over a WebSocket through the gateway, which needs the admin session, our own
  origin, and a live call that page started; the page may use the microphone, nothing else.
  Logs keep only a call's outcome, the start of its text with digits blanked, and the last 4
  digits of numbers in the service's own log. The ElevenLabs key is readable by `wa-calls` and
  root only, and the gateway passes it on without logging it.
