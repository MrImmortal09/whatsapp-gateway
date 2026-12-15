package main

import (
	"crypto/subtle"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"
)

//go:embed web
var webFiles embed.FS

const (
	sessionTTL = 12 * time.Hour
	codeTTL    = 5 * time.Minute
	codeTries  = 5
	// Sign-in codes the gateway sends, whoever asks and from wherever: someone who has
	// the password but not the phone mustn't be able to flood the admin's WhatsApp, use
	// up the number's hourly messages, or keep drawing new codes to guess at.
	maxCodesQuarterHour = 5
	maxCodesDaily       = 30
)

func (g *gateway) cookieName() string {
	if g.cfg.CookieSecure {
		return "__Host-wag_admin" // Secure, Path=/ and no Domain, enforced by browsers
	}
	return "wag_admin"
}

func (g *gateway) adminRoutes(mux *http.ServeMux) {
	static, err := fs.Sub(webFiles, "web")
	if err != nil {
		panic(err)
	}
	mux.Handle("GET /admin/", http.StripPrefix("/admin/", http.FileServer(http.FS(static))))
	mux.HandleFunc("GET /admin", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/admin/", http.StatusMovedPermanently)
	})
	mux.HandleFunc("GET /admin/api/session", g.adminSession)
	mux.HandleFunc("POST /admin/api/login", g.sameOrigin(g.adminLogin))
	mux.HandleFunc("POST /admin/api/verify", g.sameOrigin(g.adminVerify))
	mux.HandleFunc("POST /admin/api/logout", g.requireAdmin(g.adminLogout))
	mux.HandleFunc("GET /admin/api/overview", g.requireAdmin(g.adminOverview))
	mux.HandleFunc("GET /admin/api/keys", g.requireAdmin(g.adminListKeys))
	mux.HandleFunc("POST /admin/api/keys", g.requireAdmin(g.adminCreateKey))
	mux.HandleFunc("PUT /admin/api/keys/{id}", g.requireAdmin(g.adminUpdateKey))
	mux.HandleFunc("DELETE /admin/api/keys/{id}", g.requireAdmin(g.adminDeleteKey))
	mux.HandleFunc("GET /admin/api/logs", g.requireAdmin(g.adminLogs))
	mux.HandleFunc("GET /admin/api/events", g.requireAdmin(g.adminEvents))
	mux.HandleFunc("POST /admin/api/send", g.requireAdmin(g.adminSend))
	mux.HandleFunc("POST /admin/api/password", g.requireAdmin(g.adminChangePassword))
	g.callRoutes(mux)
	g.chatAdminRoutes(mux)
}

// siteKeyID marks messages sent from the admin page in the log.
const siteKeyID = "_site"

