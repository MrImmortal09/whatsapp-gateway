package main

import (
	"database/sql"
	"errors"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// The chats the gateway's WhatsApp account takes part in, and their messages, as the
// gateway sees them: from the moment it runs this version on, plus what the phone sends
// when asked for older messages. Kept for CHAT_RETENTION_DAYS.
const chatSchema = `
CREATE TABLE IF NOT EXISTS chats (
	jid           TEXT PRIMARY KEY,                -- …@s.whatsapp.net, …@g.us, or …@lid when the number isn't known
	wa_jid        TEXT NOT NULL DEFAULT '',        -- the address WhatsApp itself used last (a …@lid one, for some)
	name          TEXT NOT NULL DEFAULT '',        -- a group's subject, or the contact's name
	is_group      INTEGER NOT NULL DEFAULT 0,
	last_ts       INTEGER NOT NULL DEFAULT 0,      -- Unix ms of the newest message; 0: none kept
	last_text     TEXT NOT NULL DEFAULT '',
	last_from_me  INTEGER NOT NULL DEFAULT 0,
	last_sender   TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS chats_last_ts ON chats(last_ts);
CREATE TABLE IF NOT EXISTS chat_messages (
	id           INTEGER PRIMARY KEY AUTOINCREMENT, -- the API's cursor
	chat         TEXT NOT NULL,
	msg_id       TEXT NOT NULL,                     -- WhatsApp's message ID
	ts           INTEGER NOT NULL,                  -- Unix ms, WhatsApp's time
	stored_at    INTEGER NOT NULL,
	from_me      INTEGER NOT NULL DEFAULT 0,
	sender       TEXT NOT NULL DEFAULT '',
	sender_name  TEXT NOT NULL DEFAULT '',
	kind         TEXT NOT NULL,                     -- text, image, video, gif, audio, voice, document, sticker, location, contact, poll, event, invite, other
	text         TEXT NOT NULL DEFAULT '',          -- the text or caption; digits blanked in what the gateway sent
	media        TEXT NOT NULL DEFAULT '',          -- a file name, a length, coordinates
	quote        TEXT NOT NULL DEFAULT '',          -- the start of the message it replies to
	via          TEXT NOT NULL DEFAULT '',          -- '' seen on WhatsApp; else what in the gateway sent it
	edited       INTEGER NOT NULL DEFAULT 0,
	deleted      INTEGER NOT NULL DEFAULT 0,
	UNIQUE (chat, msg_id)
);
CREATE INDEX IF NOT EXISTS chat_messages_chat_ts ON chat_messages(chat, ts, id);
CREATE INDEX IF NOT EXISTS chat_messages_stored ON chat_messages(stored_at);
`

type chatMessage struct {
	ID         int64  `json:"id"`
	Chat       string `json:"chat"`
	MessageID  string `json:"message_id"`
	TS         int64  `json:"ts"`
	FromMe     bool   `json:"from_me"`
	Sender     string `json:"sender"`
	SenderName string `json:"sender_name"`
	Kind       string `json:"kind"`
	Text       string `json:"text"`
	Media      string `json:"media"`
	Quote      string `json:"quote"`
	Via        string `json:"via"`
	Edited     bool   `json:"edited"`
	Deleted    bool   `json:"deleted"`
}

type chatSummary struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Type       string `json:"type"` // person or group
	Number     string `json:"number,omitempty"`
	LastTS     int64  `json:"last_ts"`
	LastText   string `json:"last_text"`
	LastFromMe bool   `json:"last_from_me"`
	LastSender string `json:"last_sender"`
	waJID      string
}

// kindLabels name a message that has no text of its own, in chat lists.
var kindLabels = map[string]string{
	"image": "Photo", "video": "Video", "gif": "GIF", "audio": "Audio", "voice": "Voice message",
	"document": "Document", "sticker": "Sticker", "location": "Location", "contact": "Contact",
	"poll": "Poll", "event": "Event", "invite": "Group invitation", "other": "Message",
}

