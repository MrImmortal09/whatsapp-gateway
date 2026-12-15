package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

type gateway struct {
	cfg         config
	st          *store
	wa          Sender
	started     int64
	keyFails    *lockout // wrong API keys, per address (limitKey)
	adminFails  *lockout // wrong admin passwords and codes, per address (limitKey)
	anonLogs    *budget  // log rows for requests with no key or an unknown one, from any address
	failEvents  *budget  // admin-activity rows for failed sign-ins, from any address
	codes       *budget  // admin sign-in codes sent in a quarter of an hour
	codesDaily  *budget  // and in a day
	codeMu      sync.Mutex
	pwChecks    chan struct{} // password checks running at once (bcrypt is slow on purpose)
	sendMu      sync.Mutex
	calls       *callsClient // whatsapp-calls
	callMu      sync.Mutex
	liveCalls   sync.Map // call ID → log ID, for the live calls the admin page started
	readsLogged sync.Map // key, endpoint and chat → when such a read was last logged
}

func newGateway(cfg config, st *store, wa Sender) *gateway {
	return &gateway{
		cfg: cfg, st: st, wa: wa, started: nowMs(), calls: newCallsClient(cfg.CallsSocket),
		keyFails:   newLockout(20, 15*time.Minute, 15*time.Minute),
		adminFails: newLockout(5, 15*time.Minute, 15*time.Minute),
		anonLogs:   newBudget(120, time.Minute),
		failEvents: newBudget(60, time.Minute),
		codes:      newBudget(maxCodesQuarterHour, 15*time.Minute),
		codesDaily: newBudget(maxCodesDaily, 24*time.Hour),
		pwChecks:   make(chan struct{}, 2),
	}
}

func (g *gateway) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", g.health)
	// The original server's API, which existing apps use.
	mux.HandleFunc("/api/sendText", func(w http.ResponseWriter, r *http.Request) { g.handleSend(w, r, true) })
	mux.HandleFunc("/api/isConnected", func(w http.ResponseWriter, r *http.Request) { g.handleStatus(w, r, true) })
	// The API for new apps.
	mux.HandleFunc("POST /v1/messages", func(w http.ResponseWriter, r *http.Request) { g.handleSend(w, r, false) })
	mux.HandleFunc("GET /v1/status", func(w http.ResponseWriter, r *http.Request) { g.handleStatus(w, r, false) })
	mux.HandleFunc("POST /v1/calls", g.handleCall)
	mux.HandleFunc("GET /v1/calls/{id}", g.handleCallStatus)
	mux.HandleFunc("GET /v1/chats", g.handleChats)
	mux.HandleFunc("GET /v1/chats/{chat}/messages", g.handleChatMessages)
	mux.HandleFunc("GET /v1/groups", g.handleGroups)
	mux.HandleFunc("GET /v1/groups/{group}", g.handleGroup)
	g.adminRoutes(mux)
	g.docsRoutes(mux)
	// The admin page's call audio is a WebSocket to its own address.
	connect := []string{"'self'"}
	seen := map[string]bool{}
	for _, o := range append([]string{g.cfg.PublicOrigin}, g.cfg.AllowedOrigins...) {
		if o == "" || seen[o] {
			continue
		}
		seen[o] = true
		if strings.HasPrefix(o, "https://") {
			connect = append(connect, "wss://"+strings.TrimPrefix(o, "https://"))
		} else if strings.HasPrefix(o, "http://") {
			connect = append(connect, "ws://"+strings.TrimPrefix(o, "http://"))
		}
	}
	return securityHeaders(mux, strings.Join(connect, " "))
}

func (g *gateway) health(w http.ResponseWriter, _ *http.Request) {
	state := "disconnected"
	if g.wa.State().LoggedIn {
		state = "connected"
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "whatsapp": state})
}

type apiError struct {
	status int
	code   string
	msg    string
}

func (g *gateway) writeError(w http.ResponseWriter, e apiError, legacy bool) {
	if legacy {
		writeJSON(w, e.status, map[string]string{"error": e.msg})
		return
	}
	writeJSON(w, e.status, map[string]any{"ok": false, "error": e.msg, "code": e.code})
}

// reject logs a refused or failed request and answers it. A request with no key or an
// unknown one is logged only while there's room (anonLogs): anyone can send those, from
// any number of addresses, and each mustn't cost a row for good.
func (g *gateway) reject(w http.ResponseWriter, entry *logEntry, start time.Time, e apiError, legacy bool) {
	entry.Status = "rejected"
	if e.status >= 500 {
		entry.Status = "failed"
	}
	entry.HTTPStatus, entry.Error = e.status, e.msg
	entry.DurationMs = time.Since(start).Milliseconds()
	if entry.KeyID == "" {
		ok, dropped := g.anonLogs.take()
		if dropped > 0 {
			g.st.AddEvent("gateway", "requests without a valid key not logged", fmt.Sprintf("%d more than the log takes in a minute", dropped))
		}
		if !ok {
			g.writeError(w, e, legacy)
			return
		}
	}
	if _, err := g.st.InsertLog(entry); err != nil {
		log.Printf("writing the log: %v", err)
	}
	g.writeError(w, e, legacy)
}

