package main

import (
	"database/sql"
	"errors"
	"log"
	"os"
	"regexp"
	"strings"
	"time"
)

var errNotFound = errors.New("not found")

const schema = `
CREATE TABLE IF NOT EXISTS api_keys (
	id                          TEXT PRIMARY KEY,
	name                        TEXT NOT NULL,
	key_hash                    BLOB NOT NULL UNIQUE,  -- SHA-256 of the key; the key itself isn't stored
	hint                        TEXT NOT NULL,
	created_at                  INTEGER NOT NULL,      -- Unix ms
	created_by                  TEXT NOT NULL,
	enabled                     INTEGER NOT NULL DEFAULT 1,
	allowed_ips                 TEXT NOT NULL DEFAULT '',  -- comma-separated; empty: any
	allowed_recipients          TEXT NOT NULL DEFAULT '',  -- comma-separated chat IDs; empty: any
	hourly_limit                INTEGER NOT NULL,
	per_recipient_hourly_limit  INTEGER NOT NULL,
	note                        TEXT NOT NULL DEFAULT '',
	last_used_at                INTEGER NOT NULL DEFAULT 0,
	deleted_at                  INTEGER                -- deleted keys stay, so their log keeps its name
);
CREATE TABLE IF NOT EXISTS logs (
	id           INTEGER PRIMARY KEY AUTOINCREMENT,
	ts           INTEGER NOT NULL,          -- Unix ms
	key_id       TEXT,                      -- NULL: no key or an unknown one; '_admin': admin sign-in codes; '_site': sent from the admin page
	kind         TEXT NOT NULL,             -- send, status, call, read (chats and groups)
	endpoint     TEXT NOT NULL,
	ip           TEXT NOT NULL,
	recipient    TEXT NOT NULL DEFAULT '',
	status       TEXT NOT NULL,             -- sending, sent, failed, rejected, ok; calls: calling, answered, unanswered
	http_status  INTEGER NOT NULL DEFAULT 0,
	error        TEXT NOT NULL DEFAULT '',
	preview      TEXT NOT NULL DEFAULT '',  -- start of the text, digits blanked
	length       INTEGER NOT NULL DEFAULT 0,
	message_id   TEXT NOT NULL DEFAULT '',  -- a call's call ID
	duration_ms  INTEGER NOT NULL DEFAULT 0
	-- talk_ms (added later): how long an answered call lasted
);
CREATE INDEX IF NOT EXISTS logs_key_ts ON logs(key_id, ts);
CREATE INDEX IF NOT EXISTS logs_ts ON logs(ts);
CREATE INDEX IF NOT EXISTS logs_recipient_ts ON logs(recipient, ts);
CREATE TABLE IF NOT EXISTS admin_sessions (
	token_hash  BLOB PRIMARY KEY,
	created_at  INTEGER NOT NULL,
	expires_at  INTEGER NOT NULL,
	ip          TEXT NOT NULL,
	user_agent  TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS admin_codes (
	challenge_hash  BLOB PRIMARY KEY,
	code_hash       BLOB NOT NULL,
	expires_at      INTEGER NOT NULL,
	attempts        INTEGER NOT NULL DEFAULT 0,
	ip              TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS admin_events (
	id      INTEGER PRIMARY KEY AUTOINCREMENT,
	ts      INTEGER NOT NULL,
	ip      TEXT NOT NULL,
	event   TEXT NOT NULL,
	detail  TEXT NOT NULL DEFAULT ''
);
`

type store struct{ db *sql.DB }

func openStore(path string) (*store, error) {
	db, err := sql.Open("sqlite", sqliteDSN(path)+"&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	if _, err := db.Exec(schema + chatSchema + settingsSchema); err != nil {
		db.Close()
		return nil, err
	}
	// The file holds the chats: the service's alone, whatever umask first made it.
	for _, f := range []string{path, path + "-wal", path + "-shm"} {
		if err := os.Chmod(f, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("making %s private: %v", f, err)
		}
	}
	if err := migrate(db); err != nil {
		db.Close()
		return nil, err
	}
	return &store{db: db}, nil
}

