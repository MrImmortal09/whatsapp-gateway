// Command whatsapp-gateway sends WhatsApp messages for other apps through one
// linked WhatsApp account (whatsmeow), and lets them read its chats and groups.
// Each app has its own API key, which can be limited to some addresses and
// recipients and has hourly limits. An admin page shows every key's requests,
// creates, edits and deletes keys, and shows the account's chats and groups.
package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
)

const version = "1.3.1"

const usage = `whatsapp-gateway: send WhatsApp messages for other apps, one API key per app.

  whatsapp-gateway serve            run the server (the default)
  whatsapp-gateway pair             link a phone (stop the service first)
  whatsapp-gateway keys list
  whatsapp-gateway keys create --name NAME [--ips A,B] [--recipients X,Y] [--hourly N] [--per-recipient N] [--calls N] [--chats] [--note TEXT]
  whatsapp-gateway keys import --name NAME --sha256 HEX [the same options]
  whatsapp-gateway keys delete ID
  whatsapp-gateway password         set the admin password (typed twice, or one line on stdin)
                                    and sign every browser out; --clear goes back to ADMIN_PASSWORD_HASH
  whatsapp-gateway hash-password    read a password on stdin, print its bcrypt hash
  whatsapp-gateway version

Settings come from the environment: see README.md.
`

type config struct {
	ListenAddr               string // host:port, or unix:/path/to.sock
	DataDir                  string
	AdminPasswordHash        string   // bcrypt
	AdminPhone               string   // where admin sign-in codes go
	PublicOrigin             string   // the main address, e.g. https://msg.axiosiiitl.dev
	AllowedOrigins           []string // every address the admin page may be used from (PublicOrigin first)
	CookieSecure             bool
	GlobalHourlyLimit        int
	GlobalPerRecipientHourly int
	MaxTextLength            int
	RetentionDays            int
	ChatRetentionDays        int    // how long chats' messages are kept; 0: chats aren't kept
	CallsSocket              string // whatsapp-calls' socket
	GlobalCallsHourly        int
	GlobalCallsPerRecipient  int  // calls an hour to any one number
	Fake                     bool // WA_FAKE=1: don't really send (for testing)
}

// parseOrigins reads PUBLIC_ORIGIN: one address, or several separated by commas, the first
// being the main one (shown in the admin page's examples).
func parseOrigins(v string) []string {
	var out []string
	for _, o := range strings.Split(v, ",") {
		if o = strings.TrimRight(strings.TrimSpace(o), "/"); o != "" {
			out = append(out, o)
		}
	}
	return out
}

func loadConfig() config {
	origins := parseOrigins(getenv("PUBLIC_ORIGIN", "https://msg.axiosiiitl.dev,https://api.whatsapp.axiosiiitl.dev"))
	if len(origins) == 0 {
		log.Fatal("PUBLIC_ORIGIN is empty")
	}
	return config{
		ListenAddr:               getenv("LISTEN_ADDR", "127.0.0.1:3030"),
		DataDir:                  getenv("DATA_DIR", "/var/lib/whatsapp-gateway"),
		AdminPasswordHash:        getenv("ADMIN_PASSWORD_HASH", ""),
		AdminPhone:               getenv("ADMIN_PHONE", ""),
		PublicOrigin:             origins[0],
		AllowedOrigins:           origins,
		CookieSecure:             getenv("COOKIE_SECURE", "true") != "false",
		GlobalHourlyLimit:        getenvInt("GLOBAL_HOURLY_LIMIT", 300),
		GlobalPerRecipientHourly: getenvInt("GLOBAL_PER_RECIPIENT_HOURLY_LIMIT", 60),
		MaxTextLength:            getenvInt("MAX_TEXT_LENGTH", 16000),
		RetentionDays:            getenvInt("LOG_RETENTION_DAYS", 90),
		ChatRetentionDays:        getenvInt("CHAT_RETENTION_DAYS", 30),
		CallsSocket:              getenv("CALLS_SOCKET", "/run/whatsapp-calls/calls.sock"),
		GlobalCallsHourly:        getenvInt("GLOBAL_CALLS_HOURLY_LIMIT", 20),
		GlobalCallsPerRecipient:  getenvInt("GLOBAL_CALLS_PER_RECIPIENT_HOURLY_LIMIT", 5),
		Fake:                     getenv("WA_FAKE", "") == "1",
	}
}

func main() {
	log.SetFlags(0) // journald adds the time
	// Everything this writes (gateway.db with the chats, the session, the admin code's
	// file) is the service's alone, also when a command is run by hand through sudo,
	// whose umask would leave new files readable by everyone.
	syscall.Umask(0o077)
	cmd, args := "serve", os.Args[1:]
	if len(args) > 0 {
		cmd, args = args[0], args[1:]
	}
	var err error
	switch cmd {
	case "serve":
		err = serve(loadConfig())
	case "pair":
		err = pair(loadConfig())
	case "keys":
		err = keysCommand(loadConfig(), args, os.Stdout)
	case "password":
		err = passwordCommand(loadConfig(), args, os.Stdin, os.Stdout)
	case "hash-password":
		err = hashPassword(os.Stdin, os.Stdout)
	case "version":
		fmt.Println(version)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		log.Fatalf("error: %v", err)
	}
}

