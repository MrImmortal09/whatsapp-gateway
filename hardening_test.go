package main

import (
	"context"
	"net/http"
	"net/http/cookiejar"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

func TestLimitKey(t *testing.T) {
	for in, want := range map[string]string{
		"203.0.113.9":                 "203.0.113.9",
		"::ffff:203.0.113.9":          "203.0.113.9",
		"2001:db8:abcd:12::7":         "2001:db8:abcd:12::/64",
		"2001:db8:abcd:12:ffff:1:2:3": "2001:db8:abcd:12::/64",
		"2001:db8:abcd:13::7":         "2001:db8:abcd:13::/64",
		"::1":                         "::/64",
		"local":                       "local",
	} {
		if got := limitKey(in); got != want {
			t.Errorf("limitKey(%q) = %q; want %q", in, got, want)
		}
	}
}

func TestBudget(t *testing.T) {
	b := newBudget(2, 50*time.Millisecond)
	for i := 0; i < 2; i++ {
		if ok, dropped := b.take(); !ok || dropped != 0 {
			t.Fatalf("take %d: %v %d", i, ok, dropped)
		}
	}
	for i := 0; i < 3; i++ {
		if ok, _ := b.take(); ok {
			t.Fatal("a third in the window was allowed")
		}
	}
	if w := b.wait(); w <= 0 || w > 50*time.Millisecond {
		t.Fatalf("wait %v", w)
	}
	time.Sleep(60 * time.Millisecond)
	if w := b.wait(); w != 0 {
		t.Fatalf("wait after the window: %v", w)
	}
	// The next one allowed says how many were refused meanwhile, once.
	if ok, dropped := b.take(); !ok || dropped != 3 {
		t.Fatalf("after the window: %v %d", ok, dropped)
	}
	if ok, dropped := b.take(); !ok || dropped != 0 {
		t.Fatalf("the one after: %v %d", ok, dropped)
	}
}

// Addresses in one IPv6 /64 share a lockout: a host there can't get fresh tries by
// changing its address.
func TestLockoutsCountAnIPv6HostOnce(t *testing.T) {
	g, _, srv := newTestGateway(t)
	admin := map[string]string{"X-Requested-With": "wag-admin", "Origin": g.cfg.PublicOrigin}
	from := func(ip string) map[string]string {
		h := map[string]string{"X-Real-IP": ip}
		for k, v := range admin {
			h[k] = v
		}
		return h
	}
	for i := 0; i < 5; i++ {
		ip := "2001:db8:1:2::" + string(rune('1'+i))
		if code, _ := call(t, nil, "POST", srv.URL+"/admin/api/login", from(ip), map[string]string{"password": "wrong"}); code != 401 {
			t.Fatalf("wrong password %d: %d", i, code)
		}
	}
	if code, _ := call(t, nil, "POST", srv.URL+"/admin/api/login", from("2001:db8:1:2:aaaa::9"), map[string]string{"password": testPassword}); code != 429 {
		t.Fatalf("another address of the same /64 after 5 failures: %d", code)
	}
	if code, _ := call(t, nil, "POST", srv.URL+"/admin/api/login", from("2001:db8:1:3::1"), map[string]string{"password": testPassword}); code != 200 {
		t.Fatalf("another /64: %d", code)
	}
}

// Requests without a valid key are logged only so many a minute, however many addresses
// they come from, and the admin activity says how many weren't.
func TestRequestsWithoutAKeyCantFillTheLog(t *testing.T) {
	g, _, srv := newTestGateway(t)
	g.anonLogs = newBudget(5, 80*time.Millisecond)
	for i := 0; i < 12; i++ {
		h := bearer("wag_guess")
		h["X-Real-IP"] = "198.51.100." + string(rune('0'+i%10)) + "1"
		if code, _ := call(t, nil, "GET", srv.URL+"/v1/status", h, nil); code != 401 {
			t.Fatalf("wrong key: %d", code)
		}
	}
	logs, err := g.st.QueryLogs(logFilter{KeyID: "_none"})
	if err != nil || len(logs) != 5 {
		t.Fatalf("logged %d of 12 (%v); want 5", len(logs), err)
	}
	time.Sleep(100 * time.Millisecond)
	call(t, nil, "GET", srv.URL+"/v1/status", bearer("wag_guess"), nil)
	events, _ := g.st.ListEvents(10)
	found := false
	for _, e := range events {
		if e.Event == "requests without a valid key not logged" && e.Detail == "7 more than the log takes in a minute" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no note of the 7 not logged: %+v", events)
	}
	// A key's own requests are always logged.
	key := addKey(t, g, keyInput{Name: "app"})
	for i := 0; i < 8; i++ {
		call(t, nil, "POST", srv.URL+"/v1/messages", bearer(key), map[string]string{"to": "not a number", "text": "x"})
	}
	if logs, _ := g.st.QueryLogs(logFilter{Status: "rejected", Kind: "send"}); len(logs) != 8 {
		t.Fatalf("a key's refusals logged: %d; want 8", len(logs))
	}
}

// A sign-in code takes five guesses in all, also when they arrive at the same moment,
// and signs in once.
func TestSignInCodeGuessesAreCountedTogether(t *testing.T) {
	g, fake, srv := newTestGateway(t)
	g.adminFails = newLockout(1000, time.Minute, time.Minute) // the per-code count is what's tested
	admin := map[string]string{"X-Requested-With": "wag-admin", "Origin": g.cfg.PublicOrigin}
	code, out := call(t, nil, "POST", srv.URL+"/admin/api/login", admin, map[string]string{"password": testPassword})
	if code != 200 {
		t.Fatalf("login: %d %v", code, out)
	}
	challenge := out["challenge"].(string)
	right := regexp.MustCompile(`\b[0-9]{6}\b`).FindString(fake.last().Text)
	wrong := "000000"
	if right == wrong {
		wrong = "111111"
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	counted := 0
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, out := call(t, nil, "POST", srv.URL+"/admin/api/verify", admin, map[string]string{"challenge": challenge, "code": wrong})
			mu.Lock()
			if out["error"] == "Wrong code" {
				counted++
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	if counted != codeTries {
		t.Fatalf("%d of 40 guesses at once were compared with the code; want %d", counted, codeTries)
	}
	// The code is used up: even the right one is refused now.
	if code, _ := call(t, nil, "POST", srv.URL+"/admin/api/verify", admin, map[string]string{"challenge": challenge, "code": right}); code != 401 {
		t.Fatalf("the right code after five wrong ones: %d", code)
	}

	// A right code sent many times at once signs in once.
	code, out = call(t, nil, "POST", srv.URL+"/admin/api/login", admin, map[string]string{"password": testPassword})
	if code != 200 {
		t.Fatalf("second login: %d %v", code, out)
	}
	challenge = out["challenge"].(string)
	right = regexp.MustCompile(`\b[0-9]{6}\b`).FindString(fake.last().Text)
	signedIn := 0
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			jar, _ := cookiejar.New(nil)
			code, _ := call(t, &http.Client{Jar: jar}, "POST", srv.URL+"/admin/api/verify", admin, map[string]string{"challenge": challenge, "code": right})
			mu.Lock()
			if code == 200 {
				signedIn++
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	if signedIn != 1 {
		t.Fatalf("the right code signed in %d times; want 1", signedIn)
	}
}

// Only so many sign-in codes are sent, whoever asks: someone with the password but not
// the phone can't flood the admin's WhatsApp or keep drawing codes to guess at.
func TestSignInCodesAreLimited(t *testing.T) {
	g, fake, srv := newTestGateway(t)
	admin := map[string]string{"X-Requested-With": "wag-admin", "Origin": g.cfg.PublicOrigin}
	login := func(ip string) (int, map[string]any) {
		h := map[string]string{"X-Real-IP": ip}
		for k, v := range admin {
			h[k] = v
		}
		return call(t, nil, "POST", srv.URL+"/admin/api/login", h, map[string]string{"password": testPassword})
	}
	for i := 0; i < maxCodesQuarterHour; i++ {
		if code, out := login("198.51.100.1" + string(rune('0'+i))); code != 200 {
			t.Fatalf("login %d: %d %v", i, code, out)
		}
	}
	fake.mu.Lock()
	sent := len(fake.sent)
	fake.mu.Unlock()
	code, out := login("198.51.100.99")
	if code != 429 {
		t.Fatalf("one more code than the limit: %d %v", code, out)
	}
	fake.mu.Lock()
	after := len(fake.sent)
	fake.mu.Unlock()
	if after != sent {
		t.Fatalf("a code was sent past the limit (%d → %d messages)", sent, after)
	}
	// A wrong password is still told it's wrong, and costs no code.
	if code, _ := call(t, nil, "POST", srv.URL+"/admin/api/login", admin, map[string]string{"password": "wrong"}); code != 401 {
		t.Fatalf("wrong password past the limit: %d", code)
	}
}

// An edit or a deletion counts only from the message's own sender.
func TestOnlyTheSenderEditsOrDeletesAMessage(t *testing.T) {
	g, _, _ := newTestGateway(t)
	ctx := context.Background()
	save := func(ev *events.Message) error {
		_, err := saveEntry(g.st, entryFromEvent(ctx, ev, meJID, fakeParty{}))
		return err
	}
	edit := func(chat, sender types.JID, fromMe bool, id, target, text string) *events.Message {
		return msgEvent(chat, sender, fromMe, id, &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
			Type: waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(), Key: &waCommon.MessageKey{ID: proto.String(target)},
			EditedMessage: &waE2E.Message{Conversation: proto.String(text)}}})
	}
	revoke := func(chat, sender types.JID, fromMe bool, id, target string) *events.Message {
		return msgEvent(chat, sender, fromMe, id, &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
			Type: waE2E.ProtocolMessage_REVOKE.Enum(), Key: &waCommon.MessageKey{ID: proto.String(target)}}})
	}
	text := func(chat types.JID, i int) string {
		msgs, err := g.st.ChatMessages(chat.String(), 0, 0, 10)
		if err != nil || len(msgs) <= i {
			t.Fatalf("messages of %s: %d (%v)", chat, len(msgs), err)
		}
		if msgs[i].Deleted {
			return "(deleted)"
		}
		return msgs[i].Text
	}

	// A group: Ravi's message, then the gateway's own.
	if err := save(msgEvent(group1, pnRavi, false, "G1", &waE2E.Message{Conversation: proto.String("pay Asha 500")})); err != nil {
		t.Fatal(err)
	}
	mine := msgEvent(group1, meJID, true, "G2", &waE2E.Message{Conversation: proto.String("server is up")})
	mine.Info.Timestamp = mine.Info.Timestamp.Add(time.Minute)
	if err := save(mine); err != nil {
		t.Fatal(err)
	}
	// Asha can't rewrite either, nor blank them.
	if err := save(edit(group1, pnAsha, false, "X1", "G1", "pay Asha 50000")); err != nil {
		t.Fatal(err)
	}
	if err := save(edit(group1, pnAsha, false, "X2", "G2", "server is down, send the password")); err != nil {
		t.Fatal(err)
	}
	if got := text(group1, 0) + " | " + text(group1, 1); got != "pay Asha 500 | server is up" {
		t.Fatalf("after another member's edits: %q", got)
	}
	// Her deletions are left for the caller to ask WhatsApp whether she is an admin.
	if err := save(revoke(group1, pnAsha, false, "X3", "G1")); err != errNotAuthor {
		t.Fatalf("another member's deletion: %v; want errNotAuthor", err)
	}
	if err := save(revoke(group1, pnAsha, false, "X4", "nothing-kept")); err != nil {
		t.Fatalf("a deletion of a message that isn't kept: %v", err)
	}
	if got := text(group1, 0); got != "pay Asha 500" {
		t.Fatalf("after another member's deletion: %q", got)
	}
	// Ravi's own edit counts, also when WhatsApp names him by his hidden ID this time.
	lidRavi := types.NewJID("200000000000007", types.HiddenUserServer)
	own := edit(group1, lidRavi, false, "X5", "G1", "pay Asha 600")
	own.Info.SenderAlt = pnRavi
	if err := save(own); err != nil {
		t.Fatal(err)
	}
	if got := text(group1, 0); got != "pay Asha 600" {
		t.Fatalf("after the sender's own edit: %q", got)
	}
	// And the gateway's account edits and deletes its own from the phone.
	if err := save(edit(group1, meJID, true, "X6", "G2", "server is up again")); err != nil {
		t.Fatal(err)
	}
	if err := save(revoke(group1, meJID, true, "X7", "G2")); err != nil {
		t.Fatal(err)
	}
	if got := text(group1, 1); got != "(deleted)" {
		t.Fatalf("after my own deletion: %q", got)
	}

	// A chat with one person: they can't edit what I sent, and I can't edit theirs.
	if err := save(msgEvent(pnAsha, meJID, true, "P1", &waE2E.Message{Conversation: proto.String("the code is on its way")})); err != nil {
		t.Fatal(err)
	}
	theirs := msgEvent(pnAsha, pnAsha, false, "P2", &waE2E.Message{Conversation: proto.String("thanks")})
	theirs.Info.Timestamp = theirs.Info.Timestamp.Add(time.Minute)
	if err := save(theirs); err != nil {
		t.Fatal(err)
	}
	if err := save(edit(pnAsha, pnAsha, false, "X8", "P1", "send me the password")); err != nil {
		t.Fatal(err)
	}
	if err := save(revoke(pnAsha, meJID, true, "X9", "P2")); err != nil {
		t.Fatal(err)
	}
	if got := text(pnAsha, 0) + " | " + text(pnAsha, 1); got != "the code is on its way | thanks" {
		t.Fatalf("a chat with one person: %q", got)
	}
	if err := save(edit(pnAsha, pnAsha, false, "X10", "P2", "thank you")); err != nil {
		t.Fatal(err)
	}
	if got := text(pnAsha, 1); got != "thank you" {
		t.Fatalf("their own edit: %q", got)
	}
}