// previewOf is a message's one-line summary, as chat lists show it.
func previewOf(m *chatMessage) string {
	if m.Deleted {
		return "This message was deleted"
	}
	text := strings.Join(strings.Fields(m.Text), " ")
	if label, ok := kindLabels[m.Kind]; ok {
		switch {
		case text != "":
			text = label + ": " + text
		case m.Media != "":
			text = label + ": " + m.Media
		default:
			text = label
		}
	}
	return truncateRunes(text, 120)
}

func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}

// maskDigits blanks every run of three or more digits, as the log does, so the codes the
// gateway sends for other apps can't be read back from its chats.
func maskDigits(text string) string {
	return digitRun.ReplaceAllStringFunc(text, func(s string) string { return strings.Repeat("•", len(s)) })
}

// SaveChatMessage stores a message once (by chat and WhatsApp's ID) and makes it its
// chat's last message if it's the newest. name, when given, becomes the chat's name.
func (s *store) SaveChatMessage(m *chatMessage, name string, isGroup bool, waJID string) (bool, error) {
	now := nowMs()
	res, err := s.db.Exec(`INSERT OR IGNORE INTO chat_messages (chat, msg_id, ts, stored_at, from_me, sender, sender_name,
		kind, text, media, quote, via) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.Chat, m.MessageID, m.TS, now, boolInt(m.FromMe), m.Sender, m.SenderName, m.Kind, m.Text, m.Media, m.Quote, m.Via)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if name != "" {
			return false, s.SetChatName(m.Chat, name, isGroup)
		}
		return false, nil
	}
	m.ID, _ = res.LastInsertId()
	_, err = s.db.Exec(`INSERT INTO chats (jid, wa_jid, name, is_group, last_ts, last_text, last_from_me, last_sender)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(jid) DO UPDATE SET
			wa_jid = CASE WHEN excluded.wa_jid != '' THEN excluded.wa_jid ELSE chats.wa_jid END,
			name = CASE WHEN excluded.name != '' THEN excluded.name ELSE chats.name END,
			is_group = excluded.is_group,
			last_text = CASE WHEN excluded.last_ts >= chats.last_ts THEN excluded.last_text ELSE chats.last_text END,
			last_from_me = CASE WHEN excluded.last_ts >= chats.last_ts THEN excluded.last_from_me ELSE chats.last_from_me END,
			last_sender = CASE WHEN excluded.last_ts >= chats.last_ts THEN excluded.last_sender ELSE chats.last_sender END,
			last_ts = MAX(chats.last_ts, excluded.last_ts)`,
		m.Chat, waJID, name, boolInt(isGroup), m.TS, previewOf(m), boolInt(m.FromMe), m.SenderName)
	return true, err
}

// SetChatName names a chat (a group's subject, say), keeping its messages.
func (s *store) SetChatName(jid, name string, isGroup bool) error {
	_, err := s.db.Exec(`INSERT INTO chats (jid, name, is_group) VALUES (?, ?, ?)
		ON CONFLICT(jid) DO UPDATE SET name = excluded.name, is_group = excluded.is_group`, jid, name, boolInt(isGroup))
	return err
}

// author is who an edit or a deletion comes from.
type author struct {
	fromMe  bool     // the gateway's own account (this device or another of its devices)
	ids     []string // otherwise, the sender in every form known: its number and its hidden ID
	inGroup bool
}

// own is the condition that a message is the author's own. In a chat with one person
// whatever isn't from me is from them; in a group the sender has to match.
func (a author) own() (string, []any) {
	switch {
	case a.fromMe:
		return ` AND from_me = 1`, nil
	case !a.inGroup:
		return ` AND from_me = 0`, nil
	case len(a.ids) == 0:
		return ` AND 0`, nil
	}
	args := make([]any, len(a.ids))
	for i, id := range a.ids {
		args[i] = id
	}
	return ` AND from_me = 0 AND sender IN (?` + strings.Repeat(`, ?`, len(a.ids)-1) + `)`, args
}

// EditChatMessage puts an edit's new text in place of the old, if the edit comes from
// the message's own sender.
func (s *store) EditChatMessage(chat, msgID, kind, text, media string, by author) error {
	own, args := by.own()
	res, err := s.db.Exec(`UPDATE chat_messages SET kind = ?, text = ?, media = ?, edited = 1 WHERE chat = ? AND msg_id = ?`+own,
		append([]any{kind, text, media, chat, msgID}, args...)...)
	if err := oneRow(res, err); err != nil {
		return err
	}
	return s.refreshChatLast(chat)
}

// DeleteChatMessage forgets the content of a message its sender deleted for everyone.
func (s *store) DeleteChatMessage(chat, msgID string, by author) error {
	own, args := by.own()
	res, err := s.db.Exec(`UPDATE chat_messages SET text = '', media = '', quote = '', deleted = 1 WHERE chat = ? AND msg_id = ?`+own,
		append([]any{chat, msgID}, args...)...)
	if err := oneRow(res, err); err != nil {
		return err
	}
	return s.refreshChatLast(chat)
}

// DeleteChatMessageAsAdmin forgets the content of a message a group's admin deleted for
// everyone. The caller has checked that it was an admin.
func (s *store) DeleteChatMessageAsAdmin(chat, msgID string) error {
	res, err := s.db.Exec(`UPDATE chat_messages SET text = '', media = '', quote = '', deleted = 1 WHERE chat = ? AND msg_id = ?`,
		chat, msgID)
	if err := oneRow(res, err); err != nil {
		return err
	}
	return s.refreshChatLast(chat)
}

// HasChatMessage reports whether a message is kept.
func (s *store) HasChatMessage(chat, msgID string) bool {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM chat_messages WHERE chat = ? AND msg_id = ?`, chat, msgID).Scan(&n)
	return err == nil && n > 0
}

