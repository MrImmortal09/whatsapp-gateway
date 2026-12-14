package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeCalls stands in for whatsapp-calls.
type fakeCalls struct {
	mu      sync.Mutex
	placed  []map[string]any
	outcome callSummary
	down    bool
	modes   map[string]string // call ID → mode
	release chan struct{}     // live calls end when the test does
}

func newFakeCalls(t *testing.T, g *gateway) *fakeCalls {
	t.Helper()
	f := &fakeCalls{outcome: callSummary{Outcome: "answered", Reason: "they hung up", TalkMs: 12_000},
		modes: map[string]string{}, release: make(chan struct{})}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200, map[string]any{"status": "open", "me": "910000000001@s.whatsapp.net"})
	})
	mux.HandleFunc("POST /calls", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.down {
			writeJSON(w, 503, map[string]string{"error": "The calls device isn't linked and connected", "code": "calls_unavailable"})
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.placed = append(f.placed, body)
		id := fmt.Sprintf("CALL%d", len(f.placed))
		f.modes[id] = body["mode"].(string)
		writeJSON(w, 201, callSummary{ID: id, To: body["to"].(string), Status: "offering"})
	})
	mux.HandleFunc("GET /calls/{id}/wait", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		s, mode := f.outcome, f.modes[r.PathValue("id")]
		f.mu.Unlock()
		if mode == "live" {
			select {
			case <-f.release:
			case <-r.Context().Done():
			}
		}
		s.ID, s.EndedAt = r.PathValue("id"), nowMs()
		writeJSON(w, 200, s)
	})
	// The audio: answers the upgrade, then echoes every byte back.
	mux.HandleFunc("GET /calls/{id}/audio", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" || r.Header.Get("Origin") != "" {
			http.Error(w, "the admin's cookie or origin leaked through", 400)
			return
		}
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		rw.Flush()
		buf := make([]byte, 64)
		n, _ := rw.Read(buf)
		conn.Write(buf[:n])
	})
	// The voice routes, enough to see the gateway pass them on.
	mux.HandleFunc("GET /tts", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200, map[string]any{"engine": "espeak-ng", "keySet": false})
	})
	mux.HandleFunc("PUT /tts/key", func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Key string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Key != "sk_good_key_0123456789abcd" {
			writeJSON(w, 400, map[string]string{"error": "ElevenLabs refused the API key"})
			return
		}
		writeJSON(w, 200, map[string]any{"engine": "elevenlabs", "keyHint": "…abcd", "voiceName": "Bella - Professional, Bright, Warm"})
	})
	mux.HandleFunc("GET /tts/voices/{id}/preview", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Header().Set("Cache-Control", "private, max-age=3600")
		w.Write([]byte("ID3 sample of " + r.PathValue("id")))
	})
	mux.HandleFunc("POST /tts/try", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html") // never passed on as such
		w.Write([]byte("<script>"))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(f.release) }) // runs first
	g.calls = newCallsClientAt(srv.URL, http.DefaultTransport)
	return f
}

func (f *fakeCalls) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.placed)
}

func (f *fakeCalls) last() map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.placed[len(f.placed)-1]
}