// migrate adds the columns that came after the first schema. New keys, and the
// keys that existed before calls (or chats) did, can't make calls (or read chats)
// until it's turned on.
func migrate(db *sql.DB) error {
	for _, c := range []struct{ table, column, def string }{
		{"api_keys", "calls_enabled", "INTEGER NOT NULL DEFAULT 0"},
		{"api_keys", "calls_hourly_limit", "INTEGER NOT NULL DEFAULT 5"},
		{"logs", "talk_ms", "INTEGER NOT NULL DEFAULT 0"},
		{"api_keys", "chats_enabled", "INTEGER NOT NULL DEFAULT 0"},
	} {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, c.table, c.column).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			if _, err := db.Exec(`ALTER TABLE ` + c.table + ` ADD COLUMN ` + c.column + ` ` + c.def); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *store) Close() error { return s.db.Close() }

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ---- keys ----

type apiKey struct {
	ID                      string   `json:"id"`
	Name                    string   `json:"name"`
	Hint                    string   `json:"hint"`
	CreatedAt               int64    `json:"created_at"`
	CreatedBy               string   `json:"created_by"`
	Enabled                 bool     `json:"enabled"`
	AllowedIPs              []string `json:"allowed_ips"`
	AllowedRecipients       []string `json:"allowed_recipients"`
	HourlyLimit             int      `json:"hourly_limit"`
	PerRecipientHourlyLimit int      `json:"per_recipient_hourly_limit"`
	Note                    string   `json:"note"`
	CallsEnabled            bool     `json:"calls_enabled"`
	CallsHourlyLimit        int      `json:"calls_hourly_limit"`
	ChatsEnabled            bool     `json:"chats_enabled"`
	LastUsed                int64    `json:"last_used"`
	DeletedAt               int64    `json:"deleted_at"`
	Sent24h                 int      `json:"sent_24h"`
	Failed24h               int      `json:"failed_24h"`
	Rejected24h             int      `json:"rejected_24h"`
	Calls24h                int      `json:"calls_24h"`
	hash                    []byte
}

const keyColumns = `id, name, hint, created_at, created_by, enabled, allowed_ips, allowed_recipients,
	hourly_limit, per_recipient_hourly_limit, note, last_used_at, COALESCE(deleted_at, 0),
	calls_enabled, calls_hourly_limit, chats_enabled, key_hash`

func scanKey(sc interface{ Scan(...any) error }) (*apiKey, error) {
	var k apiKey
	var ips, recips string
	var enabled, calls, chats int
	err := sc.Scan(&k.ID, &k.Name, &k.Hint, &k.CreatedAt, &k.CreatedBy, &enabled, &ips, &recips,
		&k.HourlyLimit, &k.PerRecipientHourlyLimit, &k.Note, &k.LastUsed, &k.DeletedAt,
		&calls, &k.CallsHourlyLimit, &chats, &k.hash)
	if err != nil {
		return nil, err
	}
	k.Enabled, k.CallsEnabled, k.ChatsEnabled = enabled == 1, calls == 1, chats == 1
	k.AllowedIPs, k.AllowedRecipients = splitList(ips), splitList(recips)
	return &k, nil
}

// KeyByHash finds a key that isn't deleted, or returns nil.
func (s *store) KeyByHash(hash []byte) (*apiKey, error) {
	k, err := scanKey(s.db.QueryRow(`SELECT `+keyColumns+` FROM api_keys WHERE key_hash = ? AND deleted_at IS NULL`, hash))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return k, err
}

