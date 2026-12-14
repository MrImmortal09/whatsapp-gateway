package main

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"go.mau.fi/whatsmeow/types"
)

var (
	groupID = regexp.MustCompile(`^[0-9]+(-[0-9]+)?$`)
	lidID   = regexp.MustCompile(`^[0-9]{1,20}$`)
)

// normalizeRecipient accepts a phone number ("+91 98765 43210", "919876543210",
// or "9876543210", which is taken as Indian) or a chat ID ("…@c.us",
// "…@s.whatsapp.net", a group's "…@g.us", or "…@lid", the hidden ID WhatsApp
// gives some chats instead of the number).
func normalizeRecipient(raw string) (types.JID, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return types.JID{}, errors.New("the recipient is empty")
	}
	if at := strings.IndexByte(s, '@'); at >= 0 {
		user, server := strings.TrimPrefix(s[:at], "+"), strings.ToLower(s[at+1:])
		switch server {
		case types.LegacyUserServer, types.DefaultUserServer:
			n, err := normalizeNumber(user)
			if err != nil {
				return types.JID{}, err
			}
			return types.NewJID(n, types.DefaultUserServer), nil
		case types.GroupServer:
			if !groupID.MatchString(user) {
				return types.JID{}, fmt.Errorf("%q isn't a valid group ID", s)
			}
			return types.NewJID(user, types.GroupServer), nil
		case types.HiddenUserServer:
			if !lidID.MatchString(user) {
				return types.JID{}, fmt.Errorf("%q isn't a valid chat ID", s)
			}
			return types.NewJID(user, types.HiddenUserServer), nil
		default:
			return types.JID{}, fmt.Errorf("can't send to %q: use a phone number, …@c.us, …@s.whatsapp.net, …@g.us or …@lid", s)
		}
	}
	n, err := normalizeNumber(s)
	if err != nil {
		return types.JID{}, err
	}
	return types.NewJID(n, types.DefaultUserServer), nil
}

func normalizeNumber(s string) (string, error) {
	var b strings.Builder
	for i, r := range s {
		switch {
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '+' && i == 0:
		case r == ' ' || r == '-' || r == '(' || r == ')' || r == '.':
		default:
			return "", fmt.Errorf("%q isn't a phone number", s)
		}
	}
	d := b.String()
	if len(d) == 11 && d[0] == '0' { // Indian trunk prefix
		d = d[1:]
	}
	if len(d) == 10 { // a 10-digit number is taken as Indian
		d = "91" + d
	}
	if len(d) < 11 || len(d) > 15 || d[0] == '0' {
		return "", fmt.Errorf("%q isn't a phone number with a country code, like 919876543210", s)
	}
	return d, nil
}

// normalizeRecipients checks a list of recipients and writes each as a chat ID.
func normalizeRecipients(list []string) ([]string, error) {
	out := []string{}
	seen := map[string]bool{}
	for _, raw := range list {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		jid, err := normalizeRecipient(raw)
		if err != nil {
			return nil, err
		}
		if s := jid.String(); !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	if len(out) > 100 {
		return nil, errors.New("at most 100 recipients")
	}
	return out, nil
}
