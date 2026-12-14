package main

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

// fakeParty knows one hidden ID's number and a few names.
type fakeParty struct{}

var (
	lidAsha = types.NewJID("200000000000001", types.HiddenUserServer)
	pnAsha  = types.NewJID("919876543210", types.DefaultUserServer)
	pnRavi  = types.NewJID("919123456789", types.DefaultUserServer)
	meJID   = types.NewJID("910000000001", types.DefaultUserServer)
	group1  = types.NewJID("120363000000000001", types.GroupServer)
)

func (fakeParty) phoneFor(_ context.Context, jid, alt types.JID) types.JID {
	jid = jid.ToNonAD()
	if jid.Server != types.HiddenUserServer {
		return jid
	}
	if alt.Server == types.DefaultUserServer {
		return alt
	}
	if jid == lidAsha {
		return pnAsha
	}
	return jid
}

func (fakeParty) nameFor(_ context.Context, jids ...types.JID) string {
	for _, j := range jids {
		if j == pnAsha {
			return "Asha"
		}
	}
	return ""
}

func msgEvent(chat, sender types.JID, fromMe bool, id string, m *waE2E.Message) *events.Message {
	return &events.Message{Info: types.MessageInfo{
		MessageSource: types.MessageSource{Chat: chat, Sender: sender, IsFromMe: fromMe, IsGroup: chat.Server == types.GroupServer},
		ID:            types.MessageID(id), Timestamp: time.UnixMilli(1765000000000), PushName: "Push",
	}, Message: m}
}

func TestDescribeMessage(t *testing.T) {
	for _, c := range []struct {
		m                 *waE2E.Message
		kind, text, media string
		skip              bool
	}{
		{&waE2E.Message{Conversation: proto.String("hi")}, "text", "hi", "", false},
		{&waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String("see https://x")}}, "text", "see https://x", "", false},
		{&waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: proto.String("look")}}, "image", "look", "", false},
		{&waE2E.Message{AudioMessage: &waE2E.AudioMessage{PTT: proto.Bool(true), Seconds: proto.Uint32(75)}}, "voice", "", "1:15", false},
		{&waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{FileName: proto.String("a.pdf")}}, "document", "", "a.pdf", false},
		{&waE2E.Message{PollCreationMessageV3: &waE2E.PollCreationMessage{Name: proto.String("Lunch?"),
			Options: []*waE2E.PollCreationMessage_Option{{OptionName: proto.String("Yes")}, {OptionName: proto.String("No")}}}}, "poll", "Lunch?", "Yes / No", false},
		{&waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Text: proto.String("👍")}}, "", "", "", true},
		{&waE2E.Message{SenderKeyDistributionMessage: &waE2E.SenderKeyDistributionMessage{}, MessageContextInfo: &waE2E.MessageContextInfo{}}, "", "", "", true},
		{&waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{}}, "", "", "", true},
		{&waE2E.Message{ProductMessage: &waE2E.ProductMessage{}}, "other", "", "product", false},
	} {
		kind, text, media, skip := describeMessage(c.m)
		if kind != c.kind || text != c.text || media != c.media || skip != c.skip {
			t.Errorf("%v: got %q %q %q %v", c.m, kind, text, media, skip)
		}
	}
}

