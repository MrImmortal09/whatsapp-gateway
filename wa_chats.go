package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// groupSummary is a group the gateway's account is in, as the admin page and the API show it.
type groupSummary struct {
	ID           string        `json:"id"`
	Name         string        `json:"name"`
	Topic        string        `json:"topic"`
	Participants int           `json:"participants"`
	IsAdmin      bool          `json:"is_admin"`      // the gateway's account is an admin there
	AnnounceOnly bool          `json:"announce_only"` // only admins may send
	CanSend      bool          `json:"can_send"`
	Community    bool          `json:"community"` // a community itself: its members write in its groups
	CommunityID  string        `json:"community_id,omitempty"`
	Created      int64         `json:"created"`
	LastTS       int64         `json:"last_ts"`
	LastText     string        `json:"last_text"`
	LastSender   string        `json:"last_sender"`
	Members      []groupMember `json:"members,omitempty"`
}

type groupMember struct {
	ID         string `json:"id"`
	Number     string `json:"number,omitempty"`
	Name       string `json:"name"`
	Admin      bool   `json:"admin"`
	SuperAdmin bool   `json:"super_admin"`
}

// describeMessage turns a WhatsApp message into what a chat shows: its kind, its text
// (the body or a caption) and a note on its media. skip is true for a message with
// nothing to show: a reaction, a vote, keys for a group, and other protocol messages.
func describeMessage(m *waE2E.Message) (kind, text, media string, skip bool) {
	if m == nil {
		return "", "", "", true
	}
	switch {
	case m.GetConversation() != "":
		return "text", m.GetConversation(), "", false
	case m.GetExtendedTextMessage() != nil:
		return "text", m.GetExtendedTextMessage().GetText(), "", false
	case m.GetImageMessage() != nil:
		return "image", m.GetImageMessage().GetCaption(), "", false
	case m.GetVideoMessage() != nil:
		v := m.GetVideoMessage()
		if v.GetGifPlayback() {
			return "gif", v.GetCaption(), "", false
		}
		return "video", v.GetCaption(), clock(v.GetSeconds()), false
	case m.GetPtvMessage() != nil:
		return "video", "", "video note " + clock(m.GetPtvMessage().GetSeconds()), false
	case m.GetAudioMessage() != nil:
		a := m.GetAudioMessage()
		if a.GetPTT() {
			return "voice", "", clock(a.GetSeconds()), false
		}
		return "audio", "", clock(a.GetSeconds()), false
	case m.GetDocumentMessage() != nil:
		d := m.GetDocumentMessage()
		name := d.GetFileName()
		if name == "" {
			name = d.GetTitle()
		}
		return "document", d.GetCaption(), name, false
	case m.GetStickerMessage() != nil:
		return "sticker", "", "", false
	case m.GetLocationMessage() != nil:
		l := m.GetLocationMessage()
		return "location", strings.TrimSpace(l.GetName() + " " + l.GetAddress()),
			fmt.Sprintf("%.5f, %.5f", l.GetDegreesLatitude(), l.GetDegreesLongitude()), false
	case m.GetLiveLocationMessage() != nil:
		l := m.GetLiveLocationMessage()
		return "location", l.GetCaption(), fmt.Sprintf("live, %.5f, %.5f", l.GetDegreesLatitude(), l.GetDegreesLongitude()), false
	case m.GetContactMessage() != nil:
		return "contact", m.GetContactMessage().GetDisplayName(), "", false
	case m.GetContactsArrayMessage() != nil:
		c := m.GetContactsArrayMessage()
		return "contact", c.GetDisplayName(), fmt.Sprintf("%d contacts", len(c.GetContacts())), false
	case m.GetEventMessage() != nil:
		return "event", m.GetEventMessage().GetName(), "", false
	case m.GetGroupInviteMessage() != nil:
		gi := m.GetGroupInviteMessage()
		return "invite", gi.GetCaption(), gi.GetGroupName(), false
	}
	for _, p := range []*waE2E.PollCreationMessage{m.GetPollCreationMessage(), m.GetPollCreationMessageV2(),
		m.GetPollCreationMessageV3(), m.GetPollCreationMessageV4().GetMessage().GetPollCreationMessage(),
		m.GetPollCreationMessageV5(), m.GetPollCreationMessageV6()} {
		if p != nil {
			var opts []string
			for _, o := range p.GetOptions() {
				opts = append(opts, o.GetOptionName())
			}
			return "poll", p.GetName(), strings.Join(opts, " / "), false
		}
	}
	// Anything else: show that a message came, unless all it carries is plumbing.
	other := ""
	m.ProtoReflect().Range(func(fd protoreflect.FieldDescriptor, _ protoreflect.Value) bool {
		if !plumbing[string(fd.Name())] {
			other = humanField(string(fd.Name()))
			return false
		}
		return true
	})
	if other == "" {
		return "", "", "", true
	}
	return "other", "", other, false
}

