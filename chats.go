package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.mau.fi/whatsmeow/types"
)

// readLogEvery: a key reading the same chat (or list) again within this time isn't
// logged again, so an app that polls doesn't flood the log.
const readLogEvery = 10 * time.Minute

// olderBatch is how many older messages the admin page asks the phone for at a time.
const olderBatch = 50

var errGroupUnknown = errors.New("that group doesn't exist, or the gateway's account isn't in it")

// recordSent keeps a message the gateway sent in its chat. Every run of three or more
// digits is blanked, as in the log: apps send sign-in codes through the gateway, and
// keys that may read chats mustn't be able to read them back.
func (g *gateway) recordSent(to types.JID, msgID, text, via string) {
	if g.cfg.ChatRetentionDays <= 0 || msgID == "" {
		return
	}
	m := &chatMessage{Chat: to.String(), MessageID: msgID, TS: nowMs(), FromMe: true, Kind: "text", Text: maskDigits(text), Via: via}
	if n := g.wa.State().Number; n != "" {
		m.Sender = types.NewJID(n, types.DefaultUserServer).String()
	}
	if _, err := g.st.SaveChatMessage(m, "", to.Server == types.GroupServer, ""); err != nil {
		log.Printf("storing a sent message: %v", err)
	}
}

func intParam(r *http.Request, name string) (int64, error) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%s must be a whole number", name)
	}
	return n, nil
}

// waFailure turns a failure to ask WhatsApp something into an answer.
func waFailure(err error) apiError {
	switch {
	case errors.Is(err, errNotReady):
		return apiError{http.StatusServiceUnavailable, "whatsapp_unavailable", "WhatsApp isn't connected"}
	case errors.Is(err, errGroupUnknown):
		return apiError{http.StatusNotFound, "not_found", errGroupUnknown.Error()}
	}
	return apiError{http.StatusBadGateway, "whatsapp_failed", "WhatsApp failed: " + err.Error()}
}

// groupsWithChats lists the account's groups, each with its last message kept, the most
// recently active first.
func (g *gateway) groupsWithChats(ctx context.Context, refresh bool) ([]groupSummary, error) {
	groups, err := g.wa.JoinedGroups(ctx, refresh)
	if err != nil {
		return nil, err
	}
	if groups == nil {
		groups = []groupSummary{} // an empty list, not null
	}
	known, err := g.st.ListChats(chatFilter{Type: "group", WithAll: true, Limit: 500})
	if err != nil {
		return nil, err
	}
	byID := map[string]*chatSummary{}
	for _, c := range known {
		byID[c.ID] = c
	}
	for i := range groups {
		c := byID[groups[i].ID]
		if c != nil {
			groups[i].LastTS, groups[i].LastText, groups[i].LastSender = c.LastTS, c.LastText, c.LastSender
		}
		if g.cfg.ChatRetentionDays > 0 && groups[i].Name != "" && (c == nil || c.Name != groups[i].Name) {
			_ = g.st.SetChatName(groups[i].ID, groups[i].Name, true)
		}
	}
	sort.SliceStable(groups, func(i, j int) bool {
		if groups[i].LastTS != groups[j].LastTS {
			return groups[i].LastTS > groups[j].LastTS
		}
		return strings.ToLower(groups[i].Name) < strings.ToLower(groups[j].Name)
	})
	return groups, nil
}

// chatOrBare is a chat's summary, or a bare one for a chat with nothing kept yet.
func (g *gateway) chatOrBare(jid types.JID) (*chatSummary, error) {
	c, err := g.st.GetChat(jid.String())
	if err != nil || c != nil {
		return c, err
	}
	c = &chatSummary{ID: jid.String(), Type: "person"}
	switch jid.Server {
	case types.GroupServer:
		c.Type = "group"
	case types.DefaultUserServer:
		c.Number = jid.User
	}
	return c, nil
}

// ---- the API ----

// chatReader checks that a request may read chats. When it returns nil, it has answered.
func (g *gateway) chatReader(w http.ResponseWriter, r *http.Request, endpoint string) (*apiKey, *logEntry, time.Time) {
	start := time.Now()
	entry := &logEntry{TS: nowMs(), Kind: "read", Endpoint: endpoint, IP: clientIP(r)}
	key, ok := g.authenticate(w, r, entry, start, false)
	if !ok {
		return nil, nil, start
	}
	if !key.ChatsEnabled {
		g.reject(w, entry, start, apiError{http.StatusForbidden, "chats_not_allowed",
			"This API key isn't allowed to read chats or groups (an admin can turn that on for it)"}, false)
		return nil, nil, start
	}
	return key, entry, start
}