func TestEntryFromEvent(t *testing.T) {
	ctx := context.Background()
	// A chat WhatsApp addresses by a hidden ID goes under the number.
	e := entryFromEvent(ctx, msgEvent(lidAsha, lidAsha, false, "A1", &waE2E.Message{Conversation: proto.String("hello")}), meJID, fakeParty{})
	if e.action != recordNew || e.msg.Chat != pnAsha.String() || e.msg.Sender != pnAsha.String() ||
		e.msg.SenderName != "Asha" || e.chatName != "Asha" || e.waChat != lidAsha.String() || e.msg.Text != "hello" {
		t.Fatalf("direct message: %+v", e)
	}
	// One from me, sent on the phone, to someone known only by a hidden ID with RecipientAlt.
	ev := msgEvent(types.NewJID("200000000000009", types.HiddenUserServer), meJID, true, "A2", &waE2E.Message{Conversation: proto.String("yo")})
	ev.Info.RecipientAlt = pnRavi
	if e := entryFromEvent(ctx, ev, meJID, fakeParty{}); e.msg.Chat != pnRavi.String() || !e.msg.FromMe || e.msg.Sender != meJID.String() {
		t.Fatalf("from me: %+v", e)
	}
	// A group message: the group is the chat; the sender is resolved; push name as fallback.
	ev = msgEvent(group1, types.NewJID("200000000000007", types.HiddenUserServer), false, "G1",
		&waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String("ok"),
			ContextInfo: &waE2E.ContextInfo{StanzaID: proto.String("G0"), QuotedMessage: &waE2E.Message{Conversation: proto.String("are we on?")}}}})
	ev.Info.SenderAlt = pnRavi
	e = entryFromEvent(ctx, ev, meJID, fakeParty{})
	if !e.isGroup || e.msg.Chat != group1.String() || e.msg.Sender != pnRavi.String() || e.msg.SenderName != "Push" || e.chatName != "" || e.msg.Quote != "are we on?" {
		t.Fatalf("group: %+v", e)
	}
	// Edits and deletions point at their message.
	ev = msgEvent(group1, pnRavi, false, "G2", &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(), Key: &waCommon.MessageKey{ID: proto.String("G1")},
		EditedMessage: &waE2E.Message{Conversation: proto.String("okay")}}})
	if e := entryFromEvent(ctx, ev, meJID, fakeParty{}); e.action != recordEdit || e.target != "G1" || e.msg.Text != "okay" {
		t.Fatalf("edit: %+v", e)
	}
	ev = msgEvent(group1, pnRavi, false, "G3", &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_REVOKE.Enum(), Key: &waCommon.MessageKey{ID: proto.String("G1")}}})
	if e := entryFromEvent(ctx, ev, meJID, fakeParty{}); e.action != recordDelete || e.target != "G1" {
		t.Fatalf("delete: %+v", e)
	}
	// Status updates, channels and reactions aren't kept.
	for _, ev := range []*events.Message{
		msgEvent(types.StatusBroadcastJID, pnRavi, false, "S1", &waE2E.Message{Conversation: proto.String("my status")}),
		msgEvent(types.NewJID("1203630000", types.NewsletterServer), pnRavi, false, "N1", &waE2E.Message{Conversation: proto.String("news")}),
		msgEvent(pnRavi, pnRavi, false, "R1", &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Text: proto.String("👍")}}),
	} {
		if e := entryFromEvent(ctx, ev, meJID, fakeParty{}); e.action != recordNothing {
			t.Errorf("kept %v: %+v", ev.Info.Chat, e)
		}
	}
}

