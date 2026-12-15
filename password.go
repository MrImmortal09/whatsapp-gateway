package main

import (
	"bufio"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"
	"golang.org/x/term"
)

// The admin password. A password set on the admin page (or with `whatsapp-gateway
// password`) is kept, as a bcrypt hash, in gateway.db and wins over ADMIN_PASSWORD_HASH
// from the environment, which the service can't change.

const passwordSetting = "admin_password_hash"

const settingsSchema = `
CREATE TABLE IF NOT EXISTS settings (
	name        TEXT PRIMARY KEY,
	value       TEXT NOT NULL,
	updated_at  INTEGER NOT NULL
);
`

func (s *store) GetSetting(name string) (string, error) {
	var v string
	err := s.db.QueryRow(`SELECT value FROM settings WHERE name = ?`, name).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

func (s *store) SetSetting(name, value string) error {
	_, err := s.db.Exec(`INSERT INTO settings (name, value, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`, name, value, nowMs())
	return err
}

func (s *store) DeleteSetting(name string) (bool, error) {
	res, err := s.db.Exec(`DELETE FROM settings WHERE name = ?`, name)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// DeleteOtherSessions signs out every admin session but one (all of them, for a nil hash).
func (s *store) DeleteOtherSessions(keep []byte) (int64, error) {
	query, args := `DELETE FROM admin_sessions`, []any{}
	if keep != nil {
		query, args = query+` WHERE token_hash != ?`, append(args, keep)
	}
	res, err := s.db.Exec(query, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// passwordHash is the admin password's hash: the one set on the page or the command
// line, else ADMIN_PASSWORD_HASH. It's read each time, so a change needs no restart.
func (g *gateway) passwordHash() string {
	h, err := g.st.GetSetting(passwordSetting)
	if err != nil {
		log.Printf("reading the admin password: %v", err)
	}
	if h != "" {
		return h
	}
	return g.cfg.AdminPasswordHash
}

// checkNewPassword applies the rules for an admin password.
func checkNewPassword(pw string) error {
	if strings.TrimSpace(pw) != pw {
		return errors.New("the password can't start or end with a space")
	}
	if utf8.RuneCountInString(pw) < 12 || len(pw) > 72 { // bcrypt reads at most 72 bytes
		return errors.New("use a password of 12 to 72 characters")
	}
	return nil
}

func hashNewPassword(pw string) (string, error) {
	if err := checkNewPassword(pw); err != nil {
		return "", err
	}
	h, err := bcrypt.GenerateFromPassword([]byte(pw), 12)
	return string(h), err
}

// adminChangePassword is POST /admin/api/password: {"current": "…", "new": "…"}. It takes
// the current password (a session alone isn't enough), signs every other session out,
// and tells the admin's WhatsApp.
func (g *gateway) adminChangePassword(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	from := limitKey(ip)
	if g.adminFails.locked(from) {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "Too many failed attempts; try again in 15 minutes"})
		return
	}
	var req struct {
		Current string `json:"current"`
		New     string `json:"new"`
	}
	if err := decodeJSON(w, r, &req); err != nil || req.Current == "" || req.New == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Enter the current password and the new one"})
		return
	}
	current := g.passwordHash()
	right, busy := false, false
	if current != "" {
		right, busy = g.passwordMatches(r, current, req.Current)
	}
	if busy {
		busyAnswer(w)
		return
	}
	if !right {
		locked := g.adminFails.fail(from)
		g.st.AddEvent(ip, "password change refused", "wrong current password")
		if locked {
			g.st.AddEvent(ip, "address locked out", "5 failed attempts in 15 minutes")
		}
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "The current password is wrong"})
		return
	}
	if req.New == req.Current {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "The new password is the same as the current one"})
		return
	}
	hash, err := hashNewPassword(req.New)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": strings.ToUpper(err.Error()[:1]) + err.Error()[1:]})
		return
	}
	if err := g.st.SetSetting(passwordSetting, hash); err != nil {
		log.Printf("saving the admin password: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "Internal error"})
		return
	}
	var keep []byte
	if c, err := r.Cookie(g.cookieName()); err == nil {
		keep = hashKey(c.Value)
	}
	n, err := g.st.DeleteOtherSessions(keep)
	if err != nil {
		log.Printf("signing other sessions out: %v", err)
	}
	g.st.AddEvent(ip, "password changed", fmt.Sprintf("on the admin page; %d other sessions signed out", n))
	log.Printf("the admin password was changed on the admin page, from %s", ip)
	go g.notifyAdmin(fmt.Sprintf("The WhatsApp gateway's admin password was just changed on its admin page (from %s), "+
		"and every other browser was signed out.\n\nIf this wasn't you, set a new one on the server: sudo wa-gateway password", ip),
		"admin password changed", ip)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "signed_out": n})
}