// plumbing lists the parts of a message (by their field names in WhatsApp's protobuf)
// that aren't anything to show.
var plumbing = map[string]bool{
	"senderKeyDistributionMessage": true, "fastRatchetKeySenderKeyDistributionMessage": true,
	"messageContextInfo": true, "protocolMessage": true, "reactionMessage": true, "encReactionMessage": true,
	"pollUpdateMessage": true, "keepInChatMessage": true, "pinInChatMessage": true,
	"encEventResponseMessage": true, "albumMessage": true, "stickerSyncRmrMessage": true,
	"call": true, "secretEncryptedMessage": true, "botInvokeMessage": true, "editedMessage": true,
	"pollResultSnapshotMessage": true, "messageHistoryBundle": true, "messageHistoryNotice": true,
}

// humanField turns a field name like "productMessage" into "product".
func humanField(name string) string {
	name = strings.TrimSuffix(name, "Message")
	var b strings.Builder
	for i, r := range name {
		if r >= 'A' && r <= 'Z' {
			if i > 0 {
				b.WriteByte(' ')
			}
			r += 'a' - 'A'
		}
		b.WriteRune(r)
	}
	return b.String()
}

func clock(seconds uint32) string {
	if seconds == 0 {
		return ""
	}
	return fmt.Sprintf("%d:%02d", seconds/60, seconds%60)
}

// quoteOf is the start of the message a message replies to, if it does.
func quoteOf(m *waE2E.Message) string {
	var ci *waE2E.ContextInfo
	for _, c := range []*waE2E.ContextInfo{m.GetExtendedTextMessage().GetContextInfo(), m.GetImageMessage().GetContextInfo(),
		m.GetVideoMessage().GetContextInfo(), m.GetAudioMessage().GetContextInfo(), m.GetDocumentMessage().GetContextInfo(),
		m.GetStickerMessage().GetContextInfo(), m.GetLocationMessage().GetContextInfo(), m.GetContactMessage().GetContextInfo(),
		m.GetPollCreationMessageV3().GetContextInfo()} {
		if c != nil {
			ci = c
			break
		}
	}
	if ci.GetStanzaID() == "" || ci.GetQuotedMessage() == nil {
		return ""
	}
	kind, text, media, _ := describeMessage(ci.GetQuotedMessage())
	return previewOf(&chatMessage{Kind: kind, Text: text, Media: media})
}

// chatParty resolves an address (often a hidden …@lid) to a phone number and a name.
type chatParty interface {
	phoneFor(ctx context.Context, jid, alt types.JID) types.JID
	nameFor(ctx context.Context, jids ...types.JID) string
}

type recordAction int

const (
	recordNothing recordAction = iota
	recordNew
	recordEdit
	recordDelete
)

// chatEntry is what one WhatsApp message means for the stored chats.
type chatEntry struct {
	action   recordAction
	msg      chatMessage
	target   string   // the message an edit or a deletion is about
	by       []string // who an edit or a deletion comes from, in every form known (number, hidden ID); none when it's from me
	chatName string
	isGroup  bool
	waChat   string
}

