package main

// SafePath team inbox. Read-only capture of messages from the SafePath WhatsApp group (and DMs from
// listed team members) into a small in-memory ring, served to the safepath-ops watcher, plus a ping
// endpoint that can message ONLY Ken's own chat. It never replies to anyone and never touches the
// brain, the allow-list or any existing handler. Disabled (404) when no post key is set.
//
//	GET  /safepath/inbox?since=<id>   Authorization: Bearer $TAFARI_POST_KEY -> {"messages":[...]}
//	POST /safepath/ping {"text":"..."} Authorization: Bearer $TAFARI_POST_KEY -> message to Ken's own chat
//	POST /safepath/post {"text":"..."} Authorization: Bearer $TAFARI_POST_KEY -> text to the SafePath group ONLY
//
// Env: TAFARI_SAFEPATH_GROUP (group JID, default below), TAFARI_SAFEPATH_PHONES (comma separated
// digits of team members whose DMs are captured).

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

const defaultSafepathGroup = "120363428513087314@g.us"
const spRingMax = 500

type spMsg struct {
	ID    int64  `json:"id"`
	Name  string `json:"name"`
	Text  string `json:"text"`
	Group bool   `json:"group"`
	TS    int64  `json:"ts"`
}

var (
	spMu   sync.Mutex
	spRing []spMsg
	spNext int64 = 1

	spLearned = map[string]bool{}

	spPingMu    sync.Mutex
	spPingTimes []time.Time

	spPostMu    sync.Mutex
	spPostTimes []time.Time
)

func spGroup() string {
	if g := strings.TrimSpace(os.Getenv("TAFARI_SAFEPATH_GROUP")); g != "" {
		return g
	}
	return defaultSafepathGroup
}

func spPhoneListed(phone string) bool {
	if phone == "" {
		return false
	}
	spMu.Lock()
	learned := spLearned[phone]
	spMu.Unlock()
	if learned {
		return true
	}
	for _, p := range strings.Split(os.Getenv("TAFARI_SAFEPATH_PHONES"), ",") {
		if strings.TrimSpace(p) == phone {
			return true
		}
	}
	return false
}

// spLearn remembers anyone who has posted in the SafePath group, so their DMs are captured too
// without hard-coding phone numbers. Both the phone and the LID form are stored.
func spLearn(ids ...string) {
	spMu.Lock()
	defer spMu.Unlock()
	for _, id := range ids {
		if id != "" {
			spLearned[id] = true
		}
	}
}

// spWanted reports whether a message belongs to the SafePath team inbox. Pure so it can be tested.
func spWanted(chat string, isGroup, fromMe bool, senderPhone, text string) bool {
	if fromMe || strings.TrimSpace(text) == "" {
		return false
	}
	if isGroup {
		return chat == spGroup()
	}
	return spPhoneListed(senderPhone)
}

func spAdd(name, text string, group bool) {
	spMu.Lock()
	defer spMu.Unlock()
	spRing = append(spRing, spMsg{ID: spNext, Name: name, Text: text, Group: group, TS: time.Now().Unix()})
	spNext++
	if len(spRing) > spRingMax {
		spRing = spRing[len(spRing)-spRingMax:]
	}
}

func spSince(since int64) []spMsg {
	spMu.Lock()
	defer spMu.Unlock()
	out := []spMsg{}
	for _, m := range spRing {
		if m.ID > since {
			out = append(out, m)
		}
	}
	return out
}

// safepathCapture is called from eventHandler before handleMessage. It must never panic or block.
func safepathCapture(m *events.Message) {
	defer func() { _ = recover() }()
	if m == nil || m.Message == nil {
		return
	}
	sender := m.Info.Sender.User
	if !m.Info.SenderAlt.IsEmpty() {
		sender = m.Info.SenderAlt.User
	}
	text := messageText(m.Message)
	if m.Info.IsGroup && !m.Info.IsFromMe && m.Info.Chat.String() == spGroup() {
		spLearn(m.Info.Sender.User, m.Info.SenderAlt.User)
	}
	if !spWanted(m.Info.Chat.String(), m.Info.IsGroup, m.Info.IsFromMe, sender, text) {
		return
	}
	name := m.Info.PushName
	if name == "" {
		name = sender
	}
	spAdd(name, text, m.Info.IsGroup)
}

