package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

func utf8Len(s string) int { return utf8.RuneCountInString(s) }

func contextWithTimeout(d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), d)
}

func getenv(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func getenvInt(key string, def int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func nowMs() int64 { return time.Now().UnixMilli() }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

const maxBody = 64 << 10

func decodeJSON(w http.ResponseWriter, r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	return json.NewDecoder(r.Body).Decode(v)
}

// clientIP is the caller's address. X-Real-IP (set by nginx) is believed only
// from a Unix socket or loopback peer: in production the server listens on a
// socket that only nginx can reach.
func clientIP(r *http.Request) string {
	peer := r.RemoteAddr
	host, _, err := net.SplitHostPort(peer)
	if err != nil {
		host = peer
	}
	trusted := peer == "" || peer == "@" || strings.HasPrefix(peer, "/")
	if a, err := netip.ParseAddr(host); err == nil && a.IsLoopback() {
		trusted = true
	}
	if trusted {
		if x := strings.TrimSpace(r.Header.Get("X-Real-IP")); x != "" {
			if a, err := netip.ParseAddr(x); err == nil {
				return a.Unmap().String()
			}
		}
	}
	if a, err := netip.ParseAddr(host); err == nil {
		return a.Unmap().String()
	}
	if host == "" || host == "@" {
		return "local"
	}
	return host
}

// limitKey is what an address's failures are counted under: the address itself for IPv4,
// and its /64 for IPv6. One IPv6 host usually holds a whole /64, so counting each address
// on its own would give it fresh tries with every address it picks.
func limitKey(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	a = a.Unmap()
	if a.Is4() {
		return a.String()
	}
	p, err := a.Prefix(64)
	if err != nil {
		return a.String()
	}
	return p.String()
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return b
}

func randomToken() string    { return base64.RawURLEncoding.EncodeToString(randomBytes(32)) }
func randomHex(n int) string { return hex.EncodeToString(randomBytes(n)) }

func randomDigits(n int) string {
	max := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n)), nil)
	v, err := rand.Int(rand.Reader, max)
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf("%0*d", n, v)
}

const keyPrefix = "wag_"

// newAPIKey makes a key with 256 random bits. Only its SHA-256 is stored.
func newAPIKey() string { return keyPrefix + randomToken() }

func keyHint(secret string) string {
	if len(secret) < 16 {
		return "…"
	}
	return secret[:8] + "…" + secret[len(secret)-4:]
}

func newKeyID() string { return "k_" + randomHex(5) }

func hashKey(secret string) []byte {
	h := sha256.Sum256([]byte(secret))
	return h[:]
}

// splitList splits on commas, semicolons and white space, dropping empties.
func splitList(s string) []string {
	out := strings.FieldsFunc(s, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\n' || r == '\r' || r == '\t'
	})
	if out == nil {
		return []string{}
	}
	return out
}

// normalizeAddrs checks a list of addresses and CIDR ranges and writes each
// one canonically.
func normalizeAddrs(list []string) ([]string, error) {
	out := []string{}
	seen := map[string]bool{}
	for _, raw := range list {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		var canon string
		if strings.Contains(s, "/") {
			p, err := netip.ParsePrefix(s)
			if err != nil {
				return nil, fmt.Errorf("%q isn't an address or a CIDR range", s)
			}
			canon = p.Masked().String()
		} else {
			a, err := netip.ParseAddr(s)
			if err != nil {
				return nil, fmt.Errorf("%q isn't an address or a CIDR range", s)
			}
			canon = a.Unmap().String()
		}
		if !seen[canon] {
			seen[canon] = true
			out = append(out, canon)
		}
	}
	if len(out) > 50 {
		return nil, fmt.Errorf("at most 50 addresses")
	}
	return out, nil
}

func ipAllowed(allowed []string, ip string) bool {
	if len(allowed) == 0 {
		return true
	}
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	for _, a := range allowed {
		if strings.Contains(a, "/") {
			if p, err := netip.ParsePrefix(a); err == nil && p.Contains(addr) {
				return true
			}
			continue
		}
		if b, err := netip.ParseAddr(a); err == nil && b.Unmap() == addr {
			return true
		}
	}
	return false
}