// entryFromEvent works out where a message belongs, who sent it and what it says.
func entryFromEvent(ctx context.Context, evt *events.Message, me types.JID, who chatParty) chatEntry {
	info := evt.Info
	chat := info.Chat.ToNonAD()
	var e chatEntry
	switch chat.Server {
	case types.GroupServer:
		e.isGroup = true
	case types.DefaultUserServer, types.HiddenUserServer:
		alt := info.SenderAlt
		if info.IsFromMe {
			alt = info.RecipientAlt
		}
		chat = who.phoneFor(ctx, chat, alt)
	case types.BroadcastServer:
		// Status updates and our own broadcasts aren't chats; a broadcast list's message
		// shows in the chat with its sender, as on the phone.
		if chat == types.StatusBroadcastJID || info.IsFromMe {
			return e
		}
		chat = who.phoneFor(ctx, info.Sender, info.SenderAlt)
	default: // channels and the rest
		return e
	}
	e.waChat = info.Chat.ToNonAD().String()
	m := chatMessage{Chat: chat.String(), MessageID: string(info.ID), TS: info.Timestamp.UnixMilli(), FromMe: info.IsFromMe}
	if info.IsFromMe {
		if !me.IsEmpty() {
			m.Sender = me.ToNonAD().String()
		}
	} else {
		sender := who.phoneFor(ctx, info.Sender, info.SenderAlt)
		m.Sender = sender.String()
		for _, j := range []types.JID{sender, info.Sender.ToNonAD(), info.SenderAlt.ToNonAD()} {
			if id := j.String(); !j.IsEmpty() && !contains(e.by, id) {
				e.by = append(e.by, id)
			}
		}
		m.SenderName = who.nameFor(ctx, sender, info.Sender.ToNonAD())
		if m.SenderName == "" {
			m.SenderName = info.PushName
		}
		if !e.isGroup {
			e.chatName = m.SenderName
		}
	}
	if !e.isGroup && e.chatName == "" {
		e.chatName = who.nameFor(ctx, chat, info.Chat.ToNonAD())
	}

	if pm := evt.Message.GetProtocolMessage(); pm != nil {
		switch pm.GetType() {
		case waE2E.ProtocolMessage_MESSAGE_EDIT:
			kind, text, media, skip := describeMessage(pm.GetEditedMessage())
			if !skip {
				m.Kind, m.Text, m.Media = kind, text, media
				e.action, e.target = recordEdit, pm.GetKey().GetID()
			}
		case waE2E.ProtocolMessage_REVOKE:
			e.action, e.target = recordDelete, pm.GetKey().GetID()
		}
		e.msg = m
		return e
	}
	kind, text, media, skip := describeMessage(evt.Message)
	if skip {
		return e
	}
	m.Kind, m.Text, m.Media, m.Quote = kind, text, media, quoteOf(evt.Message)
	e.action, e.msg = recordNew, m
	return e
}

// author is who an edit or a deletion of e comes from.
func (e chatEntry) author() author {
	return author{fromMe: e.msg.FromMe, ids: e.by, inGroup: e.isGroup}
}

// errNotAuthor: a deletion in a group, of a message someone else sent. Only a group
// admin may do that, which the caller has to ask WhatsApp about.
var errNotAuthor = errors.New("the deletion isn't from the message's sender")

// saveEntry stores what entryFromEvent worked out. It reports a new message.
//
// An edit or a deletion only counts from whoever sent the message: WhatsApp's own apps
// check that, and without it anyone in a group could rewrite or blank what the gateway
// keeps of the others' messages (and of the gateway's own), which apps then read as theirs.
func saveEntry(st *store, e chatEntry) (bool, error) {
	switch e.action {
	case recordNew:
		return st.SaveChatMessage(&e.msg, e.chatName, e.isGroup, e.waChat)
	case recordEdit:
		if err := st.EditChatMessage(e.msg.Chat, e.target, e.msg.Kind, e.msg.Text, e.msg.Media, e.author()); err != nil && !errors.Is(err, errNotFound) {
			return false, err
		}
	case recordDelete:
		err := st.DeleteChatMessage(e.msg.Chat, e.target, e.author())
		if errors.Is(err, errNotFound) {
			if e.isGroup && st.HasChatMessage(e.msg.Chat, e.target) {
				return false, errNotAuthor
			}
			return false, nil
		}
		return false, err
	}
	return false, nil
}

// isGroupAdmin reports whether any of ids (numbers or hidden IDs, as chat IDs) is an
// admin of the group.
func isGroupAdmin(gi *types.GroupInfo, ids []string) bool {
	for _, p := range gi.Participants {
		if !p.IsAdmin && !p.IsSuperAdmin {
			continue
		}
		for _, j := range []types.JID{p.JID, p.PhoneNumber, p.LID} {
			if !j.IsEmpty() && contains(ids, j.ToNonAD().String()) {
				return true
			}
		}
	}
	return false
}

// ---- the real client's side ----

func (w *whatsApp) phoneFor(ctx context.Context, jid, alt types.JID) types.JID {
	jid = jid.ToNonAD()
	if jid.Server != types.HiddenUserServer {
		return jid
	}
	if alt.Server == types.DefaultUserServer {
		return alt.ToNonAD()
	}
	if pn, err := w.client.Store.LIDs.GetPNForLID(ctx, jid); err == nil && !pn.IsEmpty() {
		return pn.ToNonAD()
	}
	return jid
}

func (w *whatsApp) nameFor(ctx context.Context, jids ...types.JID) string {
	for _, j := range jids {
		if j.IsEmpty() {
			continue
		}
		c, err := w.client.Store.Contacts.GetContact(ctx, j)
		if err != nil || !c.Found {
			continue
		}
		for _, n := range []string{c.FullName, c.FirstName, c.BusinessName, c.PushName} {
			if n != "" {
				return n
			}
		}
	}
	return ""
}