func spAuthed(w http.ResponseWriter, r *http.Request, method string) bool {
	key := postKey()
	if key == "" {
		http.NotFound(w, r)
		return false
	}
	got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if r.Method != method || subtle.ConstantTimeCompare([]byte(got), []byte(key)) != 1 {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return false
	}
	return true
}

// spPingAllowed: at most 30 pings per hour.
func spPingAllowed() bool {
	spPingMu.Lock()
	defer spPingMu.Unlock()
	cut := time.Now().Add(-time.Hour)
	kept := spPingTimes[:0]
	for _, t := range spPingTimes {
		if t.After(cut) {
			kept = append(kept, t)
		}
	}
	spPingTimes = kept
	if len(spPingTimes) >= 30 {
		return false
	}
	spPingTimes = append(spPingTimes, time.Now())
	return true
}

// spPostAllowed: at most 10 group posts per hour.
func spPostAllowed() bool {
	spPostMu.Lock()
	defer spPostMu.Unlock()
	cut := time.Now().Add(-time.Hour)
	kept := spPostTimes[:0]
	for _, t := range spPostTimes {
		if t.After(cut) {
			kept = append(kept, t)
		}
	}
	spPostTimes = kept
	if len(spPostTimes) >= 10 {
		return false
	}
	spPostTimes = append(spPostTimes, time.Now())
	return true
}

func registerSafepath() {
	http.HandleFunc("/safepath/inbox", func(w http.ResponseWriter, r *http.Request) {
		if !spAuthed(w, r, http.MethodGet) {
			return
		}
		since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"messages": spSince(since)})
	})
	http.HandleFunc("/safepath/ping", func(w http.ResponseWriter, r *http.Request) {
		if !spAuthed(w, r, http.MethodPost) {
			return
		}
		var body struct {
			Text string `json:"text"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&body); err != nil || strings.TrimSpace(body.Text) == "" {
			http.Error(w, `{"error":"bad_request"}`, http.StatusBadRequest)
			return
		}
		if cli == nil || cli.Store == nil || cli.Store.ID == nil || !(waTransport{}).Connected() {
			http.Error(w, `{"error":"whatsapp_not_connected"}`, http.StatusServiceUnavailable)
			return
		}
		if !spPingAllowed() {
			http.Error(w, `{"error":"rate_limited"}`, http.StatusTooManyRequests)
			return
		}
		text := body.Text
		if !strings.HasPrefix(text, signature) { // the signature stops Tafari answering her own ping
			text = signature + text
		}
		if _, err := cli.SendMessage(context.Background(), cli.Store.ID.ToNonAD(), newText(text)); err != nil {
			http.Error(w, `{"error":"send_failed"}`, http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	// The target is fixed to the SafePath group: the request cannot choose a recipient.
	http.HandleFunc("/safepath/post", func(w http.ResponseWriter, r *http.Request) {
		if !spAuthed(w, r, http.MethodPost) {
			return
		}
		var body struct {
			Text string `json:"text"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&body); err != nil || strings.TrimSpace(body.Text) == "" {
			http.Error(w, `{"error":"bad_request"}`, http.StatusBadRequest)
			return
		}
		group, err := types.ParseJID(spGroup())
		if err != nil || group.Server != types.GroupServer {
			http.Error(w, `{"error":"bad_group"}`, http.StatusInternalServerError)
			return
		}
		if cli == nil || cli.Store == nil || cli.Store.ID == nil || !(waTransport{}).Connected() {
			http.Error(w, `{"error":"whatsapp_not_connected"}`, http.StatusServiceUnavailable)
			return
		}
		if !spPostAllowed() {
			http.Error(w, `{"error":"rate_limited"}`, http.StatusTooManyRequests)
			return
		}
		text := body.Text
		if !strings.HasPrefix(text, signature) {
			text = signature + text
		}
		if _, err := cli.SendMessage(context.Background(), group, newText(text)); err != nil {
			http.Error(w, `{"error":"send_failed"}`, http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
}
