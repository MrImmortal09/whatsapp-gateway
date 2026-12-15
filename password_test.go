package main

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

// waitForMessage waits for the fake sender to have sent a message containing text.
func waitForMessage(t *testing.T, fake *fakeSender, text string) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if strings.Contains(fake.last().Text, text) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no message with %q; last: %q", text, fake.last().Text)
}

func TestAdminChangePassword(t *testing.T) {
	g, fake, srv := newTestGateway(t)
	url := srv.URL + "/admin/api/password"
	const newPassword = "a much longer new password 42"

	if code, _ := call(t, nil, "POST", url, map[string]string{"X-Requested-With": "wag-admin"},
		map[string]string{"current": testPassword, "new": newPassword}); code != 401 {
		t.Fatalf("change without signing in: %d", code)
	}
	g.codes = newBudget(100, 15*time.Minute) // this test signs in more often than the gateway sends codes
	other, admin := signIn(t, g, fake, srv)  // a second browser, signed out by the change
	c, _ := signIn(t, g, fake, srv)

	for _, tc := range []struct {
		current, next string
		want          int
	}{
		{"wrong password entirely", newPassword, 401},
		{testPassword, "too short", 400},
		{testPassword, "elevenchars", 400},
		{testPassword, " starts with a space, long enough", 400},
		{testPassword, testPassword, 400},
		{testPassword, "", 400},
	} {
		if code, out := call(t, c, "POST", url, admin, map[string]string{"current": tc.current, "new": tc.next}); code != tc.want {
			t.Fatalf("change %q → %q: %d %v, want %d", tc.current, tc.next, code, out, tc.want)
		}
	}
	code, out := call(t, c, "POST", url, admin, map[string]string{"current": testPassword, "new": newPassword})
	if code != 200 || out["signed_out"] != float64(1) {
		t.Fatalf("change: %d %v", code, out)
	}
	waitForMessage(t, fake, "admin password was just changed")
	if fake.last().To != "919876543210@s.whatsapp.net" {
		t.Fatalf("told %s", fake.last().To)
	}

	// This browser stays signed in, the other one doesn't.
	if code, _ := call(t, c, "GET", srv.URL+"/admin/api/keys", admin, nil); code != 200 {
		t.Fatalf("this browser after the change: %d", code)
	}
	if code, _ := call(t, other, "GET", srv.URL+"/admin/api/keys", admin, nil); code != 401 {
		t.Fatalf("the other browser after the change: %d", code)
	}
	// The old password no longer works; the new one does, without a restart.
	if code, _ := call(t, nil, "POST", srv.URL+"/admin/api/login", admin, map[string]string{"password": testPassword}); code != 401 {
		t.Fatalf("old password: %d", code)
	}
	signInWith(t, g, fake, srv, newPassword)

	// The command line sets it too, and signs everyone out; --clear goes back to the environment's.
	var out2 bytes.Buffer
	if err := passwordCommand(g.cfg, nil, strings.NewReader("set from the command line, 2026\n"), &out2); err != nil {
		t.Fatal(err)
	}
	if code, _ := call(t, c, "GET", srv.URL+"/admin/api/keys", admin, nil); code != 401 {
		t.Fatalf("signed in after the command: %d", code)
	}
	signInWith(t, g, fake, srv, "set from the command line, 2026")
	if err := passwordCommand(g.cfg, nil, strings.NewReader("elevenchars\n"), &out2); err == nil {
		t.Fatal("an 11-character password was taken")
	}
	if err := passwordCommand(g.cfg, nil, strings.NewReader("twelve chars\n"), &out2); err != nil {
		t.Fatalf("a 12-character password was refused: %v", err)
	}
	signInWith(t, g, fake, srv, "twelve chars")
	if err := passwordCommand(g.cfg, []string{"--clear"}, nil, &out2); err != nil {
		t.Fatal(err)
	}
	signInWith(t, g, fake, srv, testPassword)

	events, _ := g.st.ListEvents(50)
	var seen []string
	for _, e := range events {
		seen = append(seen, e.Event)
	}
	for _, want := range []string{"password changed", "password change refused", "password reset"} {
		if !strings.Contains(strings.Join(seen, "|"), want) {
			t.Errorf("no %q event in %v", want, seen)
		}
	}
}

func TestPasswordLockout(t *testing.T) {
	g, fake, srv := newTestGateway(t)
	c, admin := signIn(t, g, fake, srv)
	url := srv.URL + "/admin/api/password"
	codes := []int{}
	for i := 0; i < 6; i++ {
		code, _ := call(t, c, "POST", url, admin, map[string]string{"current": "not the password at all", "new": "a much longer new password 42"})
		codes = append(codes, code)
	}
	if codes[0] != 401 || codes[5] != 429 {
		t.Fatalf("codes %v", codes)
	}
	// Locked out, even with the right password.
	if code, _ := call(t, c, "POST", url, admin, map[string]string{"current": testPassword, "new": "a much longer new password 42"}); code != 429 {
		t.Fatalf("right password while locked out: %d", code)
	}
}
