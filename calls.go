package main

// Calls: the gateway checks keys, the per-key calling switch, recipients and
// limits, and logs every call; whatsapp-calls (calls/server.mjs), a second
// linked device on the same number, places them. The two talk over
// whatsapp-calls' Unix socket.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.mau.fi/whatsmeow/types"
)

const maxCallText = 500

var callIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

// callsClient talks to whatsapp-calls.
type callsClient struct {
	base      *url.URL
	transport http.RoundTripper
	client    *http.Client
}

func newCallsClient(socket string) *callsClient {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		},
		MaxIdleConns:    8,
		IdleConnTimeout: time.Minute,
	}
	return newCallsClientAt("http://whatsapp-calls", tr)
}

func newCallsClientAt(base string, tr http.RoundTripper) *callsClient {
	u, err := url.Parse(base)
	if err != nil {
		panic(err)
	}
	return &callsClient{base: u, transport: tr, client: &http.Client{Transport: tr}}
}

// callSummary is whatsapp-calls' view of a call.
type callSummary struct {
	ID         string `json:"id"`
	To         string `json:"to"`
	Mode       string `json:"mode"`
	Status     string `json:"status"`
	Rang       bool   `json:"rang"`
	CreatedAt  int64  `json:"createdAt"`
	AnsweredAt int64  `json:"answeredAt"`
	EndedAt    int64  `json:"endedAt"`
	TalkMs     int64  `json:"talkMs"`
	Outcome    string `json:"outcome"` // answered, no_answer, declined, cancelled, failed
	Reason     string `json:"reason"`
}

type callsError struct {
	status int
	Code   string `json:"code"`
	Msg    string `json:"error"`
}

func (e *callsError) Error() string { return e.Msg }

// do sends a request to whatsapp-calls and decodes its JSON answer into out.
// A refusal comes back as a *callsError with whatsapp-calls' status.
func (c *callsClient) do(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.base.String(), "/")+path, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.client.Do(req)
	if err != nil {
		return &callsError{status: http.StatusServiceUnavailable, Code: "calls_unavailable", Msg: "The calls service isn't running"}
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return err
	}
	if res.StatusCode >= 300 {
		e := &callsError{status: res.StatusCode}
		if json.Unmarshal(data, e) != nil || e.Msg == "" {
			e.Msg = fmt.Sprintf("The calls service answered %d", res.StatusCode)
		}
		return e
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
}

func asAPIError(err error) apiError {
	var ce *callsError
	if errors.As(err, &ce) {
		status := ce.status
		if status < 400 || status == http.StatusInternalServerError {
			status = http.StatusBadGateway
		}
		code := ce.Code
		if code == "" {
			code = "call_failed"
		}
		return apiError{status, code, ce.Msg}
	}
	return apiError{http.StatusBadGateway, "call_failed", err.Error()}
}

// ---- routes ----

func (g *gateway) callRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /admin/api/calls/device", g.requireAdmin(g.adminCallsDevice))
	mux.HandleFunc("POST /admin/api/calls/device/link", g.requireAdmin(g.adminCallsLink))
	mux.HandleFunc("POST /admin/api/calls/device/link-code", g.requireAdmin(g.adminCallsLinkCode))
	mux.HandleFunc("POST /admin/api/calls/device/unlink", g.requireAdmin(g.adminCallsUnlink))
	mux.HandleFunc("POST /admin/api/calls", g.requireAdmin(g.adminPlaceCall))
	mux.HandleFunc("POST /admin/api/calls/{id}/hangup", g.requireAdmin(g.adminHangup))
	mux.HandleFunc("GET /admin/api/calls/{id}/audio", g.adminCallAudio)

	// The voice that reads messages out (ElevenLabs or espeak-ng), set on the Calls tab.
	mux.HandleFunc("GET /admin/api/calls/voice", g.requireAdmin(g.voiceRoute("/tts", "")))
	mux.HandleFunc("PUT /admin/api/calls/voice", g.requireAdmin(g.voiceRoute("/tts", "call voice changed")))
	mux.HandleFunc("GET /admin/api/calls/voice/voices", g.requireAdmin(g.voiceRoute("/tts/voices", "")))
	mux.HandleFunc("PUT /admin/api/calls/voice/key", g.requireAdmin(g.voiceRoute("/tts/key", "ElevenLabs key saved")))
	mux.HandleFunc("DELETE /admin/api/calls/voice/key", g.requireAdmin(g.voiceRoute("/tts/key", "ElevenLabs key removed")))
	mux.HandleFunc("POST /admin/api/calls/voice/try", g.requireAdmin(g.voiceRoute("/tts/try", "")))
	mux.HandleFunc("GET /admin/api/calls/voice/voices/{id}/preview", g.requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if !voiceIDPattern.MatchString(id) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "No such voice"})
			return
		}
		g.voiceRoute("/tts/voices/"+id+"/preview", "")(w, r)
	}))
}

