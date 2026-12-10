package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func TestReceiptsMarkOnlyOurMessages(t *testing.T) {
	rcptMu.Lock()
	rcpts = map[string]*receipt{}
	rcptMu.Unlock()
	now := time.Now()
	rcptTrack("A", "254700000000@s.whatsapp.net", "send", now)
	at := now.Add(time.Second)
	savedSelf := rcptSelf
	defer func() { rcptSelf = savedSelf }()
	rcptSelf = func(string) bool { return false }
	onReceipt(&events.Receipt{MessageIDs: []types.MessageID{"A"}, Timestamp: at, Type: types.ReceiptTypeSender})
	if rcpts["A"].Delivered != nil {
		t.Fatal("Ken's own device must not mark a message to someone else as delivered")
	}
	rcptSelf = func(string) bool { return true }
	onReceipt(&events.Receipt{MessageIDs: []types.MessageID{"A", "someone-else"}, Timestamp: at, Type: types.ReceiptTypeSender})
	if r := rcpts["A"]; r.Delivered == nil || r.Read != nil || len(rcpts) != 1 {
		t.Fatalf("delivery not recorded cleanly: %+v (%d tracked)", r, len(rcpts))
	}
	onReceipt(&events.Receipt{MessageIDs: []types.MessageID{"A"}, Timestamp: at.Add(time.Minute), Type: types.ReceiptTypeReadSelf})
	if r := rcpts["A"]; r.Read == nil || !r.Delivered.Equal(at) {
		t.Fatalf("read not recorded or delivery time moved: %+v", r)
	}
	rcptTrack("B", "x", "send", now)
	onReceipt(&events.Receipt{MessageIDs: []types.MessageID{"B"}, Timestamp: at, Type: types.ReceiptTypeRetry})
	if rcpts["B"].Delivered != nil {
		t.Fatal("a retry receipt is not a delivery")
	}
	rcptForget("B")
	if rcpts["B"] != nil {
		t.Fatal("failed send still tracked")
	}
}

func TestHealthWAAndReceiptsAuth(t *testing.T) {
	saved := cli
	cli = nil
	defer func() { cli = saved; waNote(&events.Connected{}) }()
	waNote(&events.LoggedOut{})
	w := httptest.NewRecorder()
	handleHealthWA(w, httptest.NewRequest(http.MethodGet, "/health/wa", nil))
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "logged out") {
		t.Fatalf("health: %d %s", w.Code, w.Body.String())
	}
	t.Setenv("TAFARI_POST_KEY", "k")
	w = httptest.NewRecorder()
	handleReceipts(w, httptest.NewRequest(http.MethodGet, "/receipts", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("receipts without key: %d", w.Code)
	}
}

func TestForAutopilot(t *testing.T) {
	for _, s := range []string{"ok D5", "Skip d12", "edit D5 say thanks", "ok all youtube", "youtube status", "ap: update the server", "autopilot pause"} {
		if !forAutopilot(s) {
			t.Errorf("should be left to the autopilot: %q", s)
		}
	}
	for _, s := range []string{"ping", "ok", "ok thanks", "what did you send?", "youtube ideas for me", "apologise for me"} {
		if forAutopilot(s) {
			t.Errorf("Tafari should still answer: %q", s)
		}
	}
}
