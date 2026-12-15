package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/mdp/qrterminal/v3"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
	_ "modernc.org/sqlite"
)

var errNotReady = errors.New("WhatsApp isn't connected")

// WAState is what the admin page and the status calls show.
type WAState struct {
	Connected bool   `json:"connected"`
	LoggedIn  bool   `json:"logged_in"`
	Number    string `json:"number"`
	Since     int64  `json:"since"`
	LastError string `json:"last_error"`
}

// Sender sends WhatsApp messages and lists groups: the real client, or a fake for tests.
type Sender interface {
	Send(ctx context.Context, to types.JID, text string) (string, error)
	State() WAState
	Close()
	JoinedGroups(ctx context.Context, refresh bool) ([]groupSummary, error)
	GroupDetails(ctx context.Context, jid types.JID) (*groupSummary, error)
	RequestOlder(ctx context.Context, waChat types.JID, oldest *chatMessage, count int) error
}

func sqliteDSN(path string) string {
	return "file:" + path + "?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"
}

func openSessionStore(ctx context.Context, path string) (*sqlstore.Container, error) {
	return sqlstore.New(ctx, "sqlite", sqliteDSN(path), waLog.Stdout("DB", "WARN", false))
}

type whatsApp struct {
	client    *whatsmeow.Client
	container *sqlstore.Container
	stop      chan struct{}
	rec       *store // where the messages it sees go; nil when chats aren't kept

	mu        sync.Mutex
	since     int64
	lastError string

	groupsMu    sync.Mutex
	groups      []groupSummary
	groupsAt    time.Time
	namedGroups sync.Map // group ID → true, once its name is known or being looked up
	groupAdmins sync.Map // group ID → its members as last asked, for deletions by admins (deleteIfAdmin)
}

func newWhatsApp(ctx context.Context, path string, rec *store) (*whatsApp, error) {
	container, err := openSessionStore(ctx, path)
	if err != nil {
		return nil, err
	}
	device, err := container.GetFirstDevice(ctx)
	if err != nil {
		container.Close()
		return nil, err
	}
	w := &whatsApp{container: container, stop: make(chan struct{}), since: nowMs(), rec: rec}
	w.client = whatsmeow.NewClient(device, waLog.Stdout("WA", "WARN", false))
	w.client.AddEventHandler(w.onEvent)
	if w.client.Store.ID == nil {
		w.note("not linked to a WhatsApp account: stop the service and run `whatsapp-gateway pair`")
		return w, nil
	}
	go w.connectLoop()
	return w, nil
}

// connectLoop makes the first connection, retrying; whatsmeow reconnects by
// itself after that.
func (w *whatsApp) connectLoop() {
	delay := 2 * time.Second
	for {
		err := w.client.Connect()
		if err == nil || errors.Is(err, whatsmeow.ErrAlreadyConnected) {
			return
		}
		w.note("connecting failed: " + err.Error())
		select {
		case <-w.stop:
			return
		case <-time.After(delay):
		}
		if delay < time.Minute {
			delay *= 2
		}
	}
}

func (w *whatsApp) note(msg string) {
	w.mu.Lock()
	w.lastError, w.since = msg, nowMs()
	w.mu.Unlock()
	if msg != "" {
		log.Printf("whatsapp: %s", msg)
	}
}

func (w *whatsApp) onEvent(evt any) {
	switch e := evt.(type) {
	case *events.Connected:
		w.note("")
		log.Print("whatsapp: connected")
	case *events.Disconnected:
		w.note("disconnected; reconnecting")
	case *events.LoggedOut:
		w.note(fmt.Sprintf("logged out by WhatsApp (%v): link the account again with `whatsapp-gateway pair`", e.Reason))
	case *events.StreamReplaced:
		w.note("another copy of this session connected, so this one stopped: only one may run")
	case *events.TemporaryBan:
		w.note(fmt.Sprint("temporarily banned by WhatsApp: ", e))
	case *events.Message:
		w.record(e, "")
	case *events.HistorySync:
		w.onHistorySync(e)
	case *events.GroupInfo:
		if e.Name != nil && w.rec != nil {
			_ = w.rec.SetChatName(e.JID.String(), e.Name.Name, true)
		}
	case *events.JoinedGroup:
		if w.rec != nil {
			_ = w.rec.SetChatName(e.JID.String(), e.Name, true)
		}
	}
}