// readChat checks the chat in the path, and that the key may read it.
func (g *gateway) readChat(w http.ResponseWriter, key *apiKey, entry *logEntry, start time.Time, raw string, groupOnly bool) (types.JID, bool) {
	jid, err := normalizeRecipient(raw)
	if err == nil && groupOnly && jid.Server != types.GroupServer {
		err = fmt.Errorf("%q isn't a group ID (…@g.us)", raw)
	}
	if err != nil {
		entry.Recipient = truncateRunes(raw, 64)
		g.reject(w, entry, start, apiError{http.StatusBadRequest, "bad_recipient", err.Error()}, false)
		return jid, false
	}
	entry.Recipient = jid.String()
	if len(key.AllowedRecipients) > 0 && !contains(key.AllowedRecipients, entry.Recipient) {
		g.reject(w, entry, start, apiError{http.StatusForbidden, "recipient_not_allowed", "This API key can't read " + entry.Recipient}, false)
		return jid, false
	}
	return jid, true
}

// logRead logs a successful read, unless the same key read the same thing lately.
func (g *gateway) logRead(entry *logEntry, start time.Time, detail string) {
	k := entry.KeyID + "|" + entry.Endpoint + "|" + entry.Recipient
	if last, ok := g.readsLogged.Load(k); ok && time.Since(last.(time.Time)) < readLogEvery {
		return
	}
	g.readsLogged.Store(k, time.Now())
	entry.Status, entry.HTTPStatus, entry.Preview = "ok", http.StatusOK, detail
	entry.DurationMs = time.Since(start).Milliseconds()
	if _, err := g.st.InsertLog(entry); err != nil {
		log.Printf("writing the log: %v", err)
	}
}

// handleChats is GET /v1/chats: the chats with messages kept, the most recent first.
// ?type=person|group, ?q= part of a name or number, ?limit= (default 50, up to 500).
func (g *gateway) handleChats(w http.ResponseWriter, r *http.Request) {
	key, entry, start := g.chatReader(w, r, "/v1/chats")
	if key == nil {
		return
	}
	q := r.URL.Query()
	typ := q.Get("type")
	limit, err := intParam(r, "limit")
	if err == nil && typ != "" && typ != "person" && typ != "group" {
		err = errors.New("type is person or group")
	}
	if err != nil {
		g.reject(w, entry, start, apiError{http.StatusBadRequest, "bad_request", err.Error()}, false)
		return
	}
	if limit == 0 {
		limit = 50
	}
	chats, err := g.st.ListChats(chatFilter{Query: q.Get("q"), Type: typ, Only: key.AllowedRecipients, Limit: int(limit)})
	if err != nil {
		log.Printf("listing chats: %v", err)
		g.reject(w, entry, start, apiError{http.StatusInternalServerError, "internal", "Internal error"}, false)
		return
	}
	g.logRead(entry, start, fmt.Sprintf("listed %d chats", len(chats)))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "chats": chats,
		"recording_since": g.st.ChatsSince(), "retention_days": g.cfg.ChatRetentionDays})
}

// handleChatMessages is GET /v1/chats/{chat}/messages: a chat's messages, oldest first.
// ?limit= (default 50, up to 200); ?before=<id> for older ones; ?after=<id> for those
// stored since (to poll for new ones).
func (g *gateway) handleChatMessages(w http.ResponseWriter, r *http.Request) {
	key, entry, start := g.chatReader(w, r, "/v1/chats/{chat}/messages")
	if key == nil {
		return
	}
	jid, ok := g.readChat(w, key, entry, start, r.PathValue("chat"), false)
	if !ok {
		return
	}
	before, err1 := intParam(r, "before")
	after, err2 := intParam(r, "after")
	limit, err3 := intParam(r, "limit")
	if err := errors.Join(err1, err2, err3); err != nil || (before > 0 && after > 0) {
		msg := "use before or after, not both"
		if err != nil {
			msg = err.Error()
		}
		g.reject(w, entry, start, apiError{http.StatusBadRequest, "bad_request", msg}, false)
		return
	}
	if limit == 0 || limit > 200 {
		limit = 50
	}
	msgs, err := g.st.ChatMessages(jid.String(), before, after, int(limit))
	var chat *chatSummary
	if err == nil {
		chat, err = g.chatOrBare(jid)
	}
	if err != nil {
		log.Printf("reading a chat: %v", err)
		g.reject(w, entry, start, apiError{http.StatusInternalServerError, "internal", "Internal error"}, false)
		return
	}
	g.logRead(entry, start, fmt.Sprintf("read %d messages", len(msgs)))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "chat": chat, "messages": msgs, "has_more": len(msgs) == int(limit)})
}

