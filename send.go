package main

// send.go: POST /send lets the key holder message any recipient on Ken's approved list.
//
//   POST /send               {"to": "2547...|jid", "text": "..."}   (recipient must be approved)
//   GET  /send/allow         list approved recipients
//   POST /send/allow         {"to": "...", "label": "..."}          approve a recipient
//   POST /send/allow/remove  {"to": "..."}                          withdraw approval
//   GET  /send/log           last sends (who, size, ok), never the text
//
// All routes use the same Bearer key as /safepath/post. The approved list lives in Postgres
// (TAFARI_SESSION_DB_URL) so it survives restarts; TAFARI_SEND_ALLOW ("number=label,jid=label")
// seeds it. Without a database it is memory only. Sends are paced and rate limited so the number
// is not flagged, and every message carries Tafari's signature so recipients know it is her.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow/types"
)

var (
	sndOnce       sync.Once
	sndMu         sync.Mutex // serialises sends so the gap between them is real
	sendLastAt    time.Time
	sendGap       = 3 * time.Second
	sendTimes     []time.Time // all sends, for the hourly cap
	sendPerJID    = map[string][]time.Time{}
	sendRing      []sendLogEntry
	sendAllowMu   sync.Mutex
	sendAllowList = map[string]string{} // jid -> label
	sendDB        *sql.DB

	// replaced in tests
	sendFn = func(ctx context.Context, to types.JID, text string) error {
		_, err := cli.SendMessage(ctx, to, newText(text))
		return err
	}
	sendConnected = func() bool { return (waTransport{}).Connected() }
	sendNow       = time.Now
	sendSleep     = time.Sleep
)

type sendLogEntry struct {
	At    time.Time `json:"at"`
	To    string    `json:"to"`
	Chars int       `json:"chars"`
	OK    bool      `json:"ok"`
	Err   string    `json:"err,omitempty"`
}

var sndPhoneRe = regexp.MustCompile(`^\+?[0-9 ()\-]{8,20}$`)

// normalizeRecipient turns "0712 345 678", "+254712345678", "254712345678" or a full JID into a JID.
func normalizeRecipient(s string) (types.JID, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return types.JID{}, errors.New("empty recipient")
	}
	if strings.Contains(s, "@") {
		j, err := types.ParseJID(s)
		if err != nil || (j.Server != types.DefaultUserServer && j.Server != types.GroupServer) {
			return types.JID{}, errors.New("unsupported jid")
		}
		return j.ToNonAD(), nil
	}
	if !sndPhoneRe.MatchString(s) {
		return types.JID{}, errors.New("not a phone number")
	}
	var d strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			d.WriteRune(r)
		}
	}
	n := d.String()
	if len(n) == 10 && strings.HasPrefix(n, "0") { // Kenyan local format
		n = "254" + n[1:]
	}
	if len(n) < 9 || len(n) > 15 {
		return types.JID{}, errors.New("bad phone length")
	}
	return types.NewJID(n, types.DefaultUserServer), nil
}

func sendInit() {
	sndOnce.Do(func() {
		if u := strings.TrimSpace(os.Getenv("TAFARI_SESSION_DB_URL")); u != "" {
			db, err := sql.Open("pgx", u)
			if err == nil {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				_, err = db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS tafari_send_allow (jid TEXT PRIMARY KEY, label TEXT NOT NULL DEFAULT '', added_at TIMESTAMPTZ NOT NULL DEFAULT now())`)
				if err == nil {
					_, err = db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS tafari_send_log (ts TIMESTAMPTZ NOT NULL DEFAULT now(), jid TEXT, chars INT, ok BOOLEAN, err TEXT)`)
				}
			}
			if err != nil {
				log.Printf("send: database unavailable, approved list is memory-only: %v", err)
			} else {
				sendDB = db
			}
		}
		if sendDB != nil {
			rows, err := sendDB.Query(`SELECT jid, label FROM tafari_send_allow`)
			if err == nil {
				sendAllowMu.Lock()
				for rows.Next() {
					var j, l string
					if rows.Scan(&j, &l) == nil {
						sendAllowList[j] = l
					}
				}
				sendAllowMu.Unlock()
				rows.Close()
			}
		}
		// Seed from the environment without overriding labels already stored.
		for _, pair := range strings.Split(os.Getenv("TAFARI_SEND_ALLOW"), ",") {
			pair = strings.TrimSpace(pair)
			if pair == "" {
				continue
			}
			to, label, _ := strings.Cut(pair, "=")
			if j, err := normalizeRecipient(to); err == nil && !sendIsApproved(j.String()) {
				sendApprove(j.String(), strings.TrimSpace(label))
			}
		}
	})
}