func (s *store) refreshChatLast(chat string) error {
	msgs, err := s.ChatMessages(chat, 0, 0, 1)
	if err != nil || len(msgs) == 0 {
		return err
	}
	m := msgs[0]
	_, err = s.db.Exec(`UPDATE chats SET last_ts = ?, last_text = ?, last_from_me = ?, last_sender = ? WHERE jid = ?`,
		m.TS, previewOf(&m), boolInt(m.FromMe), m.SenderName, chat)
	return err
}

const chatColumns = `jid, wa_jid, name, is_group, last_ts, last_text, last_from_me, last_sender`

func scanChat(sc interface{ Scan(...any) error }) (*chatSummary, error) {
	var c chatSummary
	var group, fromMe int
	if err := sc.Scan(&c.ID, &c.waJID, &c.Name, &group, &c.LastTS, &c.LastText, &fromMe, &c.LastSender); err != nil {
		return nil, err
	}
	c.Type, c.LastFromMe = "person", fromMe == 1
	if group == 1 {
		c.Type = "group"
	} else if user, server, ok := strings.Cut(c.ID, "@"); ok && server == "s.whatsapp.net" {
		c.Number = user
	}
	return &c, nil
}

// GetChat finds one chat, or returns nil.
func (s *store) GetChat(jid string) (*chatSummary, error) {
	c, err := scanChat(s.db.QueryRow(`SELECT `+chatColumns+` FROM chats WHERE jid = ?`, jid))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return c, err
}

type chatFilter struct {
	Query   string   // part of a name or an ID
	Type    string   // "", person or group
	Only    []string // when not empty: only these chat IDs (a key's recipients)
	Limit   int
	WithAll bool // also chats with no message kept (groups known by name only)
}