var digitRun = regexp.MustCompile(`[0-9]{3,}`)

// maskPreview keeps the start of a message for the log, with every run of
// three or more digits blanked, so codes and numbers aren't stored.
func maskPreview(text string) string {
	t := strings.Join(strings.Fields(text), " ")
	t = digitRun.ReplaceAllStringFunc(t, func(s string) string { return strings.Repeat("•", len(s)) })
	if r := []rune(t); len(r) > 120 {
		t = string(r[:120]) + "…"
	}
	return t
}

func last4(s string) string {
	if len(s) <= 4 {
		return s
	}
	return s[len(s)-4:]
}

func securityHeaders(next http.Handler, connectSrc string) http.Handler {
	csp := "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src " + connectSrc +
		"; media-src 'self' blob:; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		if strings.HasPrefix(r.URL.Path, "/admin") {
			h.Set("Content-Security-Policy", csp)
			// The microphone is for calls from the admin page; nothing else may use it.
			h.Set("Permissions-Policy", "microphone=(self), camera=(), geolocation=(), payment=(), usb=()")
			h.Set("Cache-Control", "no-store, no-transform") // see docsRoutes
		}
		next.ServeHTTP(w, r)
	})
}

// lockout counts failures per address and locks an address out for a while
// after too many.
type lockout struct {
	mu      sync.Mutex
	max     int
	window  time.Duration
	lockFor time.Duration
	m       map[string]*lockState
}

type lockState struct {
	count int
	first time.Time
	until time.Time
}

func newLockout(max int, window, lockFor time.Duration) *lockout {
	return &lockout{max: max, window: window, lockFor: lockFor, m: map[string]*lockState{}}
}

func (l *lockout) locked(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.m[key]
	return s != nil && time.Now().Before(s.until)
}

// fail records a failure and reports whether it locked the address out.
func (l *lockout) fail(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	s := l.m[key]
	if s == nil || now.Sub(s.first) > l.window {
		s = &lockState{first: now}
		l.m[key] = s
	}
	s.count++
	if s.count >= l.max {
		s.until = now.Add(l.lockFor)
		s.count = 0
		s.first = now
		return true
	}
	return false
}

func (l *lockout) reset(key string) {
	l.mu.Lock()
	delete(l.m, key)
	l.mu.Unlock()
}

func (l *lockout) prune() {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	for k, s := range l.m {
		if now.After(s.until) && now.Sub(s.first) > l.window {
			delete(l.m, k)
		}
	}
}

// budget allows at most max of something in any window, counted for the whole gateway
// (not per address): what callers without a key or a session can make the gateway write
// or send must stay bounded however many addresses they come from.
type budget struct {
	mu      sync.Mutex
	max     int
	window  time.Duration
	times   []time.Time // when each one allowed in the window happened, oldest first
	refused int         // refused since the last one allowed
}

func newBudget(max int, window time.Duration) *budget {
	return &budget{max: max, window: window}
}

// take uses one place if there is one. dropped is how many were refused since the last
// one allowed, so the caller can say so once instead of once each.
func (b *budget) take() (ok bool, dropped int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	i := 0
	for i < len(b.times) && now.Sub(b.times[i]) >= b.window {
		i++
	}
	b.times = b.times[i:]
	if len(b.times) >= b.max {
		b.refused++
		return false, 0
	}
	b.times = append(b.times, now)
	dropped, b.refused = b.refused, 0
	return true, dropped
}

// wait is how long until take would allow one again (0: it would now).
func (b *budget) wait() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	live := 0
	var oldest time.Time
	for _, t := range b.times {
		if now.Sub(t) < b.window {
			if live == 0 {
				oldest = t
			}
			live++
		}
	}
	if live < b.max {
		return 0
	}
	return b.window - now.Sub(oldest)
}