// handleGroups is GET /v1/groups: every group the account is in.
func (g *gateway) handleGroups(w http.ResponseWriter, r *http.Request) {
	key, entry, start := g.chatReader(w, r, "/v1/groups")
	if key == nil {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	groups, err := g.groupsWithChats(ctx, false)
	if err != nil {
		g.reject(w, entry, start, waFailure(err), false)
		return
	}
	if len(key.AllowedRecipients) > 0 {
		kept := groups[:0]
		for _, gr := range groups {
			if contains(key.AllowedRecipients, gr.ID) {
				kept = append(kept, gr)
			}
		}
		groups = kept
	}
	g.logRead(entry, start, fmt.Sprintf("listed %d groups", len(groups)))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "groups": groups})
}

// handleGroup is GET /v1/groups/{group}: one group, with its members.
func (g *gateway) handleGroup(w http.ResponseWriter, r *http.Request) {
	key, entry, start := g.chatReader(w, r, "/v1/groups/{group}")
	if key == nil {
		return
	}
	jid, ok := g.readChat(w, key, entry, start, r.PathValue("group"), true)
	if !ok {
		return
	}
	group, err := g.groupDetails(r.Context(), jid)
	if err != nil {
		g.reject(w, entry, start, waFailure(err), false)
		return
	}
	g.logRead(entry, start, fmt.Sprintf("group with %d members", len(group.Members)))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "group": group})
}

func (g *gateway) groupDetails(ctx context.Context, jid types.JID) (*groupSummary, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	group, err := g.wa.GroupDetails(ctx, jid)
	if err != nil {
		return nil, err
	}
	if c, err := g.st.GetChat(jid.String()); err == nil && c != nil {
		group.LastTS, group.LastText, group.LastSender = c.LastTS, c.LastText, c.LastSender
	}
	return group, nil
}

// ---- the admin page ----

func (g *gateway) chatAdminRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /admin/api/chats", g.requireAdmin(g.adminChats))
	mux.HandleFunc("GET /admin/api/chats/{chat}/messages", g.requireAdmin(g.adminChatMessages))
	mux.HandleFunc("POST /admin/api/chats/{chat}/older", g.requireAdmin(g.adminAskOlder))
	mux.HandleFunc("GET /admin/api/groups", g.requireAdmin(g.adminGroups))
	mux.HandleFunc("GET /admin/api/groups/{group}", g.requireAdmin(g.adminGroup))
}

func adminFail(w http.ResponseWriter, e apiError) {
	writeJSON(w, e.status, map[string]string{"error": e.msg})
}

func (g *gateway) adminChats(w http.ResponseWriter, r *http.Request) {
	limit, _ := intParam(r, "limit")
	chats, err := g.st.ListChats(chatFilter{Query: r.URL.Query().Get("q"), Type: r.URL.Query().Get("type"), Limit: int(limit)})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": chats, "recording_since": g.st.ChatsSince(),
		"retention_days": g.cfg.ChatRetentionDays})
}

func (g *gateway) adminChatMessages(w http.ResponseWriter, r *http.Request) {
	jid, err := normalizeRecipient(r.PathValue("chat"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	before, _ := intParam(r, "before")
	after, _ := intParam(r, "after")
	limit, _ := intParam(r, "limit")
	if limit == 0 || limit > 200 {
		limit = 50
	}
	msgs, err := g.st.ChatMessages(jid.String(), before, after, int(limit))
	var chat *chatSummary
	if err == nil {
		chat, err = g.chatOrBare(jid)
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"chat": chat, "items": msgs, "has_more": len(msgs) == int(limit)})
}

// adminAskOlder asks the phone for the messages before the oldest one kept in a chat.
func (g *gateway) adminAskOlder(w http.ResponseWriter, r *http.Request) {
	jid, err := normalizeRecipient(r.PathValue("chat"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	oldest, err := g.st.OldestChatMessage(jid.String())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if oldest == nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "No message of this chat is kept yet. The phone can only be asked for messages older than one the gateway has."})
		return
	}
	waChat := jid
	if c, _ := g.st.GetChat(jid.String()); c != nil && c.waJID != "" {
		if parsed, err := types.ParseJID(c.waJID); err == nil {
			waChat = parsed
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if err := g.wa.RequestOlder(ctx, waChat, oldest, olderBatch); err != nil {
		adminFail(w, waFailure(err))
		return
	}
	g.st.AddEvent(clientIP(r), "older messages asked from the phone", jid.String())
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "requested": olderBatch})
}

func (g *gateway) adminGroups(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	groups, err := g.groupsWithChats(ctx, r.URL.Query().Get("refresh") == "1")
	if err != nil {
		adminFail(w, waFailure(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": groups})
}

func (g *gateway) adminGroup(w http.ResponseWriter, r *http.Request) {
	jid, err := normalizeRecipient(r.PathValue("group"))
	if err != nil || jid.Server != types.GroupServer {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Not a group ID (…@g.us)"})
		return
	}
	group, err := g.groupDetails(r.Context(), jid)
	if err != nil {
		adminFail(w, waFailure(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"item": group})
}