func (w *whatsApp) me() types.JID {
	if id := w.client.Store.ID; id != nil {
		return id.ToNonAD()
	}
	return types.JID{}
}

// record stores a message the client saw, unless chats aren't kept.
func (w *whatsApp) record(evt *events.Message, chatName string) {
	if w.rec == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	e := entryFromEvent(ctx, evt, w.me(), w)
	if e.action == recordNothing {
		return
	}
	if e.isGroup && chatName == "" {
		w.learnGroupName(e.msg.Chat)
	}
	if chatName != "" {
		e.chatName = chatName
	}
	if _, err := saveEntry(w.rec, e); errors.Is(err, errNotAuthor) {
		w.deleteIfAdmin(e)
	} else if err != nil {
		log.Printf("storing a chat message: %v", err)
	}
}

// deleteIfAdmin handles a deletion, in a group, of a message someone else sent: it
// stands only if whoever sent it is an admin of the group, which is asked of WhatsApp in
// the background (at most once a minute a group).
func (w *whatsApp) deleteIfAdmin(e chatEntry) {
	ids := e.by
	if e.msg.FromMe {
		ids = nil
		for _, j := range []types.JID{w.me(), w.client.Store.LID.ToNonAD()} {
			if !j.IsEmpty() {
				ids = append(ids, j.String())
			}
		}
	}
	chat, err := types.ParseJID(e.msg.Chat)
	if err != nil || len(ids) == 0 {
		return
	}
	go func() {
		type cached struct {
			info *types.GroupInfo
			at   time.Time
		}
		var info *types.GroupInfo
		if c, ok := w.groupAdmins.Load(e.msg.Chat); ok && time.Since(c.(cached).at) < time.Minute {
			info = c.(cached).info
		} else {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if info, err = w.client.GetGroupInfo(ctx, chat); err != nil {
				return // not known to be an admin: the message stays
			}
			w.groupAdmins.Store(e.msg.Chat, cached{info, time.Now()})
		}
		if !isGroupAdmin(info, ids) {
			return
		}
		if err := w.rec.DeleteChatMessageAsAdmin(e.msg.Chat, e.target); err != nil && !errors.Is(err, errNotFound) {
			log.Printf("storing an admin's deletion: %v", err)
		}
	}()
}

// learnGroupName looks a group's name up once, in the background, the first time a
// message comes from it.
func (w *whatsApp) learnGroupName(jid string) {
	if _, seen := w.namedGroups.LoadOrStore(jid, true); seen {
		return
	}
	go func() {
		g, err := types.ParseJID(jid)
		if err != nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		info, err := w.client.GetGroupInfo(ctx, g)
		if err != nil {
			w.namedGroups.Delete(jid)
			return
		}
		if err := w.rec.SetChatName(jid, info.Name, true); err != nil {
			log.Printf("naming a group: %v", err)
		}
	}()
}