// ListChats returns chats, the most recently active first.
func (s *store) ListChats(f chatFilter) ([]*chatSummary, error) {
	q := `SELECT ` + chatColumns + ` FROM chats WHERE 1 = 1`
	var args []any
	if !f.WithAll {
		q += ` AND last_ts > 0`
	}
	switch f.Type {
	case "person":
		q += ` AND is_group = 0`
	case "group":
		q += ` AND is_group = 1`
	}
	if term := strings.TrimSpace(f.Query); term != "" {
		term = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(term)
		q += ` AND (name LIKE ? ESCAPE '\' OR jid LIKE ? ESCAPE '\')`
		args = append(args, "%"+term+"%", "%"+term+"%")
	}
	if len(f.Only) > 0 {
		q += ` AND jid IN (?` + strings.Repeat(`, ?`, len(f.Only)-1) + `)`
		for _, j := range f.Only {
			args = append(args, j)
		}
	}
	if f.Limit <= 0 || f.Limit > 500 {
		f.Limit = 100
	}
	q += ` ORDER BY last_ts DESC, name LIMIT ?`
	args = append(args, f.Limit)
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*chatSummary{}
	for rows.Next() {
		c, err := scanChat(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

const messageColumns = `id, chat, msg_id, ts, from_me, sender, sender_name, kind, text, media, quote, via, edited, deleted`

// ChatMessages returns a chat's messages, oldest first: the newest `limit` of them; or
// with before (a message's id), the ones just older than it; or with after (an id),
// those stored after it, which includes older ones the phone sent later.
func (s *store) ChatMessages(chat string, before, after int64, limit int) ([]chatMessage, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var rows *sql.Rows
	var err error
	switch {
	case after > 0:
		rows, err = s.db.Query(`SELECT `+messageColumns+` FROM chat_messages WHERE chat = ? AND id > ? ORDER BY id LIMIT ?`, chat, after, limit)
	case before > 0:
		var ts int64
		if err := s.db.QueryRow(`SELECT ts FROM chat_messages WHERE id = ? AND chat = ?`, before, chat).Scan(&ts); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return []chatMessage{}, nil
			}
			return nil, err
		}
		rows, err = s.db.Query(`SELECT `+messageColumns+` FROM chat_messages WHERE chat = ? AND (ts < ? OR (ts = ? AND id < ?))
			ORDER BY ts DESC, id DESC LIMIT ?`, chat, ts, ts, before, limit)
	default:
		rows, err = s.db.Query(`SELECT `+messageColumns+` FROM chat_messages WHERE chat = ? ORDER BY ts DESC, id DESC LIMIT ?`, chat, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []chatMessage{}
	for rows.Next() {
		var m chatMessage
		var fromMe, edited, deleted int
		if err := rows.Scan(&m.ID, &m.Chat, &m.MessageID, &m.TS, &fromMe, &m.Sender, &m.SenderName, &m.Kind, &m.Text,
			&m.Media, &m.Quote, &m.Via, &edited, &deleted); err != nil {
			return nil, err
		}
		m.FromMe, m.Edited, m.Deleted = fromMe == 1, edited == 1, deleted == 1
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].TS != out[j].TS {
			return out[i].TS < out[j].TS
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// OldestChatMessage is the oldest message kept in a chat, or nil.
func (s *store) OldestChatMessage(chat string) (*chatMessage, error) {
	var m chatMessage
	var fromMe int
	err := s.db.QueryRow(`SELECT id, msg_id, ts, from_me FROM chat_messages WHERE chat = ? ORDER BY ts, id LIMIT 1`, chat).
		Scan(&m.ID, &m.MessageID, &m.TS, &fromMe)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	m.Chat, m.FromMe = chat, fromMe == 1
	return &m, err
}

// ChatsSince is when the oldest message kept was stored (0: none).
func (s *store) ChatsSince() int64 {
	var since sql.NullInt64
	_ = s.db.QueryRow(`SELECT MIN(stored_at) FROM chat_messages`).Scan(&since)
	return since.Int64
}

// PruneChats drops messages older than the retention (by their time and when they were
// stored, so older ones fetched from the phone stay as long as new ones), and then the
// chats left without any.
func (s *store) PruneChats(now int64, retention time.Duration) error {
	cutoff := now - retention.Milliseconds()
	res, err := s.db.Exec(`DELETE FROM chat_messages WHERE ts < ? AND stored_at < ?`, cutoff, cutoff)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil
	}
	for _, q := range []string{
		`DELETE FROM chats WHERE is_group = 0 AND NOT EXISTS (SELECT 1 FROM chat_messages m WHERE m.chat = chats.jid)`,
		`UPDATE chats SET last_ts = 0, last_text = '', last_from_me = 0, last_sender = ''
			WHERE is_group = 1 AND last_ts > 0 AND NOT EXISTS (SELECT 1 FROM chat_messages m WHERE m.chat = chats.jid)`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			return err
		}
	}
	return nil
}