// notifyAdmin sends the admin a WhatsApp message about their account, logged like the
// sign-in codes.
func (g *gateway) notifyAdmin(text, endpoint, ip string) {
	jid, err := normalizeRecipient(g.cfg.AdminPhone)
	if err != nil {
		return
	}
	start := time.Now()
	entry := &logEntry{TS: nowMs(), KeyID: "_admin", Kind: "send", Endpoint: endpoint, IP: ip,
		Recipient: jid.String(), Status: "sending", Length: utf8Len(text), Preview: maskPreview(text)}
	id, _ := g.st.InsertLog(entry)
	ctx, cancel := contextWithTimeout(20 * time.Second)
	defer cancel()
	msgID, err := g.wa.Send(ctx, jid, text)
	if err != nil {
		_ = g.st.FinishLog(id, "failed", 502, err.Error(), "", time.Since(start).Milliseconds())
		log.Printf("telling the admin (%s): %v", endpoint, err)
		return
	}
	_ = g.st.FinishLog(id, "sent", 200, "", msgID, time.Since(start).Milliseconds())
	g.recordSent(jid, msgID, text, endpoint)
}

// passwordCommand is `whatsapp-gateway password`: it sets the admin password (from the
// terminal, typed twice, or one line on stdin) and signs every session out; with
// --clear, it goes back to ADMIN_PASSWORD_HASH from the environment.
func passwordCommand(cfg config, args []string, in io.Reader, out io.Writer) error {
	clear := len(args) == 1 && args[0] == "--clear"
	if len(args) > 0 && !clear {
		return errors.New("usage: whatsapp-gateway password [--clear]")
	}
	st, err := openStore(filepath.Join(cfg.DataDir, "gateway.db"))
	if err != nil {
		return err
	}
	defer st.Close()
	if clear {
		removed, err := st.DeleteSetting(passwordSetting)
		if err != nil {
			return err
		}
		if !removed {
			fmt.Fprintln(out, "No password was set here: the admin password is already ADMIN_PASSWORD_HASH's.")
			return nil
		}
		st.AddEvent("command line", "password reset", "back to ADMIN_PASSWORD_HASH")
		fmt.Fprintln(out, "Done: the admin password is ADMIN_PASSWORD_HASH's again.")
		return nil
	}
	var pw string
	if f, ok := in.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		fmt.Fprint(out, "New admin password (12 to 72 characters): ")
		a, err := term.ReadPassword(int(f.Fd()))
		fmt.Fprintln(out)
		if err != nil {
			return err
		}
		fmt.Fprint(out, "Again: ")
		b, err := term.ReadPassword(int(f.Fd()))
		fmt.Fprintln(out)
		if err != nil {
			return err
		}
		if string(a) != string(b) {
			return errors.New("the two don't match")
		}
		pw = string(a)
	} else {
		line, err := bufio.NewReader(in).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		pw = strings.TrimRight(line, "\r\n")
	}
	hash, err := hashNewPassword(pw)
	if err != nil {
		return err
	}
	if err := st.SetSetting(passwordSetting, hash); err != nil {
		return err
	}
	n, err := st.DeleteOtherSessions(nil)
	if err != nil {
		return err
	}
	st.AddEvent("command line", "password changed", fmt.Sprintf("with `whatsapp-gateway password`; %d sessions signed out", n))
	fmt.Fprintf(out, "Done: the new password works now (no restart needed); %d sessions were signed out.\n", n)
	return nil
}
