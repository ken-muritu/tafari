package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSpWanted(t *testing.T) {
	t.Setenv("TAFARI_SAFEPATH_GROUP", "120363428513087314@g.us")
	t.Setenv("TAFARI_SAFEPATH_PHONES", "254700000001, 254700000002")
	cases := []struct {
		name     string
		chat     string
		isGroup  bool
		fromMe   bool
		sender   string
		text     string
		expected bool
	}{
		{"safepath group message", "120363428513087314@g.us", true, false, "254711111111", "hello", true},
		{"other group ignored", "999@g.us", true, false, "254711111111", "hello", false},
		{"own message ignored", "120363428513087314@g.us", true, true, "254711111111", "hello", false},
		{"empty text ignored", "120363428513087314@g.us", true, false, "254711111111", "  ", false},
		{"listed member DM", "254700000002@s.whatsapp.net", false, false, "254700000002", "hi", true},
		{"unlisted DM ignored", "254722222222@s.whatsapp.net", false, false, "254722222222", "hi", false},
		{"empty sender DM ignored", "x@s.whatsapp.net", false, false, "", "hi", false},
	}
	for _, c := range cases {
		if got := spWanted(c.chat, c.isGroup, c.fromMe, c.sender, c.text); got != c.expected {
			t.Errorf("%s: got %v want %v", c.name, got, c.expected)
		}
	}
}

func TestSpLearnFromGroup(t *testing.T) {
	t.Setenv("TAFARI_SAFEPATH_PHONES", "")
	if spWanted("254799999999@s.whatsapp.net", false, false, "254799999999", "hi") {
		t.Fatal("unknown DM must not be captured")
	}
	spLearn("254799999999", "")
	if !spWanted("254799999999@s.whatsapp.net", false, false, "254799999999", "hi") {
		t.Fatal("DM from someone who posted in the group should be captured")
	}
}

func TestSpRingSince(t *testing.T) {
	spMu.Lock()
	spRing, spNext = nil, 1
	spMu.Unlock()
	for i := 0; i < spRingMax+10; i++ {
		spAdd("n", "t", true)
	}
	all := spSince(0)
	if len(all) != spRingMax {
		t.Fatalf("ring size %d want %d", len(all), spRingMax)
	}
	last := all[len(all)-1].ID
	if got := spSince(last); len(got) != 0 {
		t.Fatalf("since last returned %d", len(got))
	}
	if got := spSince(last - 1); len(got) != 1 {
		t.Fatalf("since last-1 returned %d", len(got))
	}
}

func TestSpAuth(t *testing.T) {
	t.Setenv("TAFARI_POST_KEY", "secret")
	req := func(method, token string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/safepath/inbox", nil)
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		spAuthed(w, r, http.MethodGet)
		return w
	}
	if w := req(http.MethodGet, "wrong"); w.Code != http.StatusUnauthorized {
		t.Errorf("wrong token: %d", w.Code)
	}
	if w := req(http.MethodPost, "secret"); w.Code != http.StatusUnauthorized {
		t.Errorf("wrong method: %d", w.Code)
	}
	if w := req(http.MethodGet, "secret"); w.Code != http.StatusOK {
		t.Errorf("good request: %d", w.Code)
	}
	t.Setenv("TAFARI_POST_KEY", "")
	t.Setenv("TAFARI_OTP_KEY", "")
	if w := req(http.MethodGet, "secret"); w.Code != http.StatusNotFound {
		t.Errorf("disabled should 404: %d", w.Code)
	}
}

func TestSpPingRateLimit(t *testing.T) {
	spPingMu.Lock()
	spPingTimes = nil
	spPingMu.Unlock()
	for i := 0; i < 30; i++ {
		if !spPingAllowed() {
			t.Fatalf("ping %d blocked early", i)
		}
	}
	if spPingAllowed() {
		t.Fatal("31st ping should be limited")
	}
	_ = strings.TrimSpace
}

func TestSpPostRateLimitAndAuth(t *testing.T) {
	spPostTimes = nil
	for i := 0; i < 10; i++ {
		if !spPostAllowed() {
			t.Fatalf("post %d should be allowed", i+1)
		}
	}
	if spPostAllowed() {
		t.Fatal("11th post in an hour must be refused")
	}
	t.Setenv("TAFARI_POST_KEY", "secret")
	mux := http.NewServeMux()
	_ = mux
	req := httptest.NewRequest(http.MethodPost, "/safepath/post", strings.NewReader(`{"text":"x"}`))
	req.Header.Set("Authorization", "Bearer wrong")
	w := httptest.NewRecorder()
	if spAuthed(w, req, http.MethodPost) || w.Code != http.StatusUnauthorized {
		t.Fatalf("wrong key must be 401, got %d", w.Code)
	}
}