func (s *store) KeyByID(id string) (*apiKey, error) {
	k, err := scanKey(s.db.QueryRow(`SELECT `+keyColumns+` FROM api_keys WHERE id = ? AND deleted_at IS NULL`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNotFound
	}
	return k, err
}

func (s *store) CreateKey(k *apiKey) error {
	_, err := s.db.Exec(`INSERT INTO api_keys (id, name, key_hash, hint, created_at, created_by, enabled,
		allowed_ips, allowed_recipients, hourly_limit, per_recipient_hourly_limit, note,
		calls_enabled, calls_hourly_limit, chats_enabled)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		k.ID, k.Name, k.hash, k.Hint, k.CreatedAt, k.CreatedBy, boolInt(k.Enabled),
		strings.Join(k.AllowedIPs, ","), strings.Join(k.AllowedRecipients, ","),
		k.HourlyLimit, k.PerRecipientHourlyLimit, k.Note, boolInt(k.CallsEnabled), k.CallsHourlyLimit, boolInt(k.ChatsEnabled))
	return err
}

func (s *store) UpdateKey(k *apiKey) error {
	res, err := s.db.Exec(`UPDATE api_keys SET name = ?, enabled = ?, allowed_ips = ?, allowed_recipients = ?,
		hourly_limit = ?, per_recipient_hourly_limit = ?, note = ?, calls_enabled = ?, calls_hourly_limit = ?,
		chats_enabled = ? WHERE id = ? AND deleted_at IS NULL`,
		k.Name, boolInt(k.Enabled), strings.Join(k.AllowedIPs, ","), strings.Join(k.AllowedRecipients, ","),
		k.HourlyLimit, k.PerRecipientHourlyLimit, k.Note, boolInt(k.CallsEnabled), k.CallsHourlyLimit,
		boolInt(k.ChatsEnabled), k.ID)
	return oneRow(res, err)
}

func (s *store) DeleteKey(id string, now int64) error {
	res, err := s.db.Exec(`UPDATE api_keys SET deleted_at = ?, enabled = 0 WHERE id = ? AND deleted_at IS NULL`, now, id)
	return oneRow(res, err)
}

func (s *store) TouchKey(id string, now int64) {
	_, _ = s.db.Exec(`UPDATE api_keys SET last_used_at = ? WHERE id = ?`, now, id)
}

func oneRow(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errNotFound
	}
	return nil
}

// ListKeys returns the keys with their last 24 hours' counts.
func (s *store) ListKeys(includeDeleted bool) ([]*apiKey, error) {
	q := `SELECT ` + keyColumns + ` FROM api_keys`
	if !includeDeleted {
		q += ` WHERE deleted_at IS NULL`
	}
	q += ` ORDER BY deleted_at IS NOT NULL, created_at`
	rows, err := s.db.Query(q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := []*apiKey{}
	byID := map[string]*apiKey{}
	for rows.Next() {
		k, err := scanKey(rows)
		if err != nil {
			return nil, err
		}
		keys = append(keys, k)
		byID[k.ID] = k
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	stats, err := s.db.Query(`SELECT key_id, SUM(status = 'sent'), SUM(status = 'failed'), SUM(status = 'rejected'),
		SUM(kind = 'call' AND status IN ('calling', 'answered', 'unanswered'))
		FROM logs WHERE ts >= ? AND key_id IS NOT NULL GROUP BY key_id`, nowMs()-24*3600*1000)
	if err != nil {
		return nil, err
	}
	defer stats.Close()
	for stats.Next() {
		var id string
		var sent, failed, rejected, calls int
		if err := stats.Scan(&id, &sent, &failed, &rejected, &calls); err != nil {
			return nil, err
		}
		if k := byID[id]; k != nil {
			k.Sent24h, k.Failed24h, k.Rejected24h, k.Calls24h = sent, failed, rejected, calls
		}
	}
	return keys, stats.Err()
}

// ---- logs ----

type logEntry struct {
	ID         int64  `json:"id"`
	TS         int64  `json:"ts"`
	KeyID      string `json:"key_id"`
	KeyName    string `json:"key_name"`
	KeyDeleted bool   `json:"key_deleted"`
	Kind       string `json:"kind"`
	Endpoint   string `json:"endpoint"`
	IP         string `json:"ip"`
	Recipient  string `json:"recipient"`
	Status     string `json:"status"`
	HTTPStatus int    `json:"http_status"`
	Error      string `json:"error"`
	Preview    string `json:"preview"`
	Length     int    `json:"length"`
	MessageID  string `json:"message_id"`
	DurationMs int64  `json:"duration_ms"`
	TalkMs     int64  `json:"talk_ms"`
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (s *store) InsertLog(e *logEntry) (int64, error) {
	res, err := s.db.Exec(`INSERT INTO logs (ts, key_id, kind, endpoint, ip, recipient, status, http_status,
		error, preview, length, message_id, duration_ms) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.TS, nullable(e.KeyID), e.Kind, e.Endpoint, e.IP, e.Recipient, e.Status, e.HTTPStatus,
		e.Error, e.Preview, e.Length, e.MessageID, e.DurationMs)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *store) FinishLog(id int64, status string, httpStatus int, errMsg, messageID string, durationMs int64) error {
	_, err := s.db.Exec(`UPDATE logs SET status = ?, http_status = ?, error = ?, message_id = ?, duration_ms = ? WHERE id = ?`,
		status, httpStatus, errMsg, messageID, durationMs, id)
	return err
}

// FailInterrupted marks sends left "sending", and calls left "calling", by a
// crash or stop as failed.
func (s *store) FailInterrupted() (int64, error) {
	res, err := s.db.Exec(`UPDATE logs SET status = 'failed', error = 'the gateway stopped before WhatsApp answered' WHERE status = 'sending'`)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	res, err = s.db.Exec(`UPDATE logs SET status = 'failed', error = 'the gateway restarted during the call, so its outcome is unknown' WHERE status = 'calling'`)
	if err != nil {
		return n, err
	}
	m, _ := res.RowsAffected()
	return n + m, nil
}

// SetMessageID records a call's call ID as soon as it's known.
func (s *store) SetMessageID(id int64, messageID string) error {
	_, err := s.db.Exec(`UPDATE logs SET message_id = ? WHERE id = ?`, messageID, id)
	return err
}

// FinishCall records how a call ended.
func (s *store) FinishCall(id int64, status string, reason string, durationMs, talkMs int64) error {
	_, err := s.db.Exec(`UPDATE logs SET status = ?, http_status = 200, error = ?, duration_ms = ?, talk_ms = ? WHERE id = ?`,
		status, reason, durationMs, talkMs, id)
	return err
}

// CountCalls counts calls made (not refused) since a time, for one key and/or
// one recipient ("" for any).
func (s *store) CountCalls(since int64, keyID, recipient string) (int, error) {
	q := `SELECT COUNT(*) FROM logs WHERE kind = 'call' AND status != 'rejected' AND ts >= ?`
	args := []any{since}
	if keyID != "" {
		q += ` AND key_id = ?`
		args = append(args, keyID)
	}
	if recipient != "" {
		q += ` AND recipient = ?`
		args = append(args, recipient)
	}
	var n int
	err := s.db.QueryRow(q, args...).Scan(&n)
	return n, err
}

// CallLog returns one call's log entry.
func (s *store) CallLog(id int64) (*logEntry, error) {
	var e logEntry
	var key sql.NullString
	err := s.db.QueryRow(`SELECT id, ts, key_id, kind, recipient, status, http_status, error, preview, length,
		message_id, duration_ms, talk_ms FROM logs WHERE id = ? AND kind = 'call'`, id).Scan(&e.ID, &e.TS, &key, &e.Kind,
		&e.Recipient, &e.Status, &e.HTTPStatus, &e.Error, &e.Preview, &e.Length, &e.MessageID, &e.DurationMs, &e.TalkMs)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNotFound
	}
	e.KeyID = key.String
	return &e, err
}

