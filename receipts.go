package main

// Delivery/read receipts for Tafari's own messages, a vault copy of what she sends, and a WhatsApp
// health check that tells the truth (/healthz only says the process is up).
//
//	GET /receipts   Authorization: Bearer $TAFARI_POST_KEY -> newest sends with delivered_at / read_at
//	GET /health/wa  -> 200 when WhatsApp is connected and logged in, otherwise 503 with the reason
//
// Message text is never stored with receipts. One-time codes (otp.go) are not tracked or copied.

import (
	"context"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

const (
	rcptKeep = 7 * 24 * time.Hour
	rcptMax  = 1000
)

type receipt struct {
	ID        string     `json:"id"`
	To        string     `json:"to"`
	Kind      string     `json:"kind"`
	SentAt    time.Time  `json:"sent_at"`
	Delivered *time.Time `json:"delivered_at,omitempty"` // groups: the first member
	Read      *time.Time `json:"read_at,omitempty"`      // absent if the reader has read receipts off
}

var (
	rcptMu sync.Mutex
	rcpts  = map[string]*receipt{}
	rcptDB = make(chan func(), 200) // one writer, so an insert always lands before its update
)

func rcptWrite(query string, args ...any) {
	select {
	case rcptDB <- func() {
		if sendDB != nil {
			if _, err := sendDB.Exec(query, args...); err != nil {
				log.Printf("receipts: write failed: %v", err)
			}
		}
	}:
	default:
		log.Println("receipts: write queue full, entry kept in memory only")
	}
}

func rcptTrack(id, to, kind string, at time.Time) {
	rcptMu.Lock()
	for k, r := range rcpts {
		if at.Sub(r.SentAt) > rcptKeep || len(rcpts) >= rcptMax {
			delete(rcpts, k)
		}
	}
	rcpts[id] = &receipt{ID: id, To: to, Kind: kind, SentAt: at}
	rcptMu.Unlock()
	rcptWrite(`INSERT INTO tafari_receipts (msg_id, jid, kind, sent_at) VALUES ($1,$2,$3,$4) ON CONFLICT (msg_id) DO NOTHING`, id, to, kind, at)
}

func rcptForget(id string) {
	rcptMu.Lock()
	delete(rcpts, id)
	rcptMu.Unlock()
	rcptWrite(`DELETE FROM tafari_receipts WHERE msg_id=$1`, id)
}

// rcptSelf reports whether a message went to Ken's own chat; replaced in tests.
var rcptSelf = func(to string) bool {
	if cli == nil || cli.Store.ID == nil {
		return false
	}
	lid := cli.Store.LID // replies in the self chat are addressed by LID
	return strings.HasPrefix(to, cli.Store.ID.User+"@") || (!lid.IsEmpty() && strings.HasPrefix(to, lid.User+"@"))
}

// onReceipt records delivery and read marks for messages Tafari sent; all other receipts are ignored.
// "sender" is how WhatsApp reports delivery to Ken's own other devices (messages to himself).
func onReceipt(v *events.Receipt) {
	var read bool
	switch v.Type {
	case types.ReceiptTypeDelivered, types.ReceiptTypeSender:
	case types.ReceiptTypeRead, types.ReceiptTypeReadSelf, types.ReceiptTypePlayed:
		read = true
	default:
		return
	}
	// Ken's phone and other devices also acknowledge what Tafari sends to other people. Those count
	// only for messages to himself.
	own := v.IsFromMe || v.Type == types.ReceiptTypeSender || v.Type == types.ReceiptTypeReadSelf
	at := v.Timestamp
	rcptMu.Lock()
	defer rcptMu.Unlock()
	for _, id := range v.MessageIDs {
		r := rcpts[id]
		if r == nil || (own && !rcptSelf(r.To)) || (r.Delivered != nil && (!read || r.Read != nil)) {
			continue
		}
		if r.Delivered == nil {
			r.Delivered = &at
		}
		if read && r.Read == nil {
			r.Read = &at
		}
		rcptWrite(`UPDATE tafari_receipts SET delivered_at=$2, read_at=$3 WHERE msg_id=$1`, id, r.Delivered, r.Read)
	}
}

// sendTracked is the one path for Tafari's text messages: send, watch for receipts, copy to the vault.
// The id is chosen first so a receipt that beats SendMessage's return is not lost.
func sendTracked(ctx context.Context, to types.JID, text, kind string) (string, error) {
	id := cli.GenerateMessageID()
	rcptTrack(id, to.String(), kind, time.Now())
	if _, err := cli.SendMessage(ctx, to, newText(text), whatsmeow.SendRequestExtra{ID: id}); err != nil {
		rcptForget(id)
		return "", err
	}
	vaultCopySent(ctx, id, to, text)
	return id, nil
}

// vaultCopySent adds an outgoing message to the vault (whatsmeow raises no event for our own sends),
// under the same chat id incoming messages use.
func vaultCopySent(ctx context.Context, id string, to types.JID, text string) {
	defer func() { _ = recover() }()
	if !vaultEnabled() || cli.Store.ID == nil {
		return
	}
	chat := to.ToNonAD()
	// The autopilot reads unsigned text in Ken's own chat as his instruction: never put one of hers there.
	if chat.User == cli.Store.ID.User && !strings.HasPrefix(text, signature) {
		return
	}
	if chat.Server == types.DefaultUserServer {
		if chat.User == cli.Store.ID.User && !cli.Store.LID.IsEmpty() {
			chat = cli.Store.LID.ToNonAD()
		} else if lid, err := cli.Store.LIDs.GetLIDForPN(ctx, chat); err == nil && !lid.IsEmpty() {
			chat = lid.ToNonAD()
		}
	}
	vaultEnqueue(vaultRec{
		WAID: id, Chat: chat.String(), IsGroup: chat.Server == types.GroupServer, Sender: cli.Store.ID.User,
		FromMe: true, TS: time.Now().Unix(), Kind: "text", Text: text, Source: "tafari",
	})
}

// ---------------------------------------------------------------- WhatsApp health

var (
	waMu      sync.Mutex
	waProblem string // last fatal reason; cleared on reconnect
)

func waNote(evt interface{}) {
	waMu.Lock()
	defer waMu.Unlock()
	switch v := evt.(type) {
	case *events.Connected, *events.PairSuccess:
		waProblem = ""
	case *events.LoggedOut:
		waProblem = "logged out: re-pair needed"
	case *events.TemporaryBan:
		waProblem = "temporary ban: " + v.String()
	case *events.ClientOutdated:
		waProblem = "client outdated: update whatsmeow and redeploy"
	case *events.ConnectFailure:
		waProblem = "connect failure: " + v.Reason.String()
	}
}

func handleHealthWA(w http.ResponseWriter, _ *http.Request) {
	waMu.Lock()
	problem := waProblem
	waMu.Unlock()
	ok := cli != nil && cli.IsConnected() && cli.IsLoggedIn()
	code := http.StatusOK
	if !ok {
		code = http.StatusServiceUnavailable
		if problem == "" {
			problem = "not connected"
		}
	}
	sendJSON(w, code, map[string]any{"ok": ok, "problem": problem})
}

func handleReceipts(w http.ResponseWriter, r *http.Request) {
	if !spAuthed(w, r, http.MethodGet) {
		return
	}
	rcptMu.Lock()
	out := make([]receipt, 0, len(rcpts))
	for _, v := range rcpts {
		out = append(out, *v)
	}
	rcptMu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].SentAt.After(out[j].SentAt) })
	if len(out) > 50 {
		out = out[:50]
	}
	sendJSON(w, http.StatusOK, out)
}