// adminSend sends a message from the admin page. It goes through the same
// checks as the API, with the gateway's limits but no key's.
func (g *gateway) adminSend(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	ip := clientIP(r)
	var body struct {
		To   string `json:"to"`
		Text string `json:"text"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid JSON body"})
		return
	}
	if strings.TrimSpace(body.To) == "" || strings.TrimSpace(body.Text) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "A number and a message are required"})
		return
	}
	text := body.Text
	entry := &logEntry{TS: nowMs(), KeyID: siteKeyID, Kind: "send", Endpoint: "admin page", IP: ip,
		Length: utf8Len(text), Preview: maskPreview(text)}
	bad := func(code, msg string, status int) { g.reject(w, entry, start, apiError{status, code, msg}, false) }

	jid, err := normalizeRecipient(body.To)
	if err != nil {
		to := body.To
		if r := []rune(to); len(r) > 64 {
			to = string(r[:64])
		}
		entry.Recipient = to
		bad("bad_recipient", err.Error(), http.StatusBadRequest)
		return
	}
	entry.Recipient = jid.String()
	if !utf8.ValidString(text) {
		bad("bad_request", "The text isn't valid UTF-8", http.StatusBadRequest)
		return
	}
	if entry.Length > g.cfg.MaxTextLength {
		bad("text_too_long", fmt.Sprintf("The text is longer than %d characters", g.cfg.MaxTextLength), http.StatusBadRequest)
		return
	}

	g.sendMu.Lock()
	if e := g.checkLimits(nil, entry.Recipient); e != nil {
		g.sendMu.Unlock()
		g.reject(w, entry, start, *e, false)
		return
	}
	entry.Status = "sending"
	id, err := g.st.InsertLog(entry)
	g.sendMu.Unlock()
	if err != nil {
		log.Printf("writing the log: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "Internal error"})
		return
	}

	ctx, cancel := contextWithTimeout(30 * time.Second)
	defer cancel()
	msgID, err := g.wa.Send(ctx, jid, text)
	dur := time.Since(start).Milliseconds()
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, errNotReady) {
			status = http.StatusServiceUnavailable
		}
		_ = g.st.FinishLog(id, "failed", status, err.Error(), "", dur)
		g.st.AddEvent(ip, "message from the admin page failed", entry.Recipient+": "+err.Error())
		writeJSON(w, status, map[string]string{"error": "Send failed: " + err.Error()})
		return
	}
	_ = g.st.FinishLog(id, "sent", http.StatusOK, "", msgID, dur)
	g.recordSent(jid, msgID, text, "admin page")
	g.st.AddEvent(ip, "message sent from the admin page", fmt.Sprintf("to %s, %d characters", entry.Recipient, entry.Length))
	log.Printf("sent from the admin page to …%s, %d characters, %d ms", last4(jid.User), entry.Length, dur)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id, "message_id": msgID, "to": entry.Recipient})
}

// sameOrigin refuses state-changing requests that don't come from the admin
// page itself: they must carry a custom header (which a cross-site form can't
// send, and a cross-site fetch can't without a CORS preflight that is never
// granted) and, when the browser says, our own origin.
func (g *gateway) sameOrigin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Header.Get("X-Requested-With") != "wag-admin" {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "Refused: not from the admin page"})
			return
		}
		if o := r.Header.Get("Origin"); o != "" && !g.originAllowed(o) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "Refused: wrong origin"})
			return
		}
		if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "Refused: cross-site request"})
			return
		}
		next(w, r)
	}
}

func (g *gateway) originAllowed(o string) bool {
	if o == g.cfg.PublicOrigin {
		return true
	}
	for _, a := range g.cfg.AllowedOrigins {
		if o == a {
			return true
		}
	}
	return false
}

func (g *gateway) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	inner := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !g.adminAuthed(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "Sign in first"})
			return
		}
		next(w, r)
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			inner(w, r)
			return
		}
		g.sameOrigin(inner)(w, r)
	}
}

func (g *gateway) adminAuthed(r *http.Request) bool {
	c, err := r.Cookie(g.cookieName())
	if err != nil || c.Value == "" {
		return false
	}
	return g.st.SessionValid(hashKey(c.Value), nowMs())
}

func (g *gateway) adminSession(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]bool{
		"authenticated": g.adminAuthed(r),
		"configured":    g.passwordHash() != "",
	})
}

// passwordMatches checks a password against the admin's hash, two at a time at most:
// bcrypt takes a good part of a second of a CPU on purpose, and anyone can ask. busy is
// true when no turn came up within a few seconds.
func (g *gateway) passwordMatches(r *http.Request, hash, password string) (ok, busy bool) {
	if len(password) > 72 { // more than bcrypt reads: never a password set here
		return false, false
	}
	t := time.NewTimer(3 * time.Second)
	defer t.Stop()
	select {
	case g.pwChecks <- struct{}{}:
	case <-t.C:
		return false, true
	case <-r.Context().Done():
		return false, true
	}
	defer func() { <-g.pwChecks }()
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil, false
}

func busyAnswer(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "5")
	writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "The server is busy checking other sign-ins; try again in a moment"})
}

// failEvent records a failed sign-in in the admin activity, while there's room: anyone
// can fail to sign in, from any number of addresses, and each mustn't cost a row for good.
func (g *gateway) failEvent(ip, event, detail string) {
	ok, dropped := g.failEvents.take()
	if dropped > 0 {
		g.st.AddEvent("gateway", "failed sign-ins not recorded", fmt.Sprintf("%d more than the activity takes in a minute", dropped))
	}
	if ok {
		g.st.AddEvent(ip, event, detail)
	}
}

// takeCode uses one of the sign-in codes the gateway may send, or says how long until
// there is one.
func (g *gateway) takeCode() (ok bool, wait time.Duration) {
	g.codeMu.Lock()
	defer g.codeMu.Unlock()
	if w := g.codesDaily.wait(); w > 0 {
		return false, w
	}
	if w := g.codes.wait(); w > 0 {
		return false, w
	}
	g.codes.take()
	g.codesDaily.take()
	return true, 0
}

func (g *gateway) adminLogin(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	from := limitKey(ip)
	hash := g.passwordHash()
	if hash == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Admin sign-in isn't set up on the server: run whatsapp-gateway password there"})
		return
	}
	if g.adminFails.locked(from) {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "Too many failed attempts; try again in 15 minutes"})
		return
	}
	var req struct {
		Password string `json:"password"`
	}
	if err := decodeJSON(w, r, &req); err != nil || req.Password == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Enter the password"})
		return
	}
	right, busy := g.passwordMatches(r, hash, req.Password)
	if busy {
		busyAnswer(w)
		return
	}
	if !right {
		locked := g.adminFails.fail(from)
		g.failEvent(ip, "sign-in failed", "wrong password")
		if locked {
			g.st.AddEvent(ip, "address locked out", "5 failed sign-ins in 15 minutes")
		}
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "Wrong password"})
		return
	}

	// The password is right: send a one-time code to the admin's WhatsApp, unless too
	// many were sent lately.
	if ok, wait := g.takeCode(); !ok {
		mins := int(wait.Minutes()) + 1
		g.failEvent(ip, "sign-in refused", fmt.Sprintf("too many sign-in codes were sent lately; the next in %d minutes", mins))
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": fmt.Sprintf(
			"Too many sign-in codes were sent lately; try again in %d minutes. If that wasn't you, change the admin password on the server: sudo wa-gateway password", mins)})
		return
	}
	code, challenge := randomDigits(6), randomToken()
	if err := g.st.CreateCode(hashKey(challenge), hashKey(challenge+":"+code), nowMs()+codeTTL.Milliseconds(), ip); err != nil {
		log.Printf("saving a sign-in code: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "Internal error"})
		return
	}
	via, hint := g.deliverCode(code, ip)
	g.st.AddEvent(ip, "password accepted", "code sent by "+via)
	writeJSON(w, http.StatusOK, map[string]string{"challenge": challenge, "sent_via": via, "phone_hint": hint})
}

// deliverCode sends the code by WhatsApp, or, when that can't work, writes it
// to a file only root and the service can read.
func (g *gateway) deliverCode(code, ip string) (via, hint string) {
	text := fmt.Sprintf("WhatsApp gateway admin sign-in code: %s\n\nIt expires in 5 minutes. If this wasn't you, change the admin password.", code)
	jid, err := normalizeRecipient(g.cfg.AdminPhone)
	if err == nil {
		hint = "…" + last4(jid.User)
		start := time.Now()
		entry := &logEntry{TS: nowMs(), KeyID: "_admin", Kind: "send", Endpoint: "admin sign-in code", IP: ip,
			Recipient: jid.String(), Status: "sending", Length: utf8Len(text), Preview: maskPreview(text)}
		id, _ := g.st.InsertLog(entry)
		ctx, cancel := contextWithTimeout(20 * time.Second)
		msgID, sendErr := g.wa.Send(ctx, jid, text)
		cancel()
		if sendErr == nil {
			_ = g.st.FinishLog(id, "sent", 200, "", msgID, time.Since(start).Milliseconds())
			g.recordSent(jid, msgID, text, "admin sign-in code")
			return "whatsapp", hint
		}
		_ = g.st.FinishLog(id, "failed", 502, sendErr.Error(), "", time.Since(start).Milliseconds())
		log.Printf("sending the admin code by WhatsApp failed: %v", sendErr)
	} else {
		log.Printf("ADMIN_PHONE isn't usable (%v), so the admin code goes to the file", err)
	}
	path := filepath.Join(g.cfg.DataDir, "admin-code.log")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err == nil {
		fmt.Fprintf(f, "%s  %s  (asked from %s; expires in 5 minutes)\n", time.Now().UTC().Format(time.RFC3339), code, ip)
		f.Close()
	} else {
		log.Printf("writing %s: %v", path, err)
	}
	return "file", hint
}

func (g *gateway) adminVerify(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	from := limitKey(ip)
	if g.adminFails.locked(from) {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "Too many failed attempts; try again in 15 minutes"})
		return
	}
	var req struct {
		Challenge string `json:"challenge"`
		Code      string `json:"code"`
	}
	if err := decodeJSON(w, r, &req); err != nil || req.Challenge == "" || req.Code == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Enter the code"})
		return
	}
	ch := hashKey(req.Challenge)
	// The guess is counted before it's compared, in one statement: see TryCode.
	codeHash, live, err := g.st.TryCode(ch, nowMs(), codeTries)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "Internal error"})
		return
	}
	if !live {
		_ = g.st.DeleteCode(ch)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "That code has expired. Sign in again."})
		return
	}
	given := hashKey(req.Challenge + ":" + strings.TrimSpace(req.Code))
	if subtle.ConstantTimeCompare(given, codeHash) != 1 {
		g.adminFails.fail(from)
		g.failEvent(ip, "sign-in failed", "wrong code")
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "Wrong code"})
		return
	}
	if claimed, err := g.st.ClaimCode(ch); err != nil || !claimed {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "That code has expired. Sign in again."})
		return
	}
	g.adminFails.reset(from)
	token := randomToken()
	now := nowMs()
	ua := r.UserAgent()
	if len(ua) > 200 {
		ua = ua[:200]
	}
	if err := g.st.CreateSession(hashKey(token), now, now+sessionTTL.Milliseconds(), ip, ua); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "Internal error"})
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: g.cookieName(), Value: token, Path: "/", MaxAge: int(sessionTTL.Seconds()),
		HttpOnly: true, Secure: g.cfg.CookieSecure, SameSite: http.SameSiteStrictMode,
	})
	g.st.AddEvent(ip, "signed in", ua)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (g *gateway) adminLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(g.cookieName()); err == nil {
		_ = g.st.DeleteSession(hashKey(c.Value))
	}
	http.SetCookie(w, &http.Cookie{Name: g.cookieName(), Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: g.cfg.CookieSecure, SameSite: http.SameSiteStrictMode})
	g.st.AddEvent(clientIP(r), "signed out", "")
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (g *gateway) adminOverview(w http.ResponseWriter, _ *http.Request) {
	totals, err := g.st.Totals(nowMs()-24*3600*1000, false)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	callTotals, err := g.st.Totals(nowMs()-24*3600*1000, true)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	adminHint := ""
	if jid, err := normalizeRecipient(g.cfg.AdminPhone); err == nil {
		adminHint = "…" + last4(jid.User)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"version":    version,
		"started_at": g.started,
		"whatsapp":   g.wa.State(),
		"totals_24h": totals,
		"calls_24h":  callTotals,
		"limits": map[string]int{
			"global_hourly":                     g.cfg.GlobalHourlyLimit,
			"global_per_recipient_hourly":       g.cfg.GlobalPerRecipientHourly,
			"max_text_length":                   g.cfg.MaxTextLength,
			"global_calls_hourly":               g.cfg.GlobalCallsHourly,
			"global_calls_per_recipient_hourly": g.cfg.GlobalCallsPerRecipient,
			"max_call_text_length":              maxCallText,
		},
		"retention_days": g.cfg.RetentionDays,
		"admin_phone":    adminHint,
		"public_origin":  g.cfg.PublicOrigin,
		"chats":          map[string]int64{"retention_days": int64(g.cfg.ChatRetentionDays), "since": g.st.ChatsSince()},
	})
}

func (g *gateway) adminListKeys(w http.ResponseWriter, r *http.Request) {
	keys, err := g.st.ListKeys(r.URL.Query().Get("deleted") == "1")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": keys})
}

type keyInput struct {
	Name                    string   `json:"name"`
	AllowedIPs              []string `json:"allowed_ips"`
	AllowedRecipients       []string `json:"allowed_recipients"`
	HourlyLimit             int      `json:"hourly_limit"`
	PerRecipientHourlyLimit int      `json:"per_recipient_hourly_limit"`
	Note                    string   `json:"note"`
	Enabled                 *bool    `json:"enabled"`
	CallsEnabled            *bool    `json:"calls_enabled"`      // off unless given; left alone by an edit without it
	CallsHourlyLimit        int      `json:"calls_hourly_limit"` // default 5; left alone by an edit without it
	ChatsEnabled            *bool    `json:"chats_enabled"`      // off unless given; left alone by an edit without it
}

func (in keyInput) validate() (*apiKey, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" || utf8Len(name) > 60 {
		return nil, errors.New("give the key a name of up to 60 characters")
	}
	ips, err := normalizeAddrs(in.AllowedIPs)
	if err != nil {
		return nil, err
	}
	recips, err := normalizeRecipients(in.AllowedRecipients)
	if err != nil {
		return nil, err
	}
	if in.HourlyLimit == 0 {
		in.HourlyLimit = 60
	}
	if in.PerRecipientHourlyLimit == 0 {
		in.PerRecipientHourlyLimit = 10
	}
	if in.HourlyLimit < 1 || in.HourlyLimit > 5000 {
		return nil, errors.New("messages an hour must be 1 to 5000")
	}
	if in.PerRecipientHourlyLimit < 1 || in.PerRecipientHourlyLimit > 1000 {
		return nil, errors.New("messages an hour to one recipient must be 1 to 1000")
	}
	if in.CallsHourlyLimit == 0 {
		in.CallsHourlyLimit = 5
	}
	if in.CallsHourlyLimit < 1 || in.CallsHourlyLimit > 100 {
		return nil, errors.New("calls an hour must be 1 to 100")
	}
	note := strings.TrimSpace(in.Note)
	if utf8Len(note) > 200 {
		return nil, errors.New("the note can be up to 200 characters")
	}
	k := &apiKey{ID: newKeyID(), Name: name, CreatedAt: nowMs(), Enabled: true, AllowedIPs: ips,
		AllowedRecipients: recips, HourlyLimit: in.HourlyLimit, PerRecipientHourlyLimit: in.PerRecipientHourlyLimit, Note: note,
		CallsEnabled: in.CallsEnabled != nil && *in.CallsEnabled, CallsHourlyLimit: in.CallsHourlyLimit,
		ChatsEnabled: in.ChatsEnabled != nil && *in.ChatsEnabled}
	if in.Enabled != nil {
		k.Enabled = *in.Enabled
	}
	return k, nil
}

func (g *gateway) adminCreateKey(w http.ResponseWriter, r *http.Request) {
	var in keyInput
	if err := decodeJSON(w, r, &in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid JSON"})
		return
	}
	k, err := in.validate()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	secret := newAPIKey()
	k.hash, k.Hint, k.CreatedBy = hashKey(secret), keyHint(secret), "admin page"
	if err := g.st.CreateKey(k); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	calls := "calls off"
	if k.CallsEnabled {
		calls = fmt.Sprintf("calls on (%d an hour)", k.CallsHourlyLimit)
	}
	g.st.AddEvent(clientIP(r), "key created", fmt.Sprintf("%s (%s), %s, %s", k.Name, k.ID, calls, chatsWord(k.ChatsEnabled)))
	writeJSON(w, http.StatusCreated, map[string]any{"key": secret, "item": k})
}

func (g *gateway) adminUpdateKey(w http.ResponseWriter, r *http.Request) {
	existing, err := g.st.KeyByID(r.PathValue("id"))
	if errors.Is(err, errNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "No such key"})
		return
	} else if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	var in keyInput
	if err := decodeJSON(w, r, &in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid JSON"})
		return
	}
	k, err := in.validate()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	existing.Name, existing.Enabled, existing.AllowedIPs, existing.AllowedRecipients = k.Name, k.Enabled, k.AllowedIPs, k.AllowedRecipients
	existing.HourlyLimit, existing.PerRecipientHourlyLimit, existing.Note = k.HourlyLimit, k.PerRecipientHourlyLimit, k.Note
	if in.CallsEnabled != nil {
		existing.CallsEnabled = *in.CallsEnabled
	}
	if in.CallsHourlyLimit != 0 {
		existing.CallsHourlyLimit = k.CallsHourlyLimit
	}
	if in.ChatsEnabled != nil {
		existing.ChatsEnabled = *in.ChatsEnabled
	}
	if err := g.st.UpdateKey(existing); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	state := "enabled"
	if !existing.Enabled {
		state = "disabled"
	}
	calls := "calls off"
	if existing.CallsEnabled {
		calls = fmt.Sprintf("calls on (%d an hour)", existing.CallsHourlyLimit)
	}
	g.st.AddEvent(clientIP(r), "key changed", fmt.Sprintf("%s (%s), %s, %s, %s", existing.Name, existing.ID, state, calls,
		chatsWord(existing.ChatsEnabled)))
	writeJSON(w, http.StatusOK, map[string]any{"item": existing})
}

func chatsWord(on bool) string {
	if on {
		return "may read chats"
	}
	return "chats off"
}

func (g *gateway) adminDeleteKey(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	k, err := g.st.KeyByID(id)
	if errors.Is(err, errNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "No such key"})
		return
	} else if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if err := g.st.DeleteKey(id, nowMs()); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	g.st.AddEvent(clientIP(r), "key deleted", fmt.Sprintf("%s (%s)", k.Name, k.ID))
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (g *gateway) adminLogs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	before, _ := strconv.ParseInt(q.Get("before"), 10, 64)
	limit, _ := strconv.Atoi(q.Get("limit"))
	items, err := g.st.QueryLogs(logFilter{KeyID: q.Get("key"), Status: q.Get("status"), Kind: q.Get("kind"),
		Query: q.Get("q"), Before: before, Limit: limit})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (g *gateway) adminEvents(w http.ResponseWriter, _ *http.Request) {
	items, err := g.st.ListEvents(300)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}