func (w *whatsApp) waitReady(ctx context.Context, max time.Duration) error {
	deadline := time.Now().Add(max)
	for !w.client.IsLoggedIn() {
		if w.client.Store.ID == nil {
			return errors.New("WhatsApp isn't linked to an account")
		}
		if time.Now().After(deadline) {
			return errNotReady
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	return nil
}

func (w *whatsApp) Send(ctx context.Context, to types.JID, text string) (string, error) {
	if err := w.waitReady(ctx, 10*time.Second); err != nil {
		return "", err
	}
	resp, err := w.client.SendMessage(ctx, to, &waE2E.Message{Conversation: proto.String(text)})
	if err != nil {
		return "", err
	}
	return string(resp.ID), nil
}

func (w *whatsApp) State() WAState {
	s := WAState{Connected: w.client.IsConnected(), LoggedIn: w.client.IsLoggedIn()}
	if id := w.client.Store.ID; id != nil {
		s.Number = id.User
	}
	w.mu.Lock()
	s.Since, s.LastError = w.since, w.lastError
	w.mu.Unlock()
	return s
}

func (w *whatsApp) Close() {
	close(w.stop)
	w.client.Disconnect()
	w.container.Close()
}

// pair links this gateway to a phone by QR code, in the terminal.
func pair(cfg config) error {
	ctx := context.Background()
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return err
	}
	container, err := openSessionStore(ctx, filepath.Join(cfg.DataDir, "session.db"))
	if err != nil {
		return err
	}
	defer container.Close()
	device, err := container.GetFirstDevice(ctx)
	if err != nil {
		return err
	}
	if device.ID != nil {
		return fmt.Errorf("already linked to %s; to link another phone, stop the service and move session.db away first", device.ID.User)
	}
	fmt.Println("Stop whatsapp-gateway.service before linking: two copies of one session knock each other off.")
	client := whatsmeow.NewClient(device, waLog.Stdout("WA", "WARN", true))
	qr, err := client.GetQRChannel(ctx)
	if err != nil {
		return err
	}
	if err := client.Connect(); err != nil {
		return err
	}
	defer client.Disconnect()
	fmt.Println("On the phone: WhatsApp → Settings → Linked devices → Link a device, then scan:")
	for item := range qr {
		switch item.Event {
		case "code":
			qrterminal.GenerateHalfBlock(item.Code, qrterminal.L, os.Stdout)
		case "success":
			fmt.Println("Linked. Giving WhatsApp a few seconds to finish…")
			time.Sleep(10 * time.Second)
			fmt.Println("Done. Start the service again: sudo systemctl start whatsapp-gateway")
			return nil
		default:
			return fmt.Errorf("linking stopped: %s", item.Event)
		}
	}
	return errors.New("linking stopped")
}

// fakeSender stands in for WhatsApp in tests and with WA_FAKE=1. A number
// ending in 0000 fails, to test failures.
type fakeSender struct {
	mu     sync.Mutex
	sent   []fakeMessage
	groups []groupSummary
	asked  []string // the chats RequestOlder was called for
}

type fakeMessage struct{ To, Text string }

func newFakeSender() *fakeSender { return &fakeSender{} }

func (f *fakeSender) Send(_ context.Context, to types.JID, text string) (string, error) {
	if strings.HasSuffix(to.User, "0000") {
		return "", errors.New("fake failure")
	}
	f.mu.Lock()
	f.sent = append(f.sent, fakeMessage{To: to.String(), Text: text})
	f.mu.Unlock()
	return "FAKE" + strings.ToUpper(randomHex(8)), nil
}

func (f *fakeSender) State() WAState {
	return WAState{Connected: true, LoggedIn: true, Number: "910000000001", Since: nowMs()}
}

func (f *fakeSender) Close() {}

func (f *fakeSender) JoinedGroups(context.Context, bool) ([]groupSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]groupSummary(nil), f.groups...), nil
}

func (f *fakeSender) GroupDetails(_ context.Context, jid types.JID) (*groupSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, g := range f.groups {
		if g.ID == jid.String() {
			g.Members = []groupMember{{ID: "919876543210@s.whatsapp.net", Number: "919876543210", Name: "Asha", Admin: true}}
			return &g, nil
		}
	}
	return nil, errGroupUnknown
}

func (f *fakeSender) RequestOlder(_ context.Context, waChat types.JID, _ *chatMessage, _ int) error {
	f.mu.Lock()
	f.asked = append(f.asked, waChat.String())
	f.mu.Unlock()
	return nil
}

func (f *fakeSender) last() fakeMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sent) == 0 {
		return fakeMessage{}
	}
	return f.sent[len(f.sent)-1]
}