func TestStoredChats(t *testing.T) {
	g, _, _ := newTestGateway(t)
	ctx := context.Background()
	save := func(ev *events.Message) {
		t.Helper()
		if _, err := saveEntry(g.st, entryFromEvent(ctx, ev, meJID, fakeParty{})); err != nil {
			t.Fatal(err)
		}
	}
	ev := msgEvent(group1, pnRavi, false, "G1", &waE2E.Message{Conversation: proto.String("first")})
	save(ev)
	save(ev) // the same message twice is kept once
	ev = msgEvent(group1, pnAsha, false, "G2", &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: proto.String("photo")}})
	ev.Info.Timestamp = ev.Info.Timestamp.Add(time.Minute)
	save(ev)
	msgs, _ := g.st.ChatMessages(group1.String(), 0, 0, 10)
	if len(msgs) != 2 || msgs[0].MessageID != "G1" || msgs[1].SenderName != "Asha" {
		t.Fatalf("messages %+v", msgs)
	}
	c, _ := g.st.GetChat(group1.String())
	if c.Type != "group" || c.LastText != "Photo: photo" || c.LastSender != "Asha" {
		t.Fatalf("chat %+v", c)
	}
	// An edit changes the text; a deletion empties it and the chat's last message follows.
	save(msgEvent(group1, pnAsha, false, "E1", &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_REVOKE.Enum(), Key: &waCommon.MessageKey{ID: proto.String("G2")}}}))
	save(msgEvent(group1, pnRavi, false, "E2", &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(), Key: &waCommon.MessageKey{ID: proto.String("G1")},
		EditedMessage: &waE2E.Message{Conversation: proto.String("first, edited")}}}))
	msgs, _ = g.st.ChatMessages(group1.String(), 0, 0, 10)
	if !msgs[0].Edited || msgs[0].Text != "first, edited" || !msgs[1].Deleted || msgs[1].Text != "" {
		t.Fatalf("after edit and delete: %+v", msgs)
	}
	if c, _ := g.st.GetChat(group1.String()); c.LastText != "This message was deleted" {
		t.Fatalf("last text %q", c.LastText)
	}
	// Old messages go; a chat left empty goes (a group keeps its name).
	save(msgEvent(pnRavi, pnRavi, false, "D1", &waE2E.Message{Conversation: proto.String("old")}))
	if err := g.st.PruneChats(time.UnixMilli(1765000000000).Add(31*24*time.Hour).UnixMilli(), 30*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	// stored_at is now, so nothing older than 30 days by both measures yet.
	if n, _ := g.st.ChatMessages(pnRavi.String(), 0, 0, 10); len(n) != 1 {
		t.Fatalf("pruned too early: %d", len(n))
	}
	if err := g.st.PruneChats(nowMs()+31*24*3600*1000, 30*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	if c, _ := g.st.GetChat(pnRavi.String()); c != nil {
		t.Fatalf("empty chat kept: %+v", c)
	}
	if c, _ := g.st.GetChat(group1.String()); c == nil || c.LastTS != 0 {
		t.Fatalf("group after pruning: %+v", c)
	}
}

func TestChatsAPI(t *testing.T) {
	g, fake, srv := newTestGateway(t)
	fake.groups = []groupSummary{
		{ID: group1.String(), Name: "Team", Participants: 4, CanSend: true},
		{ID: "120363000000000002@g.us", Name: "Family", Participants: 9, CanSend: true},
	}
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		ev := msgEvent(group1, pnRavi, false, fmt.Sprintf("G%d", i), &waE2E.Message{Conversation: proto.String(fmt.Sprintf("message %d", i))})
		ev.Info.Timestamp = ev.Info.Timestamp.Add(time.Duration(i) * time.Minute)
		if _, err := saveEntry(g.st, entryFromEvent(ctx, ev, meJID, fakeParty{})); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := saveEntry(g.st, entryFromEvent(ctx, msgEvent(lidAsha, lidAsha, false, "A1",
		&waE2E.Message{Conversation: proto.String("hi there")}), meJID, fakeParty{})); err != nil {
		t.Fatal(err)
	}

	on := true
	none := addKey(t, g, keyInput{Name: "no groups yet", ChatsEnabled: &on})
	saved := fake.groups
	fake.groups = nil
	if code, out := call(t, nil, "GET", srv.URL+"/v1/groups", bearer(none), nil); code != 200 || out["groups"] == nil {
		t.Fatalf("no groups: %d %v", code, out)
	}
	fake.groups = saved

	plain := addKey(t, g, keyInput{Name: "sender"})
	for _, p := range []string{"/v1/chats", "/v1/groups", "/v1/chats/919876543210/messages", "/v1/groups/" + group1.String()} {
		if code, out := call(t, nil, "GET", srv.URL+p, bearer(plain), nil); code != 403 || out["code"] != "chats_not_allowed" {
			t.Fatalf("%s without chats: %d %v", p, code, out)
		}
	}

	reader := addKey(t, g, keyInput{Name: "reader", ChatsEnabled: &on})
	code, out := call(t, nil, "GET", srv.URL+"/v1/chats", bearer(reader), nil)
	chats := out["chats"].([]any)
	if code != 200 || len(chats) != 2 || chats[1].(map[string]any)["id"] != pnAsha.String() ||
		chats[1].(map[string]any)["name"] != "Asha" || chats[0].(map[string]any)["type"] != "group" {
		t.Fatalf("chats: %d %v", code, out)
	}
	if code, out := call(t, nil, "GET", srv.URL+"/v1/chats?type=group", bearer(reader), nil); code != 200 || len(out["chats"].([]any)) != 1 {
		t.Fatalf("groups only: %d %v", code, out)
	}
	if code, _ := call(t, nil, "GET", srv.URL+"/v1/chats?type=nope", bearer(reader), nil); code != 400 {
		t.Fatalf("bad type: %d", code)
	}

	// Paging: the newest first page, then older ones, then new ones after.
	path := srv.URL + "/v1/chats/" + url.PathEscape(group1.String()) + "/messages"
	code, out = call(t, nil, "GET", path+"?limit=3", bearer(reader), nil)
	msgs := out["messages"].([]any)
	if code != 200 || len(msgs) != 3 || msgs[0].(map[string]any)["text"] != "message 2" || out["has_more"] != true ||
		out["chat"].(map[string]any)["type"] != "group" {
		t.Fatalf("messages: %d %v", code, out)
	}
	oldest := int(msgs[0].(map[string]any)["id"].(float64))
	_, out = call(t, nil, "GET", fmt.Sprintf("%s?limit=3&before=%d", path, oldest), bearer(reader), nil)
	if older := out["messages"].([]any); len(older) != 2 || older[0].(map[string]any)["text"] != "message 0" || out["has_more"] != false {
		t.Fatalf("older: %v", out)
	}
	newest := int(msgs[2].(map[string]any)["id"].(float64))
	if code, out := call(t, nil, "GET", fmt.Sprintf("%s?after=%d", path, newest), bearer(reader), nil); code != 200 || len(out["messages"].([]any)) != 0 {
		t.Fatalf("after: %d %v", code, out)
	}
	if code, _ := call(t, nil, "GET", path+"?after=1&before=2", bearer(reader), nil); code != 400 {
		t.Fatalf("before and after: %d", code)
	}

	// Sending to a group, then reading it back: digits are blanked in what the gateway sent.
	code, out = call(t, nil, "POST", srv.URL+"/v1/messages", bearer(reader), map[string]string{"to": group1.String(), "text": "deploy 4521 done"})
	if code != 200 || fake.last().To != group1.String() {
		t.Fatalf("send to group: %d %v", code, out)
	}
	_, out = call(t, nil, "GET", fmt.Sprintf("%s?after=%d", path, newest), bearer(reader), nil)
	sent := out["messages"].([]any)
	if len(sent) != 1 || sent[0].(map[string]any)["text"] != "deploy •••• done" || sent[0].(map[string]any)["from_me"] != true ||
		sent[0].(map[string]any)["via"] != "key reader" {
		t.Fatalf("sent message: %v", out)
	}
	// A hidden ID is a recipient too.
	if code, out := call(t, nil, "POST", srv.URL+"/v1/messages", bearer(reader), map[string]string{"to": "200000000000001@lid", "text": "hi"}); code != 200 || out["to"] != "200000000000001@lid" {
		t.Fatalf("send to a hidden ID: %d %v", code, out)
	}

	// Groups.
	code, out = call(t, nil, "GET", srv.URL+"/v1/groups", bearer(reader), nil)
	groups := out["groups"].([]any)
	if code != 200 || len(groups) != 2 || groups[0].(map[string]any)["name"] != "Team" || groups[0].(map[string]any)["last_text"] != "deploy •••• done" {
		t.Fatalf("groups: %d %v", code, out)
	}
	code, out = call(t, nil, "GET", srv.URL+"/v1/groups/"+group1.String(), bearer(reader), nil)
	if code != 200 || len(out["group"].(map[string]any)["members"].([]any)) != 1 {
		t.Fatalf("group: %d %v", code, out)
	}
	if code, out := call(t, nil, "GET", srv.URL+"/v1/groups/120363999@g.us", bearer(reader), nil); code != 404 {
		t.Fatalf("unknown group: %d %v", code, out)
	}
	if code, _ := call(t, nil, "GET", srv.URL+"/v1/groups/919876543210", bearer(reader), nil); code != 400 {
		t.Fatalf("not a group: %d", code)
	}

	// A key limited to some recipients sees and reads only those.
	limited := addKey(t, g, keyInput{Name: "limited", ChatsEnabled: &on, AllowedRecipients: []string{group1.String()}})
	if _, out := call(t, nil, "GET", srv.URL+"/v1/chats", bearer(limited), nil); len(out["chats"].([]any)) != 1 {
		t.Fatalf("limited chats: %v", out)
	}
	if _, out := call(t, nil, "GET", srv.URL+"/v1/groups", bearer(limited), nil); len(out["groups"].([]any)) != 1 {
		t.Fatalf("limited groups: %v", out)
	}
	if code, out := call(t, nil, "GET", srv.URL+"/v1/chats/919876543210/messages", bearer(limited), nil); code != 403 || out["code"] != "recipient_not_allowed" {
		t.Fatalf("limited read: %d %v", code, out)
	}

	// Reads are logged, but the same read again soon isn't.
	call(t, nil, "GET", path, bearer(reader), nil)
	call(t, nil, "GET", path, bearer(reader), nil)
	logs, _ := g.st.QueryLogs(logFilter{Kind: "read", Status: "ok", Query: group1.User})
	reads := 0
	for _, l := range logs {
		if l.Endpoint == "/v1/chats/{chat}/messages" {
			reads++
		}
	}
	if reads != 1 {
		t.Fatalf("read logs: %+v", logs)
	}
}

func TestAdminChats(t *testing.T) {
	g, fake, srv := newTestGateway(t)
	fake.groups = []groupSummary{{ID: group1.String(), Name: "Team", Participants: 4, CanSend: true}}
	c, admin := signIn(t, g, fake, srv)

	// The sign-in code was sent to the admin's chat, and kept there without its digits.
	code, out := call(t, c, "GET", srv.URL+"/admin/api/chats/919876543210/messages", nil, nil)
	items := out["items"].([]any)
	if code != 200 || len(items) != 1 || regexp.MustCompile(`[0-9]{6}`).MatchString(items[0].(map[string]any)["text"].(string)) ||
		items[0].(map[string]any)["via"] != "admin sign-in code" {
		t.Fatalf("admin's chat: %d %v", code, out)
	}
	if code, out := call(t, c, "GET", srv.URL+"/admin/api/chats", nil, nil); code != 200 || len(out["items"].([]any)) != 1 {
		t.Fatalf("chats: %d %v", code, out)
	}
	if code, out := call(t, c, "GET", srv.URL+"/admin/api/groups", nil, nil); code != 200 || len(out["items"].([]any)) != 1 {
		t.Fatalf("groups: %d %v", code, out)
	}
	if code, out := call(t, c, "GET", srv.URL+"/admin/api/groups/"+group1.String(), nil, nil); code != 200 || out["item"].(map[string]any)["name"] != "Team" {
		t.Fatalf("group: %d %v", code, out)
	}
	// Asking the phone for older messages needs a message to start from.
	if code, _ := call(t, c, "POST", srv.URL+"/admin/api/chats/"+group1.String()+"/older", admin, nil); code != 409 {
		t.Fatalf("older with nothing kept: %d", code)
	}
	if code, out := call(t, c, "POST", srv.URL+"/admin/api/chats/919876543210/older", admin, nil); code != 200 || len(fake.asked) != 1 {
		t.Fatalf("older: %d %v %v", code, out, fake.asked)
	}
	if code, _ := call(t, c, "POST", srv.URL+"/admin/api/chats/919876543210/older", nil, nil); code != 403 {
		t.Fatalf("older without the page's header: %d", code)
	}
	if code, _ := call(t, nil, "GET", srv.URL+"/admin/api/chats", nil, nil); code != 401 {
		t.Fatalf("chats signed out: %d", code)
	}

	// The key setting: off unless given, and an edit without it leaves it alone.
	code, out = call(t, c, "POST", srv.URL+"/admin/api/keys", admin, map[string]any{"name": "bot", "chats_enabled": true})
	id := out["item"].(map[string]any)["id"].(string)
	if code != 201 || out["item"].(map[string]any)["chats_enabled"] != true {
		t.Fatalf("create: %d %v", code, out)
	}
	if code, out := call(t, c, "PUT", srv.URL+"/admin/api/keys/"+id, admin, map[string]any{"name": "bot 2"}); code != 200 || out["item"].(map[string]any)["chats_enabled"] != true {
		t.Fatalf("edit without it: %d %v", code, out)
	}
	if code, out := call(t, c, "PUT", srv.URL+"/admin/api/keys/"+id, admin, map[string]any{"name": "bot", "chats_enabled": false}); code != 200 || out["item"].(map[string]any)["chats_enabled"] != false {
		t.Fatalf("turn off: %d %v", code, out)
	}
	if _, out := call(t, c, "GET", srv.URL+"/admin/api/events", nil, nil); !strings.Contains(fmt.Sprint(out["items"]), "older messages asked from the phone") {
		t.Fatalf("events: %v", out)
	}
}