// CountSends counts messages sent or being sent since a time, for one key
// and/or one recipient ("" for any).
func (s *store) CountSends(since int64, keyID, recipient string) (int, error) {
	q := `SELECT COUNT(*) FROM logs WHERE kind = 'send' AND status IN ('sent', 'sending') AND ts >= ?`
	args := []any{since}
	if keyID != "" {
		q += ` AND key_id = ?`
		args = append(args, keyID)
	}
	if recipient != "" {
		q += ` AND recipient = ?`
		args = append(args, recipient)
	}
	var n int
	err := s.db.QueryRow(q, args...).Scan(&n)
	return n, err
}

// Totals counts the requests since a time by result: calls (calls true) or
// everything else.
func (s *store) Totals(since int64, calls bool) (map[string]int, error) {
	out := map[string]int{"sent": 0, "failed": 0, "rejected": 0}
	q := `SELECT status, COUNT(*) FROM logs WHERE ts >= ? AND kind != 'call' AND status IN ('sent', 'failed', 'rejected') GROUP BY status`
	if calls {
		out = map[string]int{"answered": 0, "unanswered": 0, "failed": 0, "rejected": 0, "calling": 0}
		q = `SELECT status, COUNT(*) FROM logs WHERE ts >= ? AND kind = 'call' GROUP BY status`
	}
	rows, err := s.db.Query(q, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var st string
		var n int
		if err := rows.Scan(&st, &n); err != nil {
			return nil, err
		}
		out[st] = n
	}
	return out, rows.Err()
}