var (
	voiceIDPattern   = regexp.MustCompile(`^[A-Za-z0-9]{1,64}$`)
	audioTypePattern = regexp.MustCompile(`^audio/[a-z0-9.+-]+$`)
)

// voiceRoute passes an admin request on to whatsapp-calls' path as it is (a JSON body in, JSON
// or audio out) and, when event isn't empty and it worked, records it in the admin activity.
// An API key in the body is passed on, never logged.
func (g *gateway) voiceRoute(path, event string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body io.Reader
		if r.Method == http.MethodPut || r.Method == http.MethodPost {
			data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<10))
			if err != nil {
				writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "The request is too large"})
				return
			}
			body = bytes.NewReader(data)
		}
		ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, r.Method, strings.TrimRight(g.calls.base.String(), "/")+path, body)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "Internal error"})
			return
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		res, err := g.calls.client.Do(req)
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "The calls service isn't running"})
			return
		}
		defer res.Body.Close()
		data, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "The calls service's answer broke off"})
			return
		}
		ct := res.Header.Get("Content-Type")
		if ct != "application/json" && !audioTypePattern.MatchString(ct) {
			ct = "application/octet-stream"
		}
		if event != "" && res.StatusCode == http.StatusOK {
			var st struct {
				KeyHint   string `json:"keyHint"`
				VoiceName string `json:"voiceName"`
				ModelID   string `json:"modelId"`
			}
			_ = json.Unmarshal(data, &st)
			detail := ""
			switch {
			case strings.HasPrefix(event, "ElevenLabs key saved"):
				detail = "key " + st.KeyHint + ", voice " + st.VoiceName
			case strings.HasPrefix(event, "call voice"):
				detail = st.VoiceName + " (" + st.ModelID + ")"
			}
			g.st.AddEvent(clientIP(r), event, detail)
		}
		w.Header().Set("Content-Type", ct)
		if c := res.Header.Get("Cache-Control"); strings.HasPrefix(c, "private") {
			w.Header().Set("Cache-Control", c) // ElevenLabs' samples don't change
		}
		w.WriteHeader(res.StatusCode)
		_, _ = w.Write(data)
	}
}

// ---- placing a call (API and admin page) ----

type callRequest struct {
	key         *apiKey // nil: from the admin page
	entry       *logEntry
	start       time.Time
	to          string
	mode        string // live, say, ring
	text        string
	ringSeconds int
}