// rcptLoad creates the table and reloads recent sends, so receipts still match after a restart.
func rcptLoad() {
	sendInit()
	if sendDB == nil {
		return
	}
	if _, err := sendDB.Exec(`CREATE TABLE IF NOT EXISTS tafari_receipts (msg_id TEXT PRIMARY KEY, jid TEXT NOT NULL, kind TEXT NOT NULL, sent_at TIMESTAMPTZ NOT NULL, delivered_at TIMESTAMPTZ, read_at TIMESTAMPTZ)`); err != nil {
		log.Printf("receipts: table unavailable, memory only: %v", err)
		return
	}
	rows, err := sendDB.Query(`SELECT msg_id, jid, kind, sent_at, delivered_at, read_at FROM tafari_receipts WHERE sent_at > $1 ORDER BY sent_at DESC LIMIT $2`, time.Now().Add(-rcptKeep), rcptMax)
	if err != nil {
		log.Printf("receipts: reload failed: %v", err)
		return
	}
	defer rows.Close()
	rcptMu.Lock()
	defer rcptMu.Unlock()
	for rows.Next() {
		var v receipt
		if rows.Scan(&v.ID, &v.To, &v.Kind, &v.SentAt, &v.Delivered, &v.Read) == nil && rcpts[v.ID] == nil {
			rcpts[v.ID] = &v
		}
	}
}

func registerReceipts() {
	go func() {
		rcptLoad()
		for write := range rcptDB {
			write()
		}
	}()
	http.HandleFunc("/receipts", handleReceipts)
	http.HandleFunc("/health/wa", handleHealthWA)
}