func presentedKey(r *http.Request) string {
	if h := r.Header.Get("Authorization"); len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	if k := r.Header.Get("X-API-Key"); k != "" {
		return strings.TrimSpace(k)
	}
	return strings.TrimSpace(r.Header.Get("key")) // the original API's header
}

// authenticate finds the request's key. When it returns false it has already
// answered the request.
//
// An address that sent too many wrong keys is locked out, but only for wrong keys: a
// request with a good key still goes through. Apps often share an address (one machine,
// one NAT, this server itself), and one of them retrying a stale key mustn't stop the rest.
func (g *gateway) authenticate(w http.ResponseWriter, r *http.Request, entry *logEntry, start time.Time, legacy bool) (*apiKey, bool) {
	ip := entry.IP
	from := limitKey(ip)
	secret := presentedKey(r)
	var key *apiKey
	if secret != "" {
		k, err := g.st.KeyByHash(hashKey(secret))
		if err != nil {
			log.Printf("looking up a key: %v", err)
			g.reject(w, entry, start, apiError{http.StatusInternalServerError, "internal", "Internal error"}, legacy)
			return nil, false
		}
		key = k
	}
	if key == nil {
		if g.keyFails.locked(from) {
			// Not logged: a locked-out address could otherwise fill the log.
			g.writeError(w, apiError{http.StatusTooManyRequests, "locked_out",
				"Too many requests with a wrong key from this address; try again in 15 minutes"}, legacy)
			return nil, false
		}
		msg := "Unauthorized: no API key"
		if secret != "" {
			msg = "Unauthorized: unknown API key"
		}
		if g.keyFails.fail(from) {
			log.Printf("locked out %s for 15 minutes after repeated wrong keys", from)
			g.st.AddEvent(ip, "address locked out", "20 requests with a wrong API key in 15 minutes")
		}
		g.reject(w, entry, start, apiError{http.StatusUnauthorized, "unauthorized", msg}, legacy)
		return nil, false
	}
	entry.KeyID = key.ID
	g.st.TouchKey(key.ID, entry.TS)
	if !key.Enabled {
		g.reject(w, entry, start, apiError{http.StatusForbidden, "key_disabled", "This API key is disabled"}, legacy)
		return nil, false
	}
	if !ipAllowed(key.AllowedIPs, ip) {
		g.reject(w, entry, start, apiError{http.StatusForbidden, "address_not_allowed",
			fmt.Sprintf("This API key can't be used from %s", ip)}, legacy)
		return nil, false
	}
	return key, true
}

