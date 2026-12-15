package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

const testPassword = "correct horse battery staple"

func newTestGateway(t *testing.T) (*gateway, *fakeSender, *httptest.Server) {
	t.Helper()
	dir := t.TempDir()
	st, err := openStore(filepath.Join(dir, "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	hash, _ := bcrypt.GenerateFromPassword([]byte(testPassword), bcrypt.MinCost)
	srv := httptest.NewUnstartedServer(nil)
	cfg := config{DataDir: dir, AdminPasswordHash: string(hash), AdminPhone: "9876543210",
		PublicOrigin: "http://" + srv.Listener.Addr().String(), CookieSecure: false,
		GlobalHourlyLimit: 300, GlobalPerRecipientHourly: 60, MaxTextLength: 1000, RetentionDays: 90,
		ChatRetentionDays: 30}
	fake := newFakeSender()
	g := newGateway(cfg, st, fake)
	srv.Config.Handler = g.routes()
	srv.Start()
	t.Cleanup(srv.Close)
	return g, fake, srv
}

func addKey(t *testing.T, g *gateway, in keyInput) string {
	t.Helper()
	k, err := in.validate()
	if err != nil {
		t.Fatal(err)
	}
	secret := newAPIKey()
	k.hash, k.Hint, k.CreatedBy = hashKey(secret), keyHint(secret), "test"
	if err := g.st.CreateKey(k); err != nil {
		t.Fatal(err)
	}
	return secret
}

func call(t *testing.T, c *http.Client, method, url string, headers map[string]string, body any) (int, map[string]any) {
	t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req, _ := http.NewRequest(method, url, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if c == nil {
		c = http.DefaultClient
	}
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	out := map[string]any{}
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func bearer(k string) map[string]string { return map[string]string{"Authorization": "Bearer " + k} }

func TestNormalizeRecipient(t *testing.T) {
	ok := map[string]string{
		"919876543210":                 "919876543210@s.whatsapp.net",
		"+91 98765-43210":              "919876543210@s.whatsapp.net",
		"9876543210":                   "919876543210@s.whatsapp.net",
		"09876543210":                  "919876543210@s.whatsapp.net",
		"919876543210@c.us":            "919876543210@s.whatsapp.net",
		"919876543210@s.whatsapp.net":  "919876543210@s.whatsapp.net",
		"14155550123":                  "14155550123@s.whatsapp.net",
		"120363012345678901@g.us":      "120363012345678901@g.us",
		"919876543210-1600000000@g.us": "919876543210-1600000000@g.us",
	}
	for in, want := range ok {
		got, err := normalizeRecipient(in)
		if err != nil || got.String() != want {
			t.Errorf("normalizeRecipient(%q) = %q, %v; want %q", in, got.String(), err, want)
		}
	}
	for _, in := range []string{"", "12345", "abc", "9198765432101234567", "1@broadcast", "x@g.us", "91987654321a"} {
		if got, err := normalizeRecipient(in); err == nil {
			t.Errorf("normalizeRecipient(%q) = %q; want an error", in, got.String())
		}
	}
}

func TestMaskPreview(t *testing.T) {
	got := maskPreview("Your code is 482913.\nCall 9876543210 if stuck, 42 ok")
	if strings.Contains(got, "482913") || strings.Contains(got, "9876543210") || !strings.Contains(got, "42 ok") {
		t.Fatalf("maskPreview = %q", got)
	}
}

func TestLegacyAPIStillWorks(t *testing.T) {
	g, fake, srv := newTestGateway(t)
	// An existing shared key, imported by its hash the way the move does it.
	sum := sha256.Sum256([]byte("old-shared-key"))
	k, _ := keyInput{Name: "legacy"}.validate()
	k.hash, k.Hint, k.CreatedBy = sum[:], "(imported)", "test"
	if err := g.st.CreateKey(k); err != nil {
		t.Fatal(err)
	}

	code, out := call(t, nil, "POST", srv.URL+"/api/sendText", map[string]string{"key": "old-shared-key"},
		map[string]string{"chatId": "919876543210@c.us", "text": "Your OTP is: *123456*"})
	if code != 200 || out["success"] != "true" || out["messageId"] == "" {
		t.Fatalf("legacy send: %d %v", code, out)
	}
	if m := fake.last(); m.To != "919876543210@s.whatsapp.net" || m.Text != "Your OTP is: *123456*" {
		t.Fatalf("sent %+v", m)
	}
	code, out = call(t, nil, "GET", srv.URL+"/api/isConnected", map[string]string{"key": "old-shared-key"}, nil)
	if code != 200 || out["connected"] != true {
		t.Fatalf("isConnected: %d %v", code, out)
	}
	code, out = call(t, nil, "POST", srv.URL+"/api/sendText", map[string]string{"key": "wrong"},
		map[string]string{"chatId": "919876543210@c.us", "text": "x"})
	if code != 401 || !strings.HasPrefix(out["error"].(string), "Unauthorized") {
		t.Fatalf("wrong legacy key: %d %v", code, out)
	}
	code, _ = call(t, nil, "GET", srv.URL+"/api/sendText", map[string]string{"key": "old-shared-key"}, nil)
	if code != 405 {
		t.Fatalf("GET sendText: %d", code)
	}
}

func TestV1SendAndRefusals(t *testing.T) {
	g, fake, srv := newTestGateway(t)
	key := addKey(t, g, keyInput{Name: "app"})
	url := srv.URL + "/v1/messages"

	code, out := call(t, nil, "POST", url, bearer(key), map[string]string{"to": "+91 98765 43210", "text": "hello"})
	if code != 200 || out["ok"] != true || out["to"] != "919876543210@s.whatsapp.net" {
		t.Fatalf("send: %d %v", code, out)
	}
	if fake.last().Text != "hello" {
		t.Fatal("not sent")
	}
	// X-API-Key works too.
	if code, _ := call(t, nil, "POST", url, map[string]string{"X-API-Key": key}, map[string]string{"to": "9876543210", "text": "x"}); code != 200 {
		t.Fatalf("X-API-Key: %d", code)
	}
	cases := []struct {
		name    string
		headers map[string]string
		body    any
		status  int
		code    string
	}{
		{"no key", nil, map[string]string{"to": "9876543210", "text": "x"}, 401, "unauthorized"},
		{"wrong key", bearer("wag_nope"), map[string]string{"to": "9876543210", "text": "x"}, 401, "unauthorized"},
		{"bad recipient", bearer(key), map[string]string{"to": "12", "text": "x"}, 400, "bad_recipient"},
		{"empty text", bearer(key), map[string]string{"to": "9876543210", "text": "  "}, 400, "bad_request"},
		{"long text", bearer(key), map[string]string{"to": "9876543210", "text": strings.Repeat("a", 1001)}, 400, "text_too_long"},
		{"not JSON", bearer(key), "nope", 400, "bad_request"},
	}
	for _, c := range cases {
		code, out := call(t, nil, "POST", url, c.headers, c.body)
		if code != c.status || out["code"] != c.code {
			t.Errorf("%s: %d %v; want %d %s", c.name, code, out, c.status, c.code)
		}
	}
	// A WhatsApp failure is reported and logged as failed.
	code, out = call(t, nil, "POST", url, bearer(key), map[string]string{"to": "919876540000", "text": "x"})
	if code != 502 || out["code"] != "send_failed" {
		t.Fatalf("failure: %d %v", code, out)
	}
	logs, _ := g.st.QueryLogs(logFilter{Status: "failed"})
	if len(logs) != 1 || logs[0].Error != "fake failure" {
		t.Fatalf("failed log: %+v", logs)
	}
	// Status.
	code, out = call(t, nil, "GET", srv.URL+"/v1/status", bearer(key), nil)
	if code != 200 || out["connected"] != true {
		t.Fatalf("status: %d %v", code, out)
	}
	// Health needs no key.
	code, out = call(t, nil, "GET", srv.URL+"/health", nil, nil)
	if code != 200 || out["whatsapp"] != "connected" {
		t.Fatalf("health: %d %v", code, out)
	}
}

func TestKeyRestrictions(t *testing.T) {
	g, _, srv := newTestGateway(t)
	url := srv.URL + "/v1/messages"
	msg := map[string]string{"to": "9876543210", "text": "x"}

	ipKey := addKey(t, g, keyInput{Name: "ip", AllowedIPs: []string{"203.0.113.7", "10.1.0.0/16"}})
	h := bearer(ipKey)
	h["X-Real-IP"] = "198.51.100.1"
	if code, out := call(t, nil, "POST", url, h, msg); code != 403 || out["code"] != "address_not_allowed" {
		t.Fatalf("other address: %d %v", code, out)
	}
	for _, ip := range []string{"203.0.113.7", "10.1.2.3"} {
		h["X-Real-IP"] = ip
		if code, out := call(t, nil, "POST", url, h, msg); code != 200 {
			t.Fatalf("allowed address %s: %d %v", ip, code, out)
		}
	}

	toKey := addKey(t, g, keyInput{Name: "to", AllowedRecipients: []string{"+91 98765 43210"}})
	if code, _ := call(t, nil, "POST", url, bearer(toKey), msg); code != 200 {
		t.Fatalf("allowed recipient: %d", code)
	}
	if code, out := call(t, nil, "POST", url, bearer(toKey), map[string]string{"to": "9123456789", "text": "x"}); code != 403 || out["code"] != "recipient_not_allowed" {
		t.Fatalf("other recipient: %d %v", code, out)
	}

	off := addKey(t, g, keyInput{Name: "off", Enabled: new(bool)})
	if code, out := call(t, nil, "POST", url, bearer(off), msg); code != 403 || out["code"] != "key_disabled" {
		t.Fatalf("disabled: %d %v", code, out)
	}
}

func TestLimits(t *testing.T) {
	g, _, srv := newTestGateway(t)
	url := srv.URL + "/v1/messages"
	key := addKey(t, g, keyInput{Name: "limited", HourlyLimit: 3, PerRecipientHourlyLimit: 2})
	send := func(to string) (int, map[string]any) {
		return call(t, nil, "POST", url, bearer(key), map[string]string{"to": to, "text": "x"})
	}
	send("9876543210")
	send("9876543210")
	if code, out := send("9876543210"); code != 429 || out["code"] != "rate_limited" {
		t.Fatalf("third to one recipient: %d %v", code, out)
	}
	if code, _ := send("9123456789"); code != 200 {
		t.Fatalf("another recipient: %d", code)
	}
	if code, out := send("9111111111"); code != 429 || !strings.Contains(out["error"].(string), "3 messages an hour") {
		t.Fatalf("hourly limit: %d %v", code, out)
	}
	// The gateway-wide limit covers every key.
	g.cfg.GlobalHourlyLimit = 3
	other := addKey(t, g, keyInput{Name: "other"})
	if code, out := call(t, nil, "POST", url, bearer(other), map[string]string{"to": "9222222222", "text": "x"}); code != 429 || !strings.Contains(out["error"].(string), "gateway's limit") {
		t.Fatalf("global limit: %d %v", code, out)
	}
}

func TestWrongKeysLockOutAnAddress(t *testing.T) {
	g, _, srv := newTestGateway(t)
	good := addKey(t, g, keyInput{Name: "good"})
	url := srv.URL + "/v1/status"
	for i := 0; i < 20; i++ {
		call(t, nil, "GET", url, bearer("wag_guess"), nil)
	}
	if code, out := call(t, nil, "GET", url, bearer("wag_guess"), nil); code != 429 || out["code"] != "locked_out" {
		t.Fatalf("after 20 wrong keys: %d %v", code, out)
	}
	// Only wrong keys are locked out: an app with a good key at the same address goes on working.
	if code, out := call(t, nil, "GET", url, bearer(good), nil); code != 200 {
		t.Fatalf("a good key from a locked-out address: %d %v", code, out)
	}
	h := bearer("wag_guess")
	h["X-Real-IP"] = "203.0.113.9" // another address isn't affected
	if code, _ := call(t, nil, "GET", url, h, nil); code != 401 {
		t.Fatalf("other address: %d", code)
	}
}

func TestAdminFlow(t *testing.T) {
	g, fake, srv := newTestGateway(t)
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar}
	admin := map[string]string{"X-Requested-With": "wag-admin", "Origin": g.cfg.PublicOrigin}
	api := srv.URL + "/admin/api/"

	if code, out := call(t, c, "GET", api+"session", nil, nil); code != 200 || out["authenticated"] != false {
		t.Fatalf("session: %d %v", code, out)
	}
	if code, _ := call(t, c, "GET", api+"keys", nil, nil); code != 401 {
		t.Fatalf("keys without signing in: %d", code)
	}
	// Cross-site requests are refused before anything else.
	if code, _ := call(t, c, "POST", api+"login", nil, map[string]string{"password": testPassword}); code != 403 {
		t.Fatalf("login without the header: %d", code)
	}
	if code, _ := call(t, c, "POST", api+"login", map[string]string{"X-Requested-With": "wag-admin", "Origin": "https://evil.example"}, map[string]string{"password": testPassword}); code != 403 {
		t.Fatalf("login from another origin: %d", code)
	}
	if code, _ := call(t, c, "POST", api+"login", admin, map[string]string{"password": "wrong"}); code != 401 {
		t.Fatalf("wrong password: %d", code)
	}
	code, out := call(t, c, "POST", api+"login", admin, map[string]string{"password": testPassword})
	if code != 200 || out["sent_via"] != "whatsapp" || out["phone_hint"] != "…3210" {
		t.Fatalf("login: %d %v", code, out)
	}
	challenge := out["challenge"].(string)
	m := fake.last()
	if m.To != "919876543210@s.whatsapp.net" {
		t.Fatalf("code went to %q", m.To)
	}
	sixDigits := regexp.MustCompile(`\b[0-9]{6}\b`).FindString(m.Text)
	if code, _ := call(t, c, "POST", api+"verify", admin, map[string]string{"challenge": challenge, "code": "000000"}); code != 401 {
		t.Fatalf("wrong code: %d", code)
	}
	if code, out := call(t, c, "POST", api+"verify", admin, map[string]string{"challenge": challenge, "code": sixDigits}); code != 200 {
		t.Fatalf("verify: %d %v", code, out)
	}
	// A code works once.
	if code, _ := call(t, c, "POST", api+"verify", admin, map[string]string{"challenge": challenge, "code": sixDigits}); code != 401 {
		t.Fatalf("code reused: %d", code)
	}

	// Signed in: make a key, use it, see it in the log, delete it.
	code, out = call(t, c, "POST", api+"keys", admin, map[string]any{"name": "new-app", "hourly_limit": 5})
	if code != 201 {
		t.Fatalf("create: %d %v", code, out)
	}
	secret := out["key"].(string)
	id := out["item"].(map[string]any)["id"].(string)
	if !strings.HasPrefix(secret, "wag_") {
		t.Fatalf("key %q", secret)
	}
	if code, _ := call(t, c, "POST", api+"keys", map[string]string{"X-Requested-With": "wag-admin", "Sec-Fetch-Site": "cross-site"}, map[string]any{"name": "x"}); code != 403 {
		t.Fatalf("cross-site create: %d", code)
	}
	if code, _ := call(t, nil, "POST", srv.URL+"/v1/messages", bearer(secret), map[string]string{"to": "9876543210", "text": "hi 123456"}); code != 200 {
		t.Fatalf("new key send: %d", code)
	}
	code, out = call(t, c, "GET", api+"logs?key="+id, nil, nil)
	items := out["items"].([]any)
	if code != 200 || len(items) != 1 {
		t.Fatalf("logs: %d %v", code, out)
	}
	e := items[0].(map[string]any)
	if e["key_name"] != "new-app" || e["status"] != "sent" || strings.Contains(e["preview"].(string), "123456") {
		t.Fatalf("log entry %v", e)
	}
	code, out = call(t, c, "PUT", api+"keys/"+id, admin, map[string]any{"name": "new-app", "hourly_limit": 5, "per_recipient_hourly_limit": 2, "enabled": false})
	if code != 200 || out["item"].(map[string]any)["enabled"] != false {
		t.Fatalf("disable: %d %v", code, out)
	}
	if code, _ := call(t, nil, "POST", srv.URL+"/v1/messages", bearer(secret), map[string]string{"to": "9876543210", "text": "x"}); code != 403 {
		t.Fatalf("disabled key: %d", code)
	}
	if code, _ := call(t, c, "DELETE", api+"keys/"+id, admin, nil); code != 200 {
		t.Fatalf("delete: %d", code)
	}
	if code, _ := call(t, nil, "POST", srv.URL+"/v1/messages", bearer(secret), map[string]string{"to": "9876543210", "text": "x"}); code != 401 {
		t.Fatalf("deleted key: %d", code)
	}
	code, out = call(t, c, "GET", api+"events", nil, nil)
	var events []string
	for _, it := range out["items"].([]any) {
		events = append(events, it.(map[string]any)["event"].(string))
	}
	joined := strings.Join(events, ",")
	for _, want := range []string{"key created", "key changed", "key deleted", "signed in", "sign-in failed"} {
		if !strings.Contains(joined, want) {
			t.Errorf("events %q lack %q", joined, want)
		}
	}
	if code, _ := call(t, c, "POST", api+"logout", admin, nil); code != 200 {
		t.Fatalf("logout: %d", code)
	}
	if code, _ := call(t, c, "GET", api+"keys", nil, nil); code != 401 {
		t.Fatalf("after logout: %d", code)
	}
}

func TestAdminPageServed(t *testing.T) {
	_, _, srv := newTestGateway(t)
	res, err := http.Get(srv.URL + "/admin/")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 || !strings.Contains(res.Header.Get("Content-Security-Policy"), "script-src 'self'") {
		t.Fatalf("admin page: %d %v", res.StatusCode, res.Header)
	}
}

func TestOrigins(t *testing.T) {
	got := parseOrigins(" https://msg.example/ , https://api.example,, ")
	if len(got) != 2 || got[0] != "https://msg.example" || got[1] != "https://api.example" {
		t.Fatalf("parseOrigins: %q", got)
	}
	g := &gateway{cfg: config{PublicOrigin: got[0], AllowedOrigins: got}}
	for o, want := range map[string]bool{
		"https://msg.example": true, "https://api.example": true,
		"https://evil.example": false, "https://msg.example.evil.example": false, "http://msg.example": false,
	} {
		if g.originAllowed(o) != want {
			t.Errorf("originAllowed(%q) = %v", o, !want)
		}
	}
}

// signIn signs in to the admin page and returns a client with the session and
// the headers the page sends.
func signIn(t *testing.T, g *gateway, fake *fakeSender, srv *httptest.Server) (*http.Client, map[string]string) {
	t.Helper()
	return signInWith(t, g, fake, srv, testPassword)
}

func signInWith(t *testing.T, g *gateway, fake *fakeSender, srv *httptest.Server, password string) (*http.Client, map[string]string) {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar}
	admin := map[string]string{"X-Requested-With": "wag-admin", "Origin": g.cfg.PublicOrigin}
	code, out := call(t, c, "POST", srv.URL+"/admin/api/login", admin, map[string]string{"password": password})
	if code != 200 {
		t.Fatalf("login: %d %v", code, out)
	}
	sixDigits := regexp.MustCompile(`\b[0-9]{6}\b`).FindString(fake.last().Text)
	if code, out := call(t, c, "POST", srv.URL+"/admin/api/verify", admin, map[string]string{"challenge": out["challenge"].(string), "code": sixDigits}); code != 200 {
		t.Fatalf("verify: %d %v", code, out)
	}
	return c, admin
}

func TestAdminSend(t *testing.T) {
	g, fake, srv := newTestGateway(t)
	url := srv.URL + "/admin/api/send"
	msg := map[string]string{"to": "+91 91234 56789", "text": "hello, code 123456"}

	if code, _ := call(t, nil, "POST", url, map[string]string{"X-Requested-With": "wag-admin"}, msg); code != 401 {
		t.Fatalf("send without signing in: %d", code)
	}
	c, admin := signIn(t, g, fake, srv)
	if code, _ := call(t, c, "POST", url, nil, msg); code != 403 {
		t.Fatalf("send without the page's header: %d", code)
	}
	if code, _ := call(t, c, "POST", url, map[string]string{"X-Requested-With": "wag-admin", "Origin": "https://evil.example"}, msg); code != 403 {
		t.Fatalf("send from another origin: %d", code)
	}
	code, out := call(t, c, "POST", url, admin, msg)
	if code != 200 || out["to"] != "919123456789@s.whatsapp.net" {
		t.Fatalf("send: %d %v", code, out)
	}
	if m := fake.last(); m.To != "919123456789@s.whatsapp.net" || m.Text != msg["text"] {
		t.Fatalf("sent %v", m)
	}
	if code, out := call(t, c, "POST", url, admin, map[string]string{"to": "hello", "text": "x"}); code != 400 {
		t.Fatalf("bad number: %d %v", code, out)
	}
	if code, out := call(t, c, "POST", url, admin, map[string]string{"to": "9123456789", "text": "  "}); code != 400 {
		t.Fatalf("empty text: %d %v", code, out)
	}
	if code, out := call(t, c, "POST", url, admin, map[string]string{"to": "9123450000", "text": "x"}); code != 502 {
		t.Fatalf("failed send: %d %v", code, out)
	}

	// The gateway's limits apply.
	g.cfg.GlobalPerRecipientHourly = 2
	if code, _ := call(t, c, "POST", url, admin, msg); code != 200 {
		t.Fatalf("second send: %d", code)
	}
	if code, out := call(t, c, "POST", url, admin, msg); code != 429 {
		t.Fatalf("over the limit: %d %v", code, out)
	}

	code, out = call(t, c, "GET", srv.URL+"/admin/api/logs?key=_site", nil, nil)
	items := out["items"].([]any)
	if code != 200 || len(items) != 5 {
		t.Fatalf("logs: %d %d entries", code, len(items))
	}
	statuses := map[string]int{}
	for _, it := range items {
		e := it.(map[string]any)
		statuses[e["status"].(string)]++
		if strings.Contains(e["preview"].(string), "123456") {
			t.Errorf("digits kept in %q", e["preview"])
		}
	}
	if statuses["sent"] != 2 || statuses["failed"] != 1 || statuses["rejected"] != 2 {
		t.Fatalf("statuses %v", statuses)
	}
	code, out = call(t, c, "GET", srv.URL+"/admin/api/events", nil, nil)
	if !strings.Contains(fmt.Sprint(out["items"]), "message sent from the admin page") {
		t.Fatalf("events: %d %v", code, out)
	}
}