type logFilter struct {
	KeyID  string // "" all, "_none" no or unknown key, or a key ID
	Status string
	Kind   string // "" or "all": everything
	Query  string // part of a recipient or an address
	Before int64  // only entries with a smaller ID
	Limit  int
}

var searchChars = regexp.MustCompile(`[^0-9A-Za-z.:@+-]`)

func (s *store) QueryLogs(f logFilter) ([]logEntry, error) {
	q := `SELECT l.id, l.ts, COALESCE(l.key_id, ''), COALESCE(k.name, ''), k.deleted_at IS NOT NULL, l.kind, l.endpoint,
		l.ip, l.recipient, l.status, l.http_status, l.error, l.preview, l.length, l.message_id, l.duration_ms, l.talk_ms
		FROM logs l LEFT JOIN api_keys k ON k.id = l.key_id WHERE 1 = 1`
	var args []any
	switch f.KeyID {
	case "":
	case "_none":
		q += ` AND l.key_id IS NULL`
	default:
		q += ` AND l.key_id = ?`
		args = append(args, f.KeyID)
	}
	if f.Status != "" {
		q += ` AND l.status = ?`
		args = append(args, f.Status)
	}
	if f.Kind != "" && f.Kind != "all" {
		q += ` AND l.kind = ?`
		args = append(args, f.Kind)
	}
	if term := searchChars.ReplaceAllString(f.Query, ""); term != "" {
		q += ` AND (l.recipient LIKE ? OR l.ip LIKE ?)`
		args = append(args, "%"+term+"%", "%"+term+"%")
	}
	if f.Before > 0 {
		q += ` AND l.id < ?`
		args = append(args, f.Before)
	}
	if f.Limit <= 0 || f.Limit > 500 {
		f.Limit = 100
	}
	q += ` ORDER BY l.id DESC LIMIT ?`
	args = append(args, f.Limit)

	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []logEntry{}
	for rows.Next() {
		var e logEntry
		var deleted sql.NullBool
		if err := rows.Scan(&e.ID, &e.TS, &e.KeyID, &e.KeyName, &deleted, &e.Kind, &e.Endpoint, &e.IP,
			&e.Recipient, &e.Status, &e.HTTPStatus, &e.Error, &e.Preview, &e.Length, &e.MessageID, &e.DurationMs, &e.TalkMs); err != nil {
			return nil, err
		}
		e.KeyDeleted = deleted.Valid && deleted.Bool && e.KeyName != ""
		out = append(out, e)
	}
	return out, rows.Err()
}