func serve(cfg config) error {
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return err
	}
	st, err := openStore(filepath.Join(cfg.DataDir, "gateway.db"))
	if err != nil {
		return fmt.Errorf("open gateway.db: %w", err)
	}
	defer st.Close()
	if n, err := st.FailInterrupted(); err != nil {
		return err
	} else if n > 0 {
		log.Printf("marked %d sends cut off by the last stop as failed", n)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var wa Sender
	if cfg.Fake {
		log.Print("WA_FAKE=1: nothing is really sent")
		wa = newFakeSender()
	} else {
		var rec *store
		if cfg.ChatRetentionDays > 0 {
			rec = st
		} else {
			log.Print("CHAT_RETENTION_DAYS=0: chats aren't kept")
		}
		w, err := newWhatsApp(ctx, filepath.Join(cfg.DataDir, "session.db"), rec)
		if err != nil {
			return fmt.Errorf("whatsapp session: %w", err)
		}
		wa = w
	}
	defer wa.Close()

	if h, _ := st.GetSetting(passwordSetting); h == "" && cfg.AdminPasswordHash == "" {
		log.Print("no admin password is set (whatsapp-gateway password, or ADMIN_PASSWORD_HASH), so nobody can sign in to the admin page")
	}
	g := newGateway(cfg, st, wa)
	ln, err := listen(cfg.ListenAddr)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:           g.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       20 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       90 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	go g.housekeeping(ctx)
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	log.Printf("whatsapp-gateway %s listening on %s", version, cfg.ListenAddr)
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Print("stopping")
	sctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return srv.Shutdown(sctx)
}

// listen opens a TCP address, or a Unix socket for "unix:/path". The socket is
// made group-writable, so the service's group (nginx is a member) can connect.
func listen(addr string) (net.Listener, error) {
	path, ok := strings.CutPrefix(addr, "unix:")
	if !ok {
		return net.Listen("tcp", addr)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o660); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}

func keysCommand(cfg config, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: whatsapp-gateway keys list|create|import|delete")
	}
	st, err := openStore(filepath.Join(cfg.DataDir, "gateway.db"))
	if err != nil {
		return err
	}
	defer st.Close()

	sub, args := args[0], args[1:]
	switch sub {
	case "list":
		keys, err := st.ListKeys(false)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tNAME\tKEY\tENABLED\tFROM\tTO\tLIMITS\tCALLS\tCHATS\tSENT 24H\tLAST USED")
		for _, k := range keys {
			last := "never"
			if k.LastUsed > 0 {
				last = time.UnixMilli(k.LastUsed).UTC().Format("2006-01-02 15:04 UTC")
			}
			calls := "off"
			if k.CallsEnabled {
				calls = fmt.Sprintf("%d/h", k.CallsHourlyLimit)
			}
			chats := "off"
			if k.ChatsEnabled {
				chats = "read"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%t\t%s\t%s\t%d/h, %d/h each\t%s\t%s\t%d\t%s\n",
				k.ID, k.Name, k.Hint, k.Enabled, orAny(k.AllowedIPs), orAny(k.AllowedRecipients),
				k.HourlyLimit, k.PerRecipientHourlyLimit, calls, chats, k.Sent24h, last)
		}
		return tw.Flush()

	case "create", "import":
		fs := flag.NewFlagSet("keys "+sub, flag.ContinueOnError)
		name := fs.String("name", "", "the app that uses the key (required)")
		ips := fs.String("ips", "", "addresses or CIDR ranges the key may be used from, comma-separated (default: any)")
		recips := fs.String("recipients", "", "numbers or chat IDs the key may message, comma-separated (default: any)")
		hourly := fs.Int("hourly", 60, "messages an hour")
		perRecip := fs.Int("per-recipient", 10, "messages an hour to any one recipient")
		note := fs.String("note", "", "a note shown on the admin page")
		calls := fs.Int("calls", 0, "calls an hour the key may make (default 0: it can't make calls)")
		chats := fs.Bool("chats", false, "the key may list chats and groups and read their messages")
		sha := fs.String("sha256", "", "import only: the hex SHA-256 of an existing key")
		if err := fs.Parse(args); err != nil {
			return err
		}
		callsOn := *calls > 0
		in := keyInput{Name: *name, AllowedIPs: splitList(*ips), AllowedRecipients: splitList(*recips),
			HourlyLimit: *hourly, PerRecipientHourlyLimit: *perRecip, Note: *note, CallsEnabled: &callsOn, ChatsEnabled: chats}
		if callsOn {
			in.CallsHourlyLimit = *calls
		}
		k, err := in.validate()
		if err != nil {
			return err
		}
		if sub == "import" {
			h, err := hex.DecodeString(strings.TrimSpace(*sha))
			if err != nil || len(h) != sha256.Size {
				return errors.New("--sha256 must be 64 hex characters")
			}
			k.hash, k.Hint, k.CreatedBy = h, "(imported)", "command line (import)"
			if err := st.CreateKey(k); err != nil {
				return err
			}
			fmt.Fprintln(out, k.ID)
			return nil
		}
		secret := newAPIKey()
		k.hash, k.Hint, k.CreatedBy = hashKey(secret), keyHint(secret), "command line"
		if err := st.CreateKey(k); err != nil {
			return err
		}
		fmt.Fprintln(out, secret) // only the key, so it can be piped into a file
		return nil

	case "delete":
		if len(args) != 1 {
			return errors.New("usage: whatsapp-gateway keys delete ID")
		}
		return st.DeleteKey(args[0], nowMs())
	}
	return fmt.Errorf("unknown command %q", "keys "+sub)
}

func orAny(list []string) string {
	if len(list) == 0 {
		return "any"
	}
	return strings.Join(list, ",")
}

func hashPassword(in io.Reader, out io.Writer) error {
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	h, err := hashNewPassword(strings.TrimRight(line, "\r\n"))
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, h)
	return err
}