// onHistorySync stores the messages the phone sends: older messages it was asked for,
// or a chat's history when the account is linked again.
func (w *whatsApp) onHistorySync(h *events.HistorySync) {
	if w.rec == nil || h.Data == nil {
		return
	}
	stored := 0
	for _, conv := range h.Data.GetConversations() {
		chat, err := types.ParseJID(conv.GetID())
		if err != nil {
			continue
		}
		name := ""
		if chat.Server == types.GroupServer {
			name = conv.GetName()
		}
		for _, hm := range conv.GetMessages() {
			evt, err := w.client.ParseWebMessage(chat, hm.GetMessage())
			if err != nil || evt.Message == nil {
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			e := entryFromEvent(ctx, evt, w.me(), w)
			cancel()
			if name != "" {
				e.chatName = name
			}
			if isNew, err := saveEntry(w.rec, e); err != nil && !errors.Is(err, errNotAuthor) {
				log.Printf("storing a message from the phone's history: %v", err)
			} else if isNew {
				stored++
			}
		}
	}
	log.Printf("whatsapp: history from the phone (%s): %d conversations, %d new messages",
		h.Data.GetSyncType(), len(h.Data.GetConversations()), stored)
}

// summarizeGroup describes a group for the admin page and the API.
func summarizeGroup(gi *types.GroupInfo, me, myLID types.JID, names map[types.JID]string) groupSummary {
	g := groupSummary{ID: gi.JID.String(), Name: gi.Name, Topic: gi.Topic, Participants: gi.ParticipantCount,
		AnnounceOnly: gi.IsAnnounce, Community: gi.IsParent}
	if !gi.GroupCreated.IsZero() {
		g.Created = gi.GroupCreated.UnixMilli()
	}
	if !gi.LinkedParentJID.IsEmpty() {
		g.CommunityID = gi.LinkedParentJID.String()
	}
	if n := len(gi.Participants); n > g.Participants {
		g.Participants = n
	}
	for _, p := range gi.Participants {
		mine := (!me.IsEmpty() && (p.JID.User == me.User && p.JID.Server == me.Server || p.PhoneNumber.User == me.User)) ||
			(!myLID.IsEmpty() && (p.JID.User == myLID.User && p.JID.Server == myLID.Server || p.LID.User == myLID.User))
		if mine && (p.IsAdmin || p.IsSuperAdmin) {
			g.IsAdmin = true
		}
		if names == nil {
			continue
		}
		pn := p.PhoneNumber
		if pn.IsEmpty() && p.JID.Server == types.DefaultUserServer {
			pn = p.JID
		}
		m := groupMember{ID: p.JID.ToNonAD().String(), Admin: p.IsAdmin || p.IsSuperAdmin, SuperAdmin: p.IsSuperAdmin}
		if !pn.IsEmpty() {
			m.ID, m.Number = pn.ToNonAD().String(), pn.User
			m.Name = names[pn.ToNonAD()]
		}
		if m.Name == "" && !p.LID.IsEmpty() {
			m.Name = names[p.LID.ToNonAD()]
		}
		if m.Name == "" {
			m.Name = p.DisplayName
		}
		if mine {
			m.Name = "You (the gateway's number)"
		}
		g.Members = append(g.Members, m)
	}
	if g.Members != nil {
		sort.SliceStable(g.Members, func(i, j int) bool {
			if g.Members[i].Admin != g.Members[j].Admin {
				return g.Members[i].Admin
			}
			return strings.ToLower(g.Members[i].Name) < strings.ToLower(g.Members[j].Name)
		})
	}
	g.CanSend = !g.Community && (!g.AnnounceOnly || g.IsAdmin)
	return g
}

// JoinedGroups lists the groups the account is in, asking WhatsApp at most every two
// minutes unless refresh is set.
func (w *whatsApp) JoinedGroups(ctx context.Context, refresh bool) ([]groupSummary, error) {
	w.groupsMu.Lock()
	defer w.groupsMu.Unlock()
	if !refresh && w.groups != nil && time.Since(w.groupsAt) < 2*time.Minute {
		return append([]groupSummary(nil), w.groups...), nil
	}
	if err := w.waitReady(ctx, 5*time.Second); err != nil {
		return nil, err
	}
	infos, err := w.client.GetJoinedGroups(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]groupSummary, 0, len(infos))
	for _, gi := range infos {
		out = append(out, summarizeGroup(gi, w.me(), w.client.Store.LID, nil))
		w.namedGroups.Store(gi.JID.String(), true)
	}
	w.groups, w.groupsAt = out, time.Now()
	return append([]groupSummary(nil), out...), nil
}

// GroupDetails describes one group with its members.
func (w *whatsApp) GroupDetails(ctx context.Context, jid types.JID) (*groupSummary, error) {
	if err := w.waitReady(ctx, 5*time.Second); err != nil {
		return nil, err
	}
	gi, err := w.client.GetGroupInfo(ctx, jid)
	if errors.Is(err, whatsmeow.ErrGroupNotFound) || errors.Is(err, whatsmeow.ErrNotInGroup) {
		return nil, errGroupUnknown
	} else if err != nil {
		return nil, err
	}
	names := map[types.JID]string{}
	if all, err := w.client.Store.Contacts.GetAllContacts(ctx); err == nil {
		for j, c := range all {
			for _, n := range []string{c.FullName, c.FirstName, c.BusinessName, c.PushName} {
				if n != "" {
					names[j.ToNonAD()] = n
					break
				}
			}
		}
	}
	g := summarizeGroup(gi, w.me(), w.client.Store.LID, names)
	return &g, nil
}

// RequestOlder asks the phone for up to count messages older than the oldest one kept
// in a chat. They come later, as a history sync, if the phone is online.
func (w *whatsApp) RequestOlder(ctx context.Context, waChat types.JID, oldest *chatMessage, count int) error {
	if err := w.waitReady(ctx, 5*time.Second); err != nil {
		return err
	}
	info := types.MessageInfo{
		MessageSource: types.MessageSource{Chat: waChat, IsFromMe: oldest.FromMe, IsGroup: waChat.Server == types.GroupServer},
		ID:            types.MessageID(oldest.MessageID),
		Timestamp:     time.UnixMilli(oldest.TS),
	}
	_, err := w.client.SendPeerMessage(ctx, w.client.BuildHistorySyncRequest(&info, count))
	return err
}