// finished waits for a call's log entry to leave "calling".
func finished(t *testing.T, g *gateway, id int64) *logEntry {
	t.Helper()
	for i := 0; i < 100; i++ {
		e, err := g.st.CallLog(id)
		if err == nil && e.Status != "calling" {
			return e
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("call %d never finished", id)
	return nil
}

func TestCallsAreOffByDefault(t *testing.T) {
	g, _, srv := newTestGateway(t)
	f := newFakeCalls(t, g)
	secret := addKey(t, g, keyInput{Name: "app"})
	code, out := call(t, nil, "POST", srv.URL+"/v1/calls", bearer(secret), map[string]string{"to": "9876543210", "text": "hi"})
	if code != 403 || out["code"] != "calls_not_allowed" || f.count() != 0 {
		t.Fatalf("call with calls off: %d %v, %d placed", code, out, f.count())
	}
	items, _ := g.st.QueryLogs(logFilter{Kind: "call"})
	if len(items) != 1 || items[0].Status != "rejected" {
		t.Fatalf("log: %+v", items)
	}
}

func TestCallsAPI(t *testing.T) {
	g, _, srv := newTestGateway(t)
	f := newFakeCalls(t, g)
	on := true
	secret := addKey(t, g, keyInput{Name: "alerts", CallsEnabled: &on, CallsHourlyLimit: 2})
	other := addKey(t, g, keyInput{Name: "other", CallsEnabled: &on})

	code, out := call(t, nil, "POST", srv.URL+"/v1/calls", bearer(secret), map[string]string{"to": "+91 98765 43210", "text": "Server down, code 123456"})
	if code != 202 || out["status"] != "calling" || out["to"] != "919876543210@s.whatsapp.net" {
		t.Fatalf("call: %d %v", code, out)
	}
	if p := f.last(); p["mode"] != "say" || p["to"] != "919876543210@s.whatsapp.net" || p["text"] != "Server down, code 123456" {
		t.Fatalf("placed %v", p)
	}
	id := int64(out["id"].(float64))
	e := finished(t, g, id)
	if e.Status != "answered" || e.TalkMs != 12_000 || e.MessageID != "CALL1" || strings.Contains(e.Preview, "123456") {
		t.Fatalf("log entry %+v", e)
	}
	code, out = call(t, nil, "GET", srv.URL+fmt.Sprintf("/v1/calls/%d", id), bearer(secret), nil)
	if code != 200 || out["status"] != "answered" || out["talk_seconds"] != float64(12) {
		t.Fatalf("status: %d %v", code, out)
	}
	if code, _ := call(t, nil, "GET", srv.URL+fmt.Sprintf("/v1/calls/%d", id), bearer(other), nil); code != 404 {
		t.Fatalf("another key's call: %d", code)
	}

	// No text: it only rings. Then the key's limit (2 an hour) is used up.
	f.mu.Lock()
	f.outcome = callSummary{Outcome: "no_answer", Reason: "no answer in 45 s"}
	f.mu.Unlock()
	code, out = call(t, nil, "POST", srv.URL+"/v1/calls", bearer(secret), map[string]any{"to": "9876543211", "ring_seconds": 20})
	if code != 202 || f.last()["mode"] != "ring" || f.last()["ringSeconds"] != float64(20) {
		t.Fatalf("ring-only call: %d %v %v", code, out, f.last())
	}
	if e := finished(t, g, int64(out["id"].(float64))); e.Status != "unanswered" || e.Error != "no answer in 45 s" {
		t.Fatalf("unanswered entry %+v", e)
	}
	if code, out := call(t, nil, "POST", srv.URL+"/v1/calls", bearer(secret), map[string]string{"to": "9876543212"}); code != 429 {
		t.Fatalf("over the key's limit: %d %v", code, out)
	}

	// Groups, bad numbers and bad ring times are refused before anything is placed.
	before := f.count()
	for _, body := range []map[string]any{
		{"to": "120363000000000000@g.us"},
		{"to": "hello"},
		{"to": "9876543213", "ring_seconds": 5},
		{"to": "9876543213", "text": strings.Repeat("x", 501)},
	} {
		if code, out := call(t, nil, "POST", srv.URL+"/v1/calls", bearer(other), body); code != 400 {
			t.Errorf("%v: %d %v", body, code, out)
		}
	}
	if f.count() != before {
		t.Fatalf("refused calls were placed")
	}

	// A key limited to some recipients can only call them.
	limited := addKey(t, g, keyInput{Name: "limited", CallsEnabled: &on, AllowedRecipients: []string{"919876543210"}})
	if code, _ := call(t, nil, "POST", srv.URL+"/v1/calls", bearer(limited), map[string]string{"to": "9123456789"}); code != 403 {
		t.Fatalf("recipient not allowed: %d", code)
	}

	// The calls service is down or unlinked: the call fails and says so.
	f.mu.Lock()
	f.down = true
	f.mu.Unlock()
	code, out = call(t, nil, "POST", srv.URL+"/v1/calls", bearer(other), map[string]string{"to": "9876543214"})
	if code != 503 || out["code"] != "calls_unavailable" {
		t.Fatalf("calls down: %d %v", code, out)
	}
}

func TestCallLimitsOfTheGateway(t *testing.T) {
	g, _, srv := newTestGateway(t)
	newFakeCalls(t, g)
	g.cfg.GlobalCallsHourly, g.cfg.GlobalCallsPerRecipient = 10, 1
	on := true
	secret := addKey(t, g, keyInput{Name: "a", CallsEnabled: &on, CallsHourlyLimit: 50})
	code, out := call(t, nil, "POST", srv.URL+"/v1/calls", bearer(secret), map[string]string{"to": "9876543210"})
	if code != 202 {
		t.Fatalf("first call: %d %v", code, out)
	}
	finished(t, g, int64(out["id"].(float64)))
	if code, out := call(t, nil, "POST", srv.URL+"/v1/calls", bearer(secret), map[string]string{"to": "9876543210"}); code != 429 {
		t.Fatalf("second call to the same number: %d %v", code, out)
	}
}

func TestKeyCallSettings(t *testing.T) {
	g, fake, srv := newTestGateway(t)
	c, admin := signIn(t, g, fake, srv)
	api := srv.URL + "/admin/api/"
	code, out := call(t, c, "POST", api+"keys", admin, map[string]any{"name": "plain"})
	item := out["item"].(map[string]any)
	if code != 201 || item["calls_enabled"] != false || item["calls_hourly_limit"] != float64(5) {
		t.Fatalf("new key: %d %v", code, item)
	}
	id := item["id"].(string)
	code, out = call(t, c, "PUT", api+"keys/"+id, admin, map[string]any{"name": "plain", "calls_enabled": true, "calls_hourly_limit": 3})
	if item := out["item"].(map[string]any); code != 200 || item["calls_enabled"] != true || item["calls_hourly_limit"] != float64(3) {
		t.Fatalf("calls on: %d %v", code, out)
	}
	// An edit that doesn't mention calls leaves them as they are.
	code, out = call(t, c, "PUT", api+"keys/"+id, admin, map[string]any{"name": "renamed"})
	if item := out["item"].(map[string]any); code != 200 || item["calls_enabled"] != true || item["calls_hourly_limit"] != float64(3) {
		t.Fatalf("edit without calls: %d %v", code, out)
	}
	if code, out := call(t, c, "PUT", api+"keys/"+id, admin, map[string]any{"name": "renamed", "calls_hourly_limit": 500}); code != 400 {
		t.Fatalf("too many calls an hour: %d %v", code, out)
	}
}

func TestAdminCalls(t *testing.T) {
	g, fake, srv := newTestGateway(t)
	f := newFakeCalls(t, g)
	c, admin := signIn(t, g, fake, srv)
	api := srv.URL + "/admin/api/"

	if code, _ := call(t, nil, "POST", api+"calls", map[string]string{"X-Requested-With": "wag-admin"}, map[string]string{"to": "9876543210", "mode": "live"}); code != 401 {
		t.Fatalf("call without signing in: %d", code)
	}
	if code, out := call(t, c, "GET", api+"calls/device", nil, nil); code != 200 || out["status"] != "open" {
		t.Fatalf("device: %d %v", code, out)
	}
	if code, out := call(t, c, "POST", api+"calls", admin, map[string]string{"to": "9876543210", "mode": "say"}); code != 400 {
		t.Fatalf("say without a text: %d %v", code, out)
	}
	code, out := call(t, c, "POST", api+"calls", admin, map[string]string{"to": "9876543210", "mode": "live", "text": "ignored"})
	if code != 200 || out["call_id"] != "CALL1" || f.last()["mode"] != "live" || f.last()["text"] != "" {
		t.Fatalf("live call: %d %v %v", code, out, f.last())
	}

	// The audio WebSocket: only with the session, from our origin, for that call.
	cookie := ""
	for _, ck := range c.Jar.Cookies(mustURL(srv.URL)) {
		cookie = ck.Name + "=" + ck.Value
	}
	if got := rawUpgrade(t, srv, "/admin/api/calls/CALL1/audio", cookie, "https://evil.example"); !strings.Contains(got, " 403 ") {
		t.Fatalf("audio from another origin: %q", got)
	}
	if got := rawUpgrade(t, srv, "/admin/api/calls/CALL1/audio", "", g.cfg.PublicOrigin); !strings.Contains(got, " 401 ") {
		t.Fatalf("audio without signing in: %q", got)
	}
	if got := rawUpgrade(t, srv, "/admin/api/calls/OTHER/audio", cookie, g.cfg.PublicOrigin); !strings.Contains(got, " 404 ") {
		t.Fatalf("audio for another call: %q", got)
	}
	if got := rawUpgrade(t, srv, "/admin/api/calls/CALL1/audio", cookie, g.cfg.PublicOrigin, "ping"); !strings.Contains(got, " 101 ") || !strings.HasSuffix(got, "ping") {
		t.Fatalf("audio: %q", got)
	}

	// The call shows up in the log, as the admin page's.
	items, _ := g.st.QueryLogs(logFilter{KeyID: siteKeyID, Kind: "call"})
	if len(items) == 0 || items[0].Endpoint != "admin page call" {
		t.Fatalf("log: %+v", items)
	}

	// The page may use the microphone and open its own WebSocket; nothing else.
	res, err := http.Get(srv.URL + "/admin/")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if pp := res.Header.Get("Permissions-Policy"); !strings.Contains(pp, "microphone=(self)") {
		t.Fatalf("Permissions-Policy %q", pp)
	}
	if csp := res.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "connect-src 'self' ws://"+strings.TrimPrefix(g.cfg.PublicOrigin, "http://")) {
		t.Fatalf("CSP %q", csp)
	}
}

func mustURL(s string) *url.URL {
	u, err := url.Parse(s)
	if err != nil {
		panic(err)
	}
	return u
}

// rawUpgrade sends a WebSocket handshake by hand and returns the status line,
// plus whatever comes back after sending payload (when given).
func rawUpgrade(t *testing.T, srv *httptest.Server, path, cookie, origin string, payload ...string) string {
	t.Helper()
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	req := "GET " + path + " HTTP/1.1\r\nHost: " + srv.Listener.Addr().String() +
		"\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n"
	if cookie != "" {
		req += "Cookie: " + cookie + "\r\n"
	}
	if origin != "" {
		req += "Origin: " + origin + "\r\n"
	}
	if _, err := io.WriteString(conn, req+"\r\n"); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	status, err := br.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	status = strings.TrimSpace(status)
	if !strings.Contains(status, " 101 ") || len(payload) == 0 {
		return status
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil || line == "\r\n" {
			break
		}
	}
	io.WriteString(conn, payload[0])
	buf := make([]byte, len(payload[0]))
	if _, err := io.ReadFull(br, buf); err != nil {
		return status + " (no echo: " + err.Error() + ")"
	}
	return status + " " + string(buf)
}

func TestAdminVoice(t *testing.T) {
	g, fake, srv := newTestGateway(t)
	newFakeCalls(t, g)
	c, admin := signIn(t, g, fake, srv)
	api := srv.URL + "/admin/api/calls/voice"

	if code, _ := call(t, nil, "GET", api, nil, nil); code != 401 {
		t.Fatalf("voice without signing in: %d", code)
	}
	if code, out := call(t, c, "GET", api, nil, nil); code != 200 || out["engine"] != "espeak-ng" {
		t.Fatalf("voice: %d %v", code, out)
	}
	// Changes need the page's header, like every admin change.
	if code, _ := call(t, c, "PUT", api+"/key", nil, map[string]string{"key": "sk_good_key_0123456789abcd"}); code != 403 {
		t.Fatalf("key without the header: %d", code)
	}
	if code, out := call(t, c, "PUT", api+"/key", admin, map[string]string{"key": "sk_bad"}); code != 400 || out["error"] != "ElevenLabs refused the API key" {
		t.Fatalf("bad key: %d %v", code, out)
	}
	if code, out := call(t, c, "PUT", api+"/key", admin, map[string]string{"key": "sk_good_key_0123456789abcd"}); code != 200 || out["keyHint"] != "…abcd" {
		t.Fatalf("good key: %d %v", code, out)
	}
	events, _ := g.st.ListEvents(10)
	found := false
	for _, e := range events {
		if e.Event == "ElevenLabs key saved" {
			found = true
			if strings.Contains(e.Detail, "0123456789") {
				t.Fatalf("the key went into the activity: %q", e.Detail)
			}
		}
	}
	if !found {
		t.Fatalf("no event for the key: %+v", events)
	}

	res, err := c.Get(api + "/voices/hpp4J3VqNfWAUOO0d1Us/preview")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "audio/mpeg" || string(b) != "ID3 sample of hpp4J3VqNfWAUOO0d1Us" {
		t.Fatalf("preview: %d %q %q", res.StatusCode, res.Header.Get("Content-Type"), b)
	}
	if code, _ := call(t, c, "GET", api+"/voices/bad..id/preview", nil, nil); code != 404 {
		t.Fatalf("preview of a bad id: %d", code)
	}
	req, _ := http.NewRequest("POST", api+"/try", strings.NewReader(`{}`))
	for k, v := range admin {
		req.Header.Set(k, v)
	}
	req.Header.Set("Origin", g.cfg.PublicOrigin)
	res, err = c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if ct := res.Header.Get("Content-Type"); ct != "application/octet-stream" {
		t.Fatalf("an unexpected type was passed on: %q", ct)
	}
}