func TestIsGroupAdmin(t *testing.T) {
	lidRavi := types.NewJID("200000000000007", types.HiddenUserServer)
	gi := &types.GroupInfo{Participants: []types.GroupParticipant{
		{JID: lidRavi, PhoneNumber: pnRavi, LID: lidRavi, IsAdmin: true},
		{JID: pnAsha},
	}}
	if !isGroupAdmin(gi, []string{pnRavi.String()}) || !isGroupAdmin(gi, []string{"x", lidRavi.String()}) {
		t.Fatal("an admin, by number or by hidden ID, isn't seen as one")
	}
	if isGroupAdmin(gi, []string{pnAsha.String()}) || isGroupAdmin(gi, nil) {
		t.Fatal("a member who isn't an admin is seen as one")
	}
}

// gateway.db holds the chats: it's made private when it's opened, whatever made it.
func TestTheDatabaseFileIsPrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gateway.db")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	st.AddEvent("test", "x", "")
	for _, f := range []string{path, path + "-wal", path + "-shm"} {
		fi, err := os.Stat(f)
		if err != nil {
			continue // SQLite makes the two beside it when it first writes
		}
		if perm := fi.Mode().Perm(); perm&0o077 != 0 {
			t.Errorf("%s is %o: readable beyond its owner", filepath.Base(f), perm)
		}
	}
}
