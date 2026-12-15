# WhatsApp gateway

**One WhatsApp number, shared safely by all your apps and AI agents.**

A small self-hosted server that links to a WhatsApp account as a linked device and gives other
software an HTTP API to **send messages**, **place voice calls** and **read chats and groups**.
Each app gets its own API key, with its own limits and permissions, and an admin page shows
everything that was sent, by whom.

**[Read the API docs →](https://msg.axiosiiitl.dev/docs)** &nbsp;·&nbsp;
[Markdown for agents](https://msg.axiosiiitl.dev/llms.txt) &nbsp;·&nbsp;
[OpenAPI](https://msg.axiosiiitl.dev/openapi.json) &nbsp;·&nbsp;
[MCP server](#for-ai-agents)

```sh
curl -X POST https://msg.axiosiiitl.dev/v1/messages \
  -H "Authorization: Bearer $WA_GATEWAY_KEY" -H "Content-Type: application/json" \
  -d '{"to": "919876543210", "text": "Your order has shipped 📦"}'
```

## Features

- **Messages** to people and groups, from your own number: sign-in codes, alerts, notifications.
- **Voice calls** that ring someone and read a message out loud (ElevenLabs or a local voice),
  or just ring. Good for alerts that mustn't be missed. From the admin page, you can also talk
  through your browser's microphone.
- **Chats and groups**: list the groups the number is in and their members, list recent chats,
  read their messages, and poll for new ones.
- **One key per app**, each limited to the addresses it's used from and the recipients it may
  reach, with its own hourly limits. Calls and chat reading are off unless you turn them on.
  Only a hash of each key is stored.
- **Gateway-wide limits**, so a buggy or leaked key can't get the number banned for spam.
- **An admin page** with every key's log, key management, sending, chats, calls, and the
  sign-in activity. Signing in takes a password and a code sent to you on WhatsApp.
- **Public docs** for app developers and AI agents, served by the gateway itself, as a page,
  as Markdown (`/llms.txt`) and as OpenAPI, with your address and limits filled in.
- **An MCP server**, so agents such as Claude can message, call and read chats as tools.
- **Small and locked down**: one Go binary (with the admin page built in) behind nginx on a Unix
  socket, a tight systemd sandbox, SQLite. It runs in about 10 MB of memory.

## How it works

```mermaid
flowchart LR
  apps["Apps, scripts and CI"] -- "API key" --> nginx
  agents["AI agents (MCP)"] -- "API key" --> nginx
  admin["You, on the admin page"] -- "password + WhatsApp code" --> nginx
  nginx -- "Unix socket" --> gw["whatsapp-gateway<br/>(Go, whatsmeow)"]
  gw -- "messages, chats, groups" --> wa(("WhatsApp"))
  gw -- "Unix socket" --> calls["whatsapp-calls<br/>(Node, Baileys + baileys-voip)"]
  calls -- "voice calls" --> wa
  gw --- db[("gateway.db: keys, log, chats")]
```

- **whatsapp-gateway** is the server: the API, the limits, the log and the admin page. It's
  linked to the number with [whatsmeow](https://github.com/tulir/whatsmeow).
- **whatsapp-calls** places calls. whatsmeow can't make calls, so a small Node service on
  [Baileys](https://github.com/WhiskeySockets/Baileys) and
  [baileys-voip](https://www.npmjs.com/package/baileys-voip) is linked to the same number as a
  second linked device. Only the gateway talks to it, so every call goes through the gateway's
  keys, limits and log, and messages keep working if it's ever unlinked.

## The API at a glance

Send the key as `Authorization: Bearer wag_…`. `to` is a phone number with its country code, or
a chat ID such as a group's `…@g.us`.

| Request | Does | Needs |
| --- | --- | --- |
| `GET /health` | Is the gateway up and connected to WhatsApp? | nothing |
| `GET /v1/status` | The same, checking your key | a key |
| `POST /v1/messages` | Send a text to a person or a group | a key |
| `POST /v1/calls` | Ring someone, and read a text out when they answer | *Can make calls* |
| `GET /v1/calls/{id}` | Answered, unanswered or failed? | *Can make calls* |
| `GET /v1/groups`, `GET /v1/groups/{id}` | The number's groups, and a group's members | *Can read chats and groups* |
| `GET /v1/chats`, `GET /v1/chats/{id}/messages` | Recent chats, and a chat's messages | *Can read chats and groups* |
| `POST /api/sendText`, `GET /api/isConnected` | The original API, kept for older apps | a key |

Every refusal is JSON with a `code` (`rate_limited`, `recipient_not_allowed`, …). The
[full reference](docs/api.md), with errors, limits and examples in curl, TypeScript, Python, Go,
GitHub Actions and no-code tools, is what the gateway serves at `/docs`.

WhatsApp gives a linked device no chat history, so the gateway keeps the messages it sees from
the day it starts (30 days by default), and reading chats only shows those. Messages the gateway
itself sent are kept with their digits hidden, so a key that reads chats can't read back other
apps' sign-in codes.

## For AI agents

[`integrations/hermes/whatsapp_gateway_mcp.py`](integrations/hermes/whatsapp_gateway_mcp.py) is
an MCP server: one Python file, standard library only, over stdio. It gives an agent the tools
`send_message`, `call`, `call_status`, `gateway_status`, `list_groups`, `get_group`,
`list_chats` and `read_messages`, with the agent's own key from `WA_GATEWAY_KEY` (or a file
named by `WA_GATEWAY_KEY_FILE`). The gateway serves it at `/docs/whatsapp_gateway_mcp.py`.

```sh
curl -fsSL https://msg.axiosiiitl.dev/docs/whatsapp_gateway_mcp.py -o ~/whatsapp_gateway_mcp.py
claude mcp add --transport stdio --env WA_GATEWAY_KEY=wag_… whatsapp -- python3 ~/whatsapp_gateway_mcp.py
```

Give an agent a key limited to the people and groups it should reach. Agents that read docs
can start from `/llms.txt`.

## The admin page

At `/admin/` (the bare address opens it too). Signing in takes the admin password, then a
6-digit code sent by WhatsApp to `ADMIN_PHONE`.

| Tab | |
| --- | --- |
| **API keys** | Create, edit, disable and delete keys: addresses, recipients, hourly limits, calls, chat reading. A new key is shown once. |
| **Chats & groups** | Recent chats and every group, a chat's messages, a group's members, sending to any chat, and asking the phone for older messages. |
| **Send a message** | Send from the number yourself, within the gateway's limits. |
| **Calls** | Link the calling device, choose the voice, and place calls: talk through the microphone, have a message read out, or just ring. |
| **Logs** | Every request by every key: time, address, recipient, result, and the start of the text with digits hidden. |
| **Admin activity** | Sign-ins, failures, lockouts, key changes and password changes. |
| **How apps call it** | Examples with this gateway's address, and links to the public docs. |

**Change password** (top right) changes the admin password: it asks for the current one, signs
every other browser out and tells `ADMIN_PHONE` on WhatsApp. On the server,
`sudo wa-gateway password` does the same, also when the password is forgotten.

## Self-hosting

### Requirements

- Linux with systemd, and nginx (or another reverse proxy) with TLS.
- Go 1.26 or newer to build, at `/usr/local/go` (where `deploy/install.sh` looks for it).
- For calls only: Node.js 20 or newer at `/usr/local/bin/node` (as in the calls service's unit),
  `ffmpeg`, and `espeak-ng` for the local voice.
- A WhatsApp account to link (a number of its own is best: the gateway sends as it).

### Install

```sh
git clone https://github.com/MrImmortal09/whatsapp-gateway.git && cd whatsapp-gateway
go test ./...

# Users: the gateway's, and nginx may reach its socket.
sudo useradd --system --home-dir /nonexistent --shell /usr/sbin/nologin wa-gateway
sudo usermod -aG wa-gateway www-data

# Settings (see the table below), readable by the service only.
sudo install -d -m 750 -o root -g wa-gateway /etc/whatsapp-gateway
sudo install -m 640 -o root -g wa-gateway /dev/null /etc/whatsapp-gateway/env
sudoedit /etc/whatsapp-gateway/env

# Build and install a release, the wa-gateway command, and the service.
sudo deploy/install.sh
sudo install -m 644 deploy/whatsapp-gateway.service /etc/systemd/system/
sudo systemctl daemon-reload

# Link the number: scan the QR code in WhatsApp → Settings → Linked devices → Link a device.
sudo install -d -m 700 -o wa-gateway -g wa-gateway /var/lib/whatsapp-gateway
sudo wa-gateway pair
sudo systemctl enable --now whatsapp-gateway

# The admin password (or put a hash in ADMIN_PASSWORD_HASH), and a first key.
sudo wa-gateway password
sudo wa-gateway keys create --name my-app --recipients 919876543210
```

Then put nginx in front: [`deploy/nginx-snippet-whatsapp-gateway.conf`](deploy/nginx-snippet-whatsapp-gateway.conf)
passes on only the API, the docs and the admin page, with rate limits, and
[`deploy/nginx-api.whatsapp.axiosiiitl.dev`](deploy/nginx-api.whatsapp.axiosiiitl.dev) is a
site using it. The gateway trusts nginx's `X-Real-IP`, so behind Cloudflare, have nginx take
the address from `CF-Connecting-IP` first, or keys limited to addresses won't work.

For calls, also run the calls service (it links as a second device, from the admin page's
**Calls** tab):

```sh
sudo useradd --system --home-dir /var/lib/whatsapp-calls --shell /usr/sbin/nologin wa-calls
sudo usermod -aG wa-calls wa-gateway
sudo deploy/install-calls.sh
sudo install -m 644 deploy/whatsapp-calls.service /etc/systemd/system/
sudo systemctl daemon-reload && sudo systemctl enable --now whatsapp-calls
```

### Settings

In `/etc/whatsapp-gateway/env`:

| Variable | Default | |
| --- | --- | --- |
| `LISTEN_ADDR` | `127.0.0.1:3030` | Where it listens: `unix:/run/whatsapp-gateway/gateway.sock` behind nginx |
| `PUBLIC_ORIGIN` | this gateway's | **Set it.** The gateway's address(es), comma-separated, the main one first: the admin page works only from these, and the docs use the first |
| `DATA_DIR` | `/var/lib/whatsapp-gateway` | The session and the database |
| `ADMIN_PHONE` | | Where admin sign-in codes and password-change notices go |
| `ADMIN_PASSWORD_HASH` | | The first admin password's bcrypt hash (`sudo wa-gateway hash-password`). A password set on the admin page or with `wa-gateway password` wins over it |
| `GLOBAL_HOURLY_LIMIT` | 300 | Messages an hour, all keys and the admin page together |
| `GLOBAL_PER_RECIPIENT_HOURLY_LIMIT` | 60 | Messages an hour to one recipient |
| `GLOBAL_CALLS_HOURLY_LIMIT` | 20 | Calls an hour |
| `GLOBAL_CALLS_PER_RECIPIENT_HOURLY_LIMIT` | 5 | Calls an hour to one number |
| `MAX_TEXT_LENGTH` | 16000 | Characters in a message |
| `LOG_RETENTION_DAYS` | 90 | How long the log is kept |
| `CHAT_RETENTION_DAYS` | 30 | How long chats' messages are kept; 0 keeps none |
| `CALLS_SOCKET` | `/run/whatsapp-calls/calls.sock` | The calls service |
| `COOKIE_SECURE` | true | `false` only for a local test over plain HTTP |

### Commands

`sudo wa-gateway …` runs the binary's commands as the service's user:

| Command | |
| --- | --- |
| `keys list` | Every key, its limits, permissions and use |
| `keys create --name NAME [--ips A,B] [--recipients X,Y] [--hourly N] [--per-recipient N] [--calls N] [--chats] [--note TEXT]` | A new key, printed once |
| `keys import --name NAME --sha256 HEX …` | A key you already have, by its SHA-256 |
| `keys delete ID` | Delete a key (its log stays) |
| `password` / `password --clear` | Set the admin password and sign everyone out / go back to `ADMIN_PASSWORD_HASH` |
| `pair` | Link the number again from a QR code (stop the service first) |
| `hash-password` | A bcrypt hash of a password read on stdin |

### Updating

```sh
git pull && go test ./...
sudo deploy/install.sh        # builds, installs releases/<time>-<commit>, repoints current, restarts
sudo deploy/install-calls.sh  # the calls service: npm ci from the lockfile; drops a call in progress
```

Releases stay in `/opt/whatsapp-gateway/releases/`: to roll back, point `current` at the one
before and restart.

### Files

| Path | |
| --- | --- |
| `/opt/whatsapp-gateway/current` | The running release |
| `/etc/whatsapp-gateway/env` | Settings (root:wa-gateway, 640) |
| `/var/lib/whatsapp-gateway/session.db` | The WhatsApp session. **Only one copy may run**: two knock each other off |
| `/var/lib/whatsapp-gateway/gateway.db` | Keys (hashed), the log, admin sessions, chats' messages, the admin password set on the page |
| `/var/lib/whatsapp-gateway/admin-code.log` | Sign-in codes, when WhatsApp can't deliver them |
| `/var/lib/whatsapp-calls/auth/` | The calling device's keys |
| `/var/lib/whatsapp-calls/tts.json` | The voice settings and ElevenLabs key (600) |

### The voice

Without an ElevenLabs key, espeak-ng reads messages out (robotic, but local and free). With a
key saved on the **Calls** tab, ElevenLabs does, in one of its free default voices, with
Multilingual v2 (it reads Hindi too) or Flash v2.5 (quicker, half the credits). The tab plays
samples and tries a sentence of yours. The speech is made while the phone rings, the last 10
texts are cached, and if ElevenLabs fails (credits used up, or "unusual activity", which it says
of many free accounts on cloud servers), espeak-ng takes over. Each message read out is sent to
ElevenLabs.

### If WhatsApp logs the gateway out

The admin page says so. Link it again:

```sh
sudo systemctl stop whatsapp-gateway
sudo mv /var/lib/whatsapp-gateway/session.db /var/lib/whatsapp-gateway/session.db.old
sudo wa-gateway pair
sudo systemctl start whatsapp-gateway
```

## Security

- The gateway listens only on a Unix socket that nginx can reach, and nginx passes on only the
  API, the docs and the admin page; everything else is 404.
- Keys have 256 random bits and are stored as SHA-256 hashes. 20 wrong keys from an address in
  15 minutes lock it out for 15 minutes, for wrong keys only: an app with a right key at the
  same address keeps working. Requests without a valid key are logged at most 120 a minute.
- Admin sign-in: a bcrypt password, then a one-time 6-digit code by WhatsApp (5 minutes, 5
  tries in all, counted before each is compared). 5 failures lock the address out for 15
  minutes, and nginx rate-limits both steps. At most 5 codes are sent in 15 minutes and 30 in a
  day, whoever asks, and at most two passwords are checked at once.
- Lockouts and nginx's limits count an IPv6 caller by its /64, not by its address: one host
  usually holds a whole /64.
  Sessions last 12 hours in an `HttpOnly`, `Secure`, `SameSite=Strict` `__Host-` cookie.
  Changing the password takes the current one, signs every other session out and sends a
  WhatsApp notice. Changes need a custom header and the gateway's own origin, and the page has
  a strict Content Security Policy.
- The log never stores a message: only its first 120 characters with every run of 3 or more
  digits hidden, so sign-in codes don't end up in it.
- Chats' messages are readable only on the admin page and by keys with chat reading turned on,
  limited to their recipients, and every read is logged. An edit or a deletion changes a kept
  message only when it comes from that message's sender (or, for a deletion in a group, from
  one of the group's admins), as in WhatsApp's own apps.
- `gateway.db` and everything else the gateway writes is readable by its own user only.
- Calls are off for every key unless turned on. The calls service listens only on a socket the
  gateway can reach. The admin page's call audio needs the admin session and a call that page
  started.
- Both services run as their own users in a tight systemd sandbox; their state is readable by
  that user and root only.
- The public docs never show keys, numbers or anything about the account.

## Development

```sh
go test ./...                       # unit and HTTP tests, with a fake WhatsApp
go test -race ./...

# Run it locally against a fake WhatsApp: nothing is really sent.
mkdir -p /tmp/wag
export WA_FAKE=1 DATA_DIR=/tmp/wag LISTEN_ADDR=127.0.0.1:8080 PUBLIC_ORIGIN=http://127.0.0.1:8080 COOKIE_SECURE=false
go run . keys create --name dev --chats
go run . serve                       # then open http://127.0.0.1:8080/docs
```

| Path | |
| --- | --- |
| `main.go` | Settings, commands, startup |
| `api.go`, `chats.go`, `calls.go` | The API: messages, chats and groups, calls |
| `admin.go`, `password.go`, `web/` | The admin page (vanilla JS, no build step) |
| `wa.go`, `wa_chats.go`, `phone.go` | WhatsApp: the session, recording chats, recipients |
| `store.go`, `chats_store.go` | SQLite |
| `docs.go`, `docs/` | The public docs (`docs/api.md`, `docs/openapi.json`) |
| `calls/` | The calls service (Node) |
| `integrations/hermes/` | The MCP server |
| `deploy/` | Install scripts, systemd units, nginx config |

---

Built on [whatsmeow](https://github.com/tulir/whatsmeow), [Baileys](https://github.com/WhiskeySockets/Baileys)
and [baileys-voip](https://www.npmjs.com/package/baileys-voip). WhatsApp may ban numbers that
send spam: keep to people who expect your messages.