func (g *gateway) handleSend(w http.ResponseWriter, r *http.Request, legacy bool) {
	start := time.Now()
	entry := &logEntry{TS: nowMs(), Kind: "send", Endpoint: r.URL.Path, IP: clientIP(r)}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		g.writeError(w, apiError{http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed"}, legacy)
		return
	}
	key, ok := g.authenticate(w, r, entry, start, legacy)
	if !ok {
		return
	}
	bad := func(code, msg string, status int) { g.reject(w, entry, start, apiError{status, code, msg}, legacy) }

	var to, text string
	if legacy {
		var body struct {
			ChatID string `json:"chatId"`
			Text   string `json:"text"`
		}
		if err := decodeJSON(w, r, &body); err != nil {
			bad("bad_request", "Invalid JSON body", http.StatusBadRequest)
			return
		}
		if body.ChatID == "" || body.Text == "" {
			bad("bad_request", "chatId and text are required", http.StatusBadRequest)
			return
		}
		to, text = body.ChatID, body.Text
	} else {
		var body struct {
			To   string `json:"to"`
			Text string `json:"text"`
		}
		if err := decodeJSON(w, r, &body); err != nil {
			bad("bad_request", "The body must be JSON: {\"to\": \"919876543210\", \"text\": \"…\"}", http.StatusBadRequest)
			return
		}
		if body.To == "" || strings.TrimSpace(body.Text) == "" {
			bad("bad_request", "to and text are required", http.StatusBadRequest)
			return
		}
		to, text = body.To, body.Text
	}
	entry.Length = utf8.RuneCountInString(text)
	entry.Preview = maskPreview(text)

	jid, err := normalizeRecipient(to)
	if err != nil {
		if r := []rune(to); len(r) > 64 {
			to = string(r[:64])
		}
		entry.Recipient = to
		bad("bad_recipient", err.Error(), http.StatusBadRequest)
		return
	}
	entry.Recipient = jid.String()
	if len(key.AllowedRecipients) > 0 && !contains(key.AllowedRecipients, entry.Recipient) {
		bad("recipient_not_allowed", "This API key can't message "+entry.Recipient, http.StatusForbidden)
		return
	}
	if !utf8.ValidString(text) {
		bad("bad_request", "The text isn't valid UTF-8", http.StatusBadRequest)
		return
	}
	if entry.Length > g.cfg.MaxTextLength {
		bad("text_too_long", fmt.Sprintf("The text is longer than %d characters", g.cfg.MaxTextLength), http.StatusBadRequest)
		return
	}

	// Check the limits and reserve a place in one step, so two requests at
	// once can't both take the last place.
	g.sendMu.Lock()
	if e := g.checkLimits(key, entry.Recipient); e != nil {
		g.sendMu.Unlock()
		g.reject(w, entry, start, *e, legacy)
		return
	}
	entry.Status = "sending"
	id, err := g.st.InsertLog(entry)
	g.sendMu.Unlock()
	if err != nil {
		log.Printf("writing the log: %v", err)
		g.writeError(w, apiError{http.StatusInternalServerError, "internal", "Internal error"}, legacy)
		return
	}

	// Not tied to the request: a caller that gives up shouldn't cut a send short.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	msgID, err := g.wa.Send(ctx, jid, text)
	dur := time.Since(start).Milliseconds()
	if err != nil {
		status, code := http.StatusBadGateway, "send_failed"
		if errors.Is(err, errNotReady) {
			status, code = http.StatusServiceUnavailable, "whatsapp_unavailable"
		}
		if legacy {
			status = http.StatusInternalServerError // what the original server answered
		}
		_ = g.st.FinishLog(id, "failed", status, err.Error(), "", dur)
		log.Printf("send failed: key %q to …%s: %v", key.Name, last4(jid.User), err)
		g.writeError(w, apiError{status, code, "Send failed: " + err.Error()}, legacy)
		return
	}
	_ = g.st.FinishLog(id, "sent", http.StatusOK, "", msgID, dur)
	g.recordSent(jid, msgID, text, "key "+key.Name)
	log.Printf("sent: key %q to …%s, %d characters, %d ms", key.Name, last4(jid.User), entry.Length, dur)
	if legacy {
		writeJSON(w, http.StatusOK, map[string]string{"success": "true", "messageId": msgID})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id, "message_id": msgID, "to": entry.Recipient})
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// checkLimits checks the key's limits (none when key is nil, as for the admin
// page) and the gateway's.
func (g *gateway) checkLimits(key *apiKey, recipient string) *apiError {
	hourAgo := nowMs() - 3600*1000
	type check struct {
		keyID, recipient string
		limit            int
		msg              string
	}
	var checks []check
	if key != nil {
		checks = append(checks,
			check{key.ID, "", key.HourlyLimit, "This API key's limit of %d messages an hour is used up"},
			check{key.ID, recipient, key.PerRecipientHourlyLimit, "This API key's limit of %d messages an hour to one recipient is used up"})
	}
	checks = append(checks,
		check{"", "", g.cfg.GlobalHourlyLimit, "The gateway's limit of %d messages an hour is used up"},
		check{"", recipient, g.cfg.GlobalPerRecipientHourly, "The gateway's limit of %d messages an hour to one recipient is used up"})
	for _, c := range checks {
		if c.limit <= 0 {
			continue
		}
		n, err := g.st.CountSends(hourAgo, c.keyID, c.recipient)
		if err != nil {
			log.Printf("counting sends: %v", err)
			return &apiError{http.StatusInternalServerError, "internal", "Internal error"}
		}
		if n >= c.limit {
			return &apiError{http.StatusTooManyRequests, "rate_limited", fmt.Sprintf(c.msg, c.limit)}
		}
	}
	return nil
}

// handleStatus answers whether WhatsApp is connected. Successful calls aren't
// logged (apps may poll it), but they do count as the key's last use.
func (g *gateway) handleStatus(w http.ResponseWriter, r *http.Request, legacy bool) {
	start := time.Now()
	entry := &logEntry{TS: nowMs(), Kind: "status", Endpoint: r.URL.Path, IP: clientIP(r)}
	if _, ok := g.authenticate(w, r, entry, start, legacy); !ok {
		return
	}
	s := g.wa.State()
	if legacy {
		writeJSON(w, http.StatusOK, map[string]bool{"connected": s.LoggedIn})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "connected": s.LoggedIn})
}

func (g *gateway) housekeeping(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		if err := g.st.Prune(nowMs(), time.Duration(g.cfg.RetentionDays)*24*time.Hour); err != nil {
			log.Printf("pruning old entries: %v", err)
		}
		if g.cfg.ChatRetentionDays > 0 {
			if err := g.st.PruneChats(nowMs(), time.Duration(g.cfg.ChatRetentionDays)*24*time.Hour); err != nil {
				log.Printf("pruning old chat messages: %v", err)
			}
		}
		g.readsLogged.Range(func(k, v any) bool {
			if time.Since(v.(time.Time)) > readLogEvery {
				g.readsLogged.Delete(k)
			}
			return true
		})
		g.keyFails.prune()
		g.adminFails.prune()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