// placeCall checks a call, logs it, has whatsapp-calls place it and follows it
// to its end in the background. On a refusal it has logged the call and returns
// the error to answer with.
func (g *gateway) placeCall(c callRequest) (int64, callSummary, *apiError) {
	e := c.entry
	refuse := func(err apiError) (int64, callSummary, *apiError) {
		e.Status, e.HTTPStatus, e.Error = "rejected", err.status, err.msg
		if err.status >= 500 {
			e.Status = "failed"
		}
		e.DurationMs = time.Since(c.start).Milliseconds()
		if _, logErr := g.st.InsertLog(e); logErr != nil {
			log.Printf("writing the log: %v", logErr)
		}
		return 0, callSummary{}, &err
	}
	c.text = strings.TrimSpace(c.text)
	e.Length = utf8.RuneCountInString(c.text)
	switch c.mode {
	case "live":
		e.Preview = "(talking from the admin page)"
	case "ring":
		e.Preview = "(rings only)"
	default:
		e.Preview = maskPreview(c.text)
	}

	jid, err := normalizeRecipient(c.to)
	if err != nil {
		to := c.to
		if r := []rune(to); len(r) > 64 {
			to = string(r[:64])
		}
		e.Recipient = to
		return refuse(apiError{http.StatusBadRequest, "bad_recipient", err.Error()})
	}
	e.Recipient = jid.String()
	if jid.Server != types.DefaultUserServer {
		return refuse(apiError{http.StatusBadRequest, "bad_recipient", "Calls go to one person: give a phone number, not a group or a …@lid chat ID"})
	}
	if c.key != nil && len(c.key.AllowedRecipients) > 0 && !contains(c.key.AllowedRecipients, e.Recipient) {
		return refuse(apiError{http.StatusForbidden, "recipient_not_allowed", "This API key can't call " + e.Recipient})
	}
	if !utf8.ValidString(c.text) {
		return refuse(apiError{http.StatusBadRequest, "bad_request", "The text isn't valid UTF-8"})
	}
	if e.Length > maxCallText {
		return refuse(apiError{http.StatusBadRequest, "text_too_long", fmt.Sprintf("A call's text can be up to %d characters", maxCallText)})
	}
	if c.ringSeconds == 0 {
		c.ringSeconds = 45
	}
	if c.ringSeconds < 10 || c.ringSeconds > 90 {
		return refuse(apiError{http.StatusBadRequest, "bad_request", "ring_seconds must be 10 to 90"})
	}

	g.callMu.Lock()
	if lim := g.checkCallLimits(c.key, e.Recipient); lim != nil {
		g.callMu.Unlock()
		return refuse(*lim)
	}
	e.Status = "calling"
	id, err := g.st.InsertLog(e)
	g.callMu.Unlock()
	if err != nil {
		log.Printf("writing the log: %v", err)
		return 0, callSummary{}, &apiError{http.StatusInternalServerError, "internal", "Internal error"}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var sum callSummary
	err = g.calls.do(ctx, http.MethodPost, "/calls", map[string]any{
		"to": e.Recipient, "mode": c.mode, "text": c.text, "ringSeconds": c.ringSeconds,
	}, &sum)
	if err != nil {
		ae := asAPIError(err)
		status := "failed"
		if ae.status < 500 && ae.status != http.StatusTooManyRequests {
			status = "rejected"
		}
		_ = g.st.FinishLog(id, status, ae.status, ae.msg, "", time.Since(c.start).Milliseconds())
		log.Printf("call to …%s refused or failed: %v", last4(jid.User), err)
		return 0, callSummary{}, &ae
	}
	_ = g.st.SetMessageID(id, sum.ID)
	if c.mode == "live" {
		g.liveCalls.Store(sum.ID, id) // its audio may now connect, until followCall sees it end
	}
	who := "the admin page"
	if c.key != nil {
		who = fmt.Sprintf("key %q", c.key.Name)
	}
	log.Printf("calling …%s (%s) for %s, call %s", last4(jid.User), c.mode, who, sum.ID)
	go g.followCall(id, sum.ID, c.start)
	return id, sum, nil
}

// followCall waits for a call to end and records how it went.
func (g *gateway) followCall(logID int64, callID string, start time.Time) {
	ctx, cancel := context.WithTimeout(context.Background(), 75*time.Minute)
	defer cancel()
	defer g.liveCalls.Delete(callID)
	var sum callSummary
	for {
		err := g.calls.do(ctx, http.MethodGet, "/calls/"+url.PathEscape(callID)+"/wait", nil, &sum)
		if err == nil && sum.EndedAt > 0 {
			break
		}
		if ctx.Err() != nil || err != nil && !retryable(err) {
			reason := "lost track of the call"
			if err != nil {
				reason += ": " + err.Error()
			}
			_ = g.st.FinishCall(logID, "failed", reason, time.Since(start).Milliseconds(), 0)
			return
		}
		if err != nil {
			time.Sleep(2 * time.Second)
		}
	}
	status := "unanswered"
	switch sum.Outcome {
	case "answered":
		status = "answered"
	case "failed":
		status = "failed"
	}
	_ = g.st.FinishCall(logID, status, sum.Reason, time.Since(start).Milliseconds(), sum.TalkMs)
}

func retryable(err error) bool {
	var ce *callsError
	return errors.As(err, &ce) && ce.status == http.StatusServiceUnavailable
}

func (g *gateway) checkCallLimits(key *apiKey, recipient string) *apiError {
	hourAgo := nowMs() - 3600*1000
	type check struct {
		keyID, recipient string
		limit            int
		msg              string
	}
	var checks []check
	if key != nil {
		checks = append(checks, check{key.ID, "", key.CallsHourlyLimit, "This API key's limit of %d calls an hour is used up"})
	}
	checks = append(checks,
		check{"", "", g.cfg.GlobalCallsHourly, "The gateway's limit of %d calls an hour is used up"},
		check{"", recipient, g.cfg.GlobalCallsPerRecipient, "The gateway's limit of %d calls an hour to one number is used up"})
	for _, c := range checks {
		if c.limit <= 0 {
			continue
		}
		n, err := g.st.CountCalls(hourAgo, c.keyID, c.recipient)
		if err != nil {
			log.Printf("counting calls: %v", err)
			return &apiError{http.StatusInternalServerError, "internal", "Internal error"}
		}
		if n >= c.limit {
			return &apiError{http.StatusTooManyRequests, "rate_limited", fmt.Sprintf(c.msg, c.limit)}
		}
	}
	return nil
}

// ---- the API ----

// handleCall is POST /v1/calls: {"to": "919876543210", "text": "…", "ring_seconds": 45}.
// With a text, the call reads it out (twice) when answered; without one, it only rings.
func (g *gateway) handleCall(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	entry := &logEntry{TS: nowMs(), Kind: "call", Endpoint: r.URL.Path, IP: clientIP(r)}
	key, ok := g.authenticate(w, r, entry, start, false)
	if !ok {
		return
	}
	bad := func(code, msg string, status int) { g.reject(w, entry, start, apiError{status, code, msg}, false) }
	if !key.CallsEnabled {
		bad("calls_not_allowed", "This API key isn't allowed to make calls (an admin can turn calls on for it)", http.StatusForbidden)
		return
	}
	var body struct {
		To          string `json:"to"`
		Text        string `json:"text"`
		RingSeconds int    `json:"ring_seconds"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		bad("bad_request", "The body must be JSON: {\"to\": \"919876543210\", \"text\": \"…\"}", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(body.To) == "" {
		bad("bad_request", "to is required", http.StatusBadRequest)
		return
	}
	mode := "ring"
	if strings.TrimSpace(body.Text) != "" {
		mode = "say"
	}
	id, sum, e := g.placeCall(callRequest{key: key, entry: entry, start: start, to: body.To, mode: mode,
		text: body.Text, ringSeconds: body.RingSeconds})
	if e != nil {
		g.writeError(w, *e, false)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "id": id, "call_id": sum.ID, "to": entry.Recipient,
		"status": "calling"})
}

// handleCallStatus is GET /v1/calls/{id}: how one of this key's calls went.
func (g *gateway) handleCallStatus(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	entry := &logEntry{TS: nowMs(), Kind: "status", Endpoint: "/v1/calls/{id}", IP: clientIP(r)}
	key, ok := g.authenticate(w, r, entry, start, false)
	if !ok {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	e, err := g.st.CallLog(id)
	if err != nil || e.KeyID != key.ID {
		g.writeError(w, apiError{http.StatusNotFound, "not_found", "No such call for this key"}, false)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": e.ID, "call_id": e.MessageID, "to": e.Recipient,
		"status": e.Status, "detail": e.Error, "talk_seconds": e.TalkMs / 1000, "created_at": e.TS})
}

// ---- the admin page ----

func (g *gateway) adminCallsDevice(w http.ResponseWriter, r *http.Request) {
	var st map[string]any
	if err := g.calls.do(r.Context(), http.MethodGet, "/status", nil, &st); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"status": "down", "lastError": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (g *gateway) adminCallsLink(w http.ResponseWriter, r *http.Request) {
	var st map[string]any
	if err := g.calls.do(r.Context(), http.MethodPost, "/link", nil, &st); err != nil {
		writeJSON(w, asAPIError(err).status, map[string]string{"error": err.Error()})
		return
	}
	g.st.AddEvent(clientIP(r), "calls device: linking started", "")
	writeJSON(w, http.StatusOK, st)
}

func (g *gateway) adminCallsLinkCode(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Phone string `json:"phone"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid JSON"})
		return
	}
	var out struct {
		Code string `json:"code"`
	}
	if err := g.calls.do(r.Context(), http.MethodPost, "/link/code", map[string]string{"phone": body.Phone}, &out); err != nil {
		writeJSON(w, asAPIError(err).status, map[string]string{"error": err.Error()})
		return
	}
	g.st.AddEvent(clientIP(r), "calls device: pairing code requested", "")
	writeJSON(w, http.StatusOK, out)
}

func (g *gateway) adminCallsUnlink(w http.ResponseWriter, r *http.Request) {
	var st map[string]any
	if err := g.calls.do(r.Context(), http.MethodPost, "/unlink", nil, &st); err != nil {
		writeJSON(w, asAPIError(err).status, map[string]string{"error": err.Error()})
		return
	}
	g.st.AddEvent(clientIP(r), "calls device: unlinked", "")
	writeJSON(w, http.StatusOK, st)
}

// adminPlaceCall is POST /admin/api/calls: {"to", "mode": "live"|"say"|"ring", "text"}.
// A live call's audio then goes over GET /admin/api/calls/{call_id}/audio.
func (g *gateway) adminPlaceCall(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	var body struct {
		To   string `json:"to"`
		Mode string `json:"mode"`
		Text string `json:"text"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid JSON body"})
		return
	}
	if strings.TrimSpace(body.To) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "A number is required"})
		return
	}
	if body.Mode != "live" && body.Mode != "say" && body.Mode != "ring" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "mode must be live, say or ring"})
		return
	}
	if body.Mode == "say" && strings.TrimSpace(body.Text) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Write the message to read out"})
		return
	}
	if body.Mode != "say" {
		body.Text = ""
	}
	ip := clientIP(r)
	entry := &logEntry{TS: nowMs(), KeyID: siteKeyID, Kind: "call", Endpoint: "admin page call", IP: ip}
	id, sum, e := g.placeCall(callRequest{entry: entry, start: start, to: body.To, mode: body.Mode, text: body.Text})
	if e != nil {
		writeJSON(w, e.status, map[string]string{"error": e.msg, "code": e.code})
		return
	}
	g.st.AddEvent(ip, "call from the admin page", fmt.Sprintf("to %s (%s)", entry.Recipient, body.Mode))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id, "call_id": sum.ID, "to": entry.Recipient})
}

func (g *gateway) adminHangup(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !callIDPattern.MatchString(id) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "No such call"})
		return
	}
	var sum callSummary
	if err := g.calls.do(r.Context(), http.MethodPost, "/calls/"+url.PathEscape(id)+"/hangup", nil, &sum); err != nil {
		writeJSON(w, asAPIError(err).status, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, sum)
}

// adminCallAudio carries a live call's audio between the admin page and
// whatsapp-calls (a WebSocket, passed through). Only a signed-in admin, on the
// admin page itself, for a live call that page started.
func (g *gateway) adminCallAudio(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !g.adminAuthed(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "Sign in first"})
		return
	}
	// Browsers always send Origin with a WebSocket; a page elsewhere can't fake ours.
	if o := r.Header.Get("Origin"); o == "" || !g.originAllowed(o) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "Refused: wrong origin"})
		return
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "Refused: cross-site request"})
		return
	}
	id := r.PathValue("id")
	if _, ok := g.liveCalls.Load(id); !ok || !callIDPattern.MatchString(id) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "No such live call"})
		return
	}
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "This is a WebSocket"})
		return
	}
	// The server's read and write timeouts would cut the call off; this
	// connection lasts as long as the call (whatsapp-calls ends it then).
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	_ = rc.SetWriteDeadline(time.Time{})
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(g.calls.base)
			pr.Out.URL.Path = "/calls/" + id + "/audio"
			pr.Out.URL.RawPath = ""
			pr.Out.URL.RawQuery = ""
			for _, h := range []string{"Cookie", "Origin", "Referer", "X-Real-Ip", "X-Requested-With"} {
				pr.Out.Header.Del(h)
			}
		},
		Transport: g.calls.transport,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			log.Printf("call audio for %s: %v", id, err)
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "The calls service isn't reachable"})
		},
	}
	proxy.ServeHTTP(w, r)
}