// sendApprove adds (or relabels) a recipient, in memory and in Postgres when available.
func sendApprove(jid, label string) {
	sendAllowMu.Lock()
	sendAllowList[jid] = label
	sendAllowMu.Unlock()
	if sendDB != nil {
		_, err := sendDB.Exec(`INSERT INTO tafari_send_allow (jid, label) VALUES ($1, $2) ON CONFLICT (jid) DO UPDATE SET label = EXCLUDED.label`, jid, label)
		if err != nil {
			log.Printf("send: persisting approval failed: %v", err)
		}
	}
}

func sendRevoke(jid string) {
	sendAllowMu.Lock()
	delete(sendAllowList, jid)
	sendAllowMu.Unlock()
	if sendDB != nil {
		if _, err := sendDB.Exec(`DELETE FROM tafari_send_allow WHERE jid = $1`, jid); err != nil {
			log.Printf("send: removing approval failed: %v", err)
		}
	}
}

func sendIsApproved(jid string) bool {
	sendAllowMu.Lock()
	defer sendAllowMu.Unlock()
	_, ok := sendAllowList[jid]
	return ok
}

// sendLimitOK: 20 per recipient per hour, 60 overall per hour. Caller holds sndMu.
func sendLimitOK(jid string, now time.Time) bool {
	cut := now.Add(-time.Hour)
	keep := func(in []time.Time) []time.Time {
		out := in[:0]
		for _, t := range in {
			if t.After(cut) {
				out = append(out, t)
			}
		}
		return out
	}
	sendTimes = keep(sendTimes)
	sendPerJID[jid] = keep(sendPerJID[jid])
	if len(sendTimes) >= 60 || len(sendPerJID[jid]) >= 20 {
		return false
	}
	sendTimes = append(sendTimes, now)
	sendPerJID[jid] = append(sendPerJID[jid], now)
	return true
}

func sendRecord(e sendLogEntry) {
	sndMu.Lock()
	sendRing = append(sendRing, e)
	if len(sendRing) > 200 {
		sendRing = sendRing[len(sendRing)-200:]
	}
	sndMu.Unlock()
	if sendDB != nil {
		if _, err := sendDB.Exec(`INSERT INTO tafari_send_log (ts, jid, chars, ok, err) VALUES ($1,$2,$3,$4,$5)`, e.At, e.To, e.Chars, e.OK, e.Err); err != nil {
			log.Printf("send: log write failed: %v", err)
		}
	}
}

func sendJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func handleSend(w http.ResponseWriter, r *http.Request) {
	sendInit()
	if !spAuthed(w, r, http.MethodPost) {
		return
	}
	var body struct {
		To   string `json:"to"`
		Text string `json:"text"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body); err != nil || strings.TrimSpace(body.Text) == "" || len(body.Text) > 8000 {
		sendJSON(w, http.StatusBadRequest, map[string]string{"error": "bad_request"})
		return
	}
	to, err := normalizeRecipient(body.To)
	if err != nil {
		sendJSON(w, http.StatusBadRequest, map[string]string{"error": "bad_recipient"})
		return
	}
	jid := to.String()
	if !sendIsApproved(jid) {
		sendJSON(w, http.StatusForbidden, map[string]string{"error": "not_approved"})
		return
	}
	if !sendConnected() {
		sendJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "whatsapp_not_connected"})
		return
	}
	sndMu.Lock()
	if !sendLimitOK(jid, sendNow()) {
		sndMu.Unlock()
		sendJSON(w, http.StatusTooManyRequests, map[string]string{"error": "rate_limited"})
		return
	}
	if wait := sendGap - sendNow().Sub(sendLastAt); wait > 0 {
		sendSleep(wait)
	}
	sendLastAt = sendNow()
	sndMu.Unlock()

	text := body.Text
	if !strings.HasPrefix(text, signature) {
		text = signature + text
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err = sendFn(ctx, to, text)
	entry := sendLogEntry{At: sendNow(), To: jid, Chars: len(text), OK: err == nil}
	if err != nil {
		entry.Err = err.Error()
		if len(entry.Err) > 200 {
			entry.Err = entry.Err[:200]
		}
	}
	sendRecord(entry)
	if err != nil {
		sendJSON(w, http.StatusBadGateway, map[string]string{"error": "send_failed"})
		return
	}
	sendJSON(w, http.StatusOK, map[string]any{"ok": true, "to": jid})
}

func handleSendAllow(w http.ResponseWriter, r *http.Request) {
	sendInit()
	if r.Method == http.MethodGet {
		if !spAuthed(w, r, http.MethodGet) {
			return
		}
		type item struct {
			To    string `json:"to"`
			Label string `json:"label"`
		}
		sendAllowMu.Lock()
		out := make([]item, 0, len(sendAllowList))
		for j, l := range sendAllowList {
			out = append(out, item{j, l})
		}
		sendAllowMu.Unlock()
		sort.Slice(out, func(i, j int) bool { return out[i].To < out[j].To })
		sendJSON(w, http.StatusOK, map[string]any{"approved": out})
		return
	}
	if !spAuthed(w, r, http.MethodPost) {
		return
	}
	var body struct {
		To    string `json:"to"`
		Label string `json:"label"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&body); err != nil {
		sendJSON(w, http.StatusBadRequest, map[string]string{"error": "bad_request"})
		return
	}
	to, err := normalizeRecipient(body.To)
	if err != nil {
		sendJSON(w, http.StatusBadRequest, map[string]string{"error": "bad_recipient"})
		return
	}
	sendApprove(to.String(), strings.TrimSpace(body.Label))
	sendJSON(w, http.StatusOK, map[string]any{"ok": true, "approved": to.String()})
}

func handleSendRemove(w http.ResponseWriter, r *http.Request) {
	sendInit()
	if !spAuthed(w, r, http.MethodPost) {
		return
	}
	var body struct {
		To string `json:"to"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&body); err != nil {
		sendJSON(w, http.StatusBadRequest, map[string]string{"error": "bad_request"})
		return
	}
	to, err := normalizeRecipient(body.To)
	if err != nil {
		sendJSON(w, http.StatusBadRequest, map[string]string{"error": "bad_recipient"})
		return
	}
	sendRevoke(to.String())
	sendJSON(w, http.StatusOK, map[string]any{"ok": true, "removed": to.String()})
}

func handleSendLog(w http.ResponseWriter, r *http.Request) {
	sendInit()
	if !spAuthed(w, r, http.MethodGet) {
		return
	}
	sndMu.Lock()
	out := append([]sendLogEntry(nil), sendRing...)
	sndMu.Unlock()
	sendJSON(w, http.StatusOK, map[string]any{"sends": out})
}

func registerSend() {
	go sendInit()
	http.HandleFunc("/send", handleSend)
	http.HandleFunc("/send/allow", handleSendAllow)
	http.HandleFunc("/send/allow/remove", handleSendRemove)
	http.HandleFunc("/send/log", handleSendLog)
	log.Println("send: /send enabled for approved recipients only")
}