// ---- admin sign-in ----

func (s *store) CreateSession(hash []byte, created, expires int64, ip, ua string) error {
	_, err := s.db.Exec(`INSERT INTO admin_sessions (token_hash, created_at, expires_at, ip, user_agent) VALUES (?, ?, ?, ?, ?)`,
		hash, created, expires, ip, ua)
	return err
}

func (s *store) SessionValid(hash []byte, now int64) bool {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM admin_sessions WHERE token_hash = ? AND expires_at > ?`, hash, now).Scan(&n)
	return err == nil && n == 1
}

func (s *store) DeleteSession(hash []byte) error {
	_, err := s.db.Exec(`DELETE FROM admin_sessions WHERE token_hash = ?`, hash)
	return err
}

func (s *store) CreateCode(challengeHash, codeHash []byte, expires int64, ip string) error {
	_, err := s.db.Exec(`INSERT INTO admin_codes (challenge_hash, code_hash, expires_at, ip) VALUES (?, ?, ?, ?)`,
		challengeHash, codeHash, expires, ip)
	return err
}

// TryCode counts a guess at a sign-in code and returns the code's hash to compare it
// with. Counting and checking that the code is still live (not expired, tries left) are
// one statement, so guesses sent at once can't each see the same count and all get in.
// live is false when there's no such code any more.
func (s *store) TryCode(challengeHash []byte, now int64, maxTries int) (codeHash []byte, live bool, err error) {
	err = s.db.QueryRow(`UPDATE admin_codes SET attempts = attempts + 1
		WHERE challenge_hash = ? AND expires_at >= ? AND attempts < ? RETURNING code_hash`,
		challengeHash, now, maxTries).Scan(&codeHash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	return codeHash, err == nil, err
}

// ClaimCode uses a code up. It reports whether this call was the one that did, so a
// code signs in once even when the right guess arrives twice at the same moment.
func (s *store) ClaimCode(challengeHash []byte) (bool, error) {
	res, err := s.db.Exec(`DELETE FROM admin_codes WHERE challenge_hash = ?`, challengeHash)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

func (s *store) DeleteCode(challengeHash []byte) error {
	_, err := s.db.Exec(`DELETE FROM admin_codes WHERE challenge_hash = ?`, challengeHash)
	return err
}

type adminEvent struct {
	ID     int64  `json:"id"`
	TS     int64  `json:"ts"`
	IP     string `json:"ip"`
	Event  string `json:"event"`
	Detail string `json:"detail"`
}

func (s *store) AddEvent(ip, event, detail string) {
	_, _ = s.db.Exec(`INSERT INTO admin_events (ts, ip, event, detail) VALUES (?, ?, ?, ?)`, nowMs(), ip, event, detail)
}

func (s *store) ListEvents(limit int) ([]adminEvent, error) {
	rows, err := s.db.Query(`SELECT id, ts, ip, event, detail FROM admin_events ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []adminEvent{}
	for rows.Next() {
		var e adminEvent
		if err := rows.Scan(&e.ID, &e.TS, &e.IP, &e.Event, &e.Detail); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// Prune drops log entries and admin events older than the retention, and
// expired sessions and codes.
func (s *store) Prune(now int64, retention time.Duration) error {
	cutoff := now - retention.Milliseconds()
	for _, q := range []struct {
		sql string
		arg int64
	}{
		{`DELETE FROM logs WHERE ts < ?`, cutoff},
		{`DELETE FROM admin_events WHERE ts < ?`, cutoff},
		{`DELETE FROM admin_sessions WHERE expires_at < ?`, now},
		{`DELETE FROM admin_codes WHERE expires_at < ?`, now},
	} {
		if _, err := s.db.Exec(q.sql, q.arg); err != nil {
			return err
		}
	}
	return nil
}
