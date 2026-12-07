package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types"
)

func TestNormalizeRecipient(t *testing.T) {
	good := map[string]string{
		"254712345678":            "254712345678@s.whatsapp.net",
		"+254 712 345 678":        "254712345678@s.whatsapp.net",
		"0712345678":              "254712345678@s.whatsapp.net",
		"120363428513087314@g.us": "120363428513087314@g.us",
	}
	for in, want := range good {
		j, err := normalizeRecipient(in)
		if err != nil || j.String() != want {
			t.Errorf("normalizeRecipient(%q) = %v, %v; want %s", in, j, err, want)
		}
	}
	for _, in := range []string{"", "abc", "123", "254712345678@lid", "254712345678@broadcast", "+1234567890123456789"} {
		if _, err := normalizeRecipient(in); err == nil {
			t.Errorf("normalizeRecipient(%q) should fail", in)
		}
	}
}

type sendHarness struct {
	sent []string
	to   []string
}

func newSendHarness(t *testing.T) *sendHarness {
	t.Helper()
	t.Setenv("TAFARI_SESSION_DB_URL", "")
	t.Setenv("TAFARI_SEND_ALLOW", "")
	t.Setenv("TAFARI_POST_KEY", "k")
	sendInit()
	h := &sendHarness{}
	sendAllowMu.Lock()
	sendAllowList = map[string]string{}
	sendAllowMu.Unlock()
	sndMu.Lock()
	sendTimes, sendPerJID, sendRing, sendLastAt = nil, map[string][]time.Time{}, nil, time.Time{}
	sndMu.Unlock()
	oldFn, oldConn, oldSleep := sendFn, sendConnected, sendSleep
	sendFn = func(_ context.Context, to types.JID, text string) error {
		h.to = append(h.to, to.String())
		h.sent = append(h.sent, text)
		return nil
	}
	sendConnected = func() bool { return true }
	sendSleep = func(time.Duration) {}
	t.Cleanup(func() { sendFn, sendConnected, sendSleep = oldFn, oldConn, oldSleep })
	return h
}

func callSend(h http.HandlerFunc, method, key, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "/x", strings.NewReader(body))
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	w := httptest.NewRecorder()
	h(w, r)
	return w
}

func TestSendRequiresKeyAndApproval(t *testing.T) {
	h := newSendHarness(t)
	body := `{"to":"254712345678","text":"hello"}`
	if w := callSend(handleSend, http.MethodPost, "", body); w.Code != 401 {
		t.Fatalf("no key: got %d", w.Code)
	}
	if w := callSend(handleSend, http.MethodPost, "wrong", body); w.Code != 401 {
		t.Fatalf("wrong key: got %d", w.Code)
	}
	if w := callSend(handleSend, http.MethodPost, "k", body); w.Code != 403 || len(h.sent) != 0 {
		t.Fatalf("unapproved: got %d, sent %d", w.Code, len(h.sent))
	}
	if w := callSend(handleSendAllow, http.MethodPost, "k", `{"to":"0712 345 678","label":"Test"}`); w.Code != 200 {
		t.Fatalf("approve: got %d", w.Code)
	}
	w := callSend(handleSend, http.MethodPost, "k", body)
	if w.Code != 200 || len(h.sent) != 1 {
		t.Fatalf("approved send: got %d, sent %d", w.Code, len(h.sent))
	}
	if !strings.HasPrefix(h.sent[0], signature) || h.to[0] != "254712345678@s.whatsapp.net" {
		t.Fatalf("signature/recipient wrong: %q to %q", h.sent[0], h.to[0])
	}
	if w := callSend(handleSendLog, http.MethodGet, "k", ""); !strings.Contains(w.Body.String(), `"ok":true`) || strings.Contains(w.Body.String(), "hello") {
		t.Fatalf("log should record the send but never the text: %s", w.Body.String())
	}
	if w := callSend(handleSendRemove, http.MethodPost, "k", `{"to":"254712345678"}`); w.Code != 200 {
		t.Fatalf("remove: got %d", w.Code)
	}
	if w := callSend(handleSend, http.MethodPost, "k", body); w.Code != 403 || len(h.sent) != 1 {
		t.Fatalf("after removal: got %d, sent %d", w.Code, len(h.sent))
	}
}

func TestSendRateLimitAndDisconnected(t *testing.T) {
	h := newSendHarness(t)
	callSend(handleSendAllow, http.MethodPost, "k", `{"to":"254712345678"}`)
	body := `{"to":"254712345678","text":"x"}`
	for i := 0; i < 20; i++ {
		if w := callSend(handleSend, http.MethodPost, "k", body); w.Code != 200 {
			t.Fatalf("send %d: got %d", i, w.Code)
		}
	}
	if w := callSend(handleSend, http.MethodPost, "k", body); w.Code != 429 || len(h.sent) != 20 {
		t.Fatalf("21st send: got %d, sent %d", w.Code, len(h.sent))
	}
	callSend(handleSendAllow, http.MethodPost, "k", `{"to":"254799999999"}`)
	sendConnected = func() bool { return false }
	if w := callSend(handleSend, http.MethodPost, "k", `{"to":"254799999999","text":"x"}`); w.Code != 503 {
		t.Fatalf("disconnected: got %d", w.Code)
	}
}

func TestSendBadInput(t *testing.T) {
	newSendHarness(t)
	for _, b := range []string{`{}`, `{"to":"254712345678","text":"  "}`, `{"to":"nope","text":"x"}`, `not json`} {
		if w := callSend(handleSend, http.MethodPost, "k", b); w.Code != 400 {
			t.Errorf("body %q: got %d, want 400", b, w.Code)
		}
	}
}
