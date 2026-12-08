package main

// Vault capture: every message Tafari's WhatsApp link sees (all chats, groups and DMs, including
// messages Ken sends from his phone) is queued and pushed in batches to the Cloudflare Worker vault
// (D1). Capture never blocks or breaks the event loop: a full queue drops the newest message and
// counts it. Configure with TAFARI_VAULT_URL (Worker base URL) and TAFARI_VAULT_KEY (its INGEST_KEY).

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

const (
	vaultQueueMax   = 5000
	vaultBatchMax   = 100
	vaultFlushEvery = 2 * time.Second
	vaultNameTTL    = time.Hour
)

type vaultRec struct {
	WAID       string         `json:"wa_id"`
	Chat       string         `json:"chat"`
	ChatName   string         `json:"chat_name,omitempty"`
	IsGroup    bool           `json:"is_group"`
	Sender     string         `json:"sender,omitempty"`
	SenderName string         `json:"sender_name,omitempty"`
	FromMe     bool           `json:"from_me"`
	TS         int64          `json:"ts"`
	Kind       string         `json:"kind"`
	Text       string         `json:"text,omitempty"`
	Media      map[string]any `json:"media,omitempty"`
	Source     string         `json:"source"`
}

var (
	vaultCh      = make(chan vaultRec, vaultQueueMax)
	vaultOnce    sync.Once
	vaultQueued  atomic.Int64
	vaultSent    atomic.Int64
	vaultDropped atomic.Int64
	vaultFailed  atomic.Int64
	vaultLastErr atomic.Value // string

	vaultNameMu sync.Mutex
	vaultNames  = map[string]vaultName{}
)

type vaultName struct {
	name string
	at   time.Time
}

func vaultURL() string {
	return strings.TrimRight(strings.TrimSpace(os.Getenv("TAFARI_VAULT_URL")), "/")
}
func vaultKey() string { return strings.TrimSpace(os.Getenv("TAFARI_VAULT_KEY")) }
func vaultEnabled() bool {
	return vaultURL() != "" && vaultKey() != ""
}

// vaultClassify returns the message kind, its text (caption for media) and media details.
// Pure, so it can be tested.
func vaultClassify(msg *waE2E.Message) (kind, text string, media map[string]any) {
	if msg == nil {
		return "other", "", nil
	}
	text = messageText(msg)
	m := func(mime string, size uint64, name, caption string) map[string]any {
		out := map[string]any{}
		if mime != "" {
			out["mimetype"] = mime
		}
		if size > 0 {
			out["size"] = size
		}
		if name != "" {
			out["filename"] = name
		}
		if caption != "" {
			out["caption"] = caption
		}
		return out
	}
	switch {
	case msg.GetImageMessage() != nil:
		i := msg.GetImageMessage()
		return "image", i.GetCaption(), withKeys(m(i.GetMimetype(), i.GetFileLength(), "", i.GetCaption()), i)
	case msg.GetVideoMessage() != nil:
		v := msg.GetVideoMessage()
		return "video", v.GetCaption(), withKeys(m(v.GetMimetype(), v.GetFileLength(), "", v.GetCaption()), v)
	case msg.GetAudioMessage() != nil:
		a := msg.GetAudioMessage()
		k := "audio"
		if a.GetPTT() {
			k = "voice"
		}
		md := withKeys(m(a.GetMimetype(), a.GetFileLength(), "", ""), a)
		md["seconds"] = a.GetSeconds()
		return k, "", md
	case msg.GetDocumentMessage() != nil:
		d := msg.GetDocumentMessage()
		return "document", d.GetCaption(), withKeys(m(d.GetMimetype(), d.GetFileLength(), d.GetFileName(), d.GetCaption()), d)
	case msg.GetStickerMessage() != nil:
		return "sticker", "", m(msg.GetStickerMessage().GetMimetype(), 0, "", "")
	case msg.GetLocationMessage() != nil:
		l := msg.GetLocationMessage()
		return "location", l.GetName(), map[string]any{"lat": l.GetDegreesLatitude(), "lng": l.GetDegreesLongitude()}
	case msg.GetContactMessage() != nil:
		return "contact", msg.GetContactMessage().GetDisplayName(), nil
	case msg.GetPollCreationMessage() != nil:
		return "poll", msg.GetPollCreationMessage().GetName(), nil
	}
	if text != "" {
		return "text", text, nil
	}
	return "other", "", nil
}

func vaultEnqueue(r vaultRec) {
	select {
	case vaultCh <- r:
		vaultQueued.Add(1)
	default:
		vaultDropped.Add(1)
	}
}

// vaultCapture is called from eventHandler for every live message. It must never panic or block.
func vaultCapture(m *events.Message) {
	defer func() { _ = recover() }()
	if !vaultEnabled() || m == nil || m.Message == nil {
		return
	}
	chat := m.Info.Chat.String()
	if m.Info.Chat.Server == types.BroadcastServer { // status@broadcast holds other people's statuses
		return
	}
	kind, text, media := vaultClassify(m.Message)
	if kind == "other" {
		return // protocol, reaction, key-distribution and similar housekeeping messages
	}
	sender := m.Info.Sender.User
	if !m.Info.SenderAlt.IsEmpty() {
		sender = m.Info.SenderAlt.User
	}
	vaultEnqueue(vaultRec{
		WAID: m.Info.ID, Chat: chat, IsGroup: m.Info.IsGroup, Sender: sender,
		SenderName: m.Info.PushName, FromMe: m.Info.IsFromMe, TS: m.Info.Timestamp.Unix(),
		Kind: kind, Text: text, Media: media, Source: "live",
	})
}

// vaultCaptureHistory stores whatever history WhatsApp pushes to this linked device. WhatsApp only
// sends it when a device is first paired, so most of the time this is a no-op.
func vaultCaptureHistory(h *events.HistorySync) {
	defer func() { _ = recover() }()
	if !vaultEnabled() || h == nil || h.Data == nil {
		return
	}
	go func() {
		defer func() { _ = recover() }()
		n := 0
		for _, c := range h.Data.GetConversations() {
			chat := c.GetID()
			if chat == "" || strings.HasPrefix(chat, "status@") {
				continue
			}
			name := c.GetDisplayName()
			if name == "" {
				name = c.GetName()
			}
			for _, hm := range c.GetMessages() {
				wm := hm.GetMessage()
				if wm == nil || wm.GetMessage() == nil || wm.GetKey() == nil {
					continue
				}
				kind, text, media := vaultClassify(wm.GetMessage())
				if kind == "other" {
					continue
				}
				sender := wm.GetParticipant()
				if sender == "" {
					sender = wm.GetKey().GetParticipant()
				}
				if i := strings.Index(sender, "@"); i > 0 {
					sender = sender[:i]
				}
				rec := vaultRec{
					WAID: wm.GetKey().GetID(), Chat: chat, ChatName: name, IsGroup: strings.HasSuffix(chat, "@g.us"),
					Sender: sender, SenderName: wm.GetPushName(), FromMe: wm.GetKey().GetFromMe(),
					TS: int64(wm.GetMessageTimestamp()), Kind: kind, Text: text, Media: media, Source: "history",
				}
				vaultCh <- rec // blocking: history can be large and the sender drains steadily
				vaultQueued.Add(1)
				n++
			}
		}
		log.Printf("vault: queued %d history messages", n)
	}()
}

// vaultChatName resolves a chat's display name, cached for an hour. Called only from the sender loop.
func vaultChatName(chat string, isGroup bool, fallback string) string {
	vaultNameMu.Lock()
	if v, ok := vaultNames[chat]; ok && time.Since(v.at) < vaultNameTTL {
		vaultNameMu.Unlock()
		return v.name
	}
	vaultNameMu.Unlock()
	name := ""
	if cli != nil {
		if jid, err := types.ParseJID(chat); err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			if isGroup {
				if gi, err := cli.GetGroupInfo(ctx, jid); err == nil && gi != nil {
					name = gi.Name
				}
			} else if cli.Store != nil && cli.Store.Contacts != nil {
				if ci, err := cli.Store.Contacts.GetContact(ctx, jid); err == nil {
					switch {
					case ci.FullName != "":
						name = ci.FullName
					case ci.PushName != "":
						name = ci.PushName
					case ci.BusinessName != "":
						name = ci.BusinessName
					}
				}
			}
			cancel()
		}
	}
	if name == "" {
		name = fallback
	}
	if name != "" {
		vaultNameMu.Lock()
		vaultNames[chat] = vaultName{name: name, at: time.Now()}
		vaultNameMu.Unlock()
	}
	return name
}

// vaultPost sends one batch to the Worker. Pure of globals except env, so it can be tested.
func vaultPost(batch []vaultRec) error {
	body, err := json.Marshal(map[string]any{"messages": batch})
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPost, vaultURL()+"/ingest", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+vaultKey())
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		return fmt.Errorf("vault HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}

func vaultLoop() {
	t := time.NewTicker(vaultFlushEvery)
	defer t.Stop()
	var batch []vaultRec
	flush := func() {
		if len(batch) == 0 {
			return
		}
		for i := range batch {
			if batch[i].ChatName == "" {
				batch[i].ChatName = vaultChatName(batch[i].Chat, batch[i].IsGroup, "")
			}
		}
		delay := 2 * time.Second
		for attempt := 1; ; attempt++ {
			err := vaultPost(batch)
			if err == nil {
				vaultSent.Add(int64(len(batch)))
				batch = batch[:0]
				return
			}
			vaultFailed.Add(1)
			vaultLastErr.Store(err.Error())
			log.Printf("vault: post failed (attempt %d, %d queued): %v", attempt, len(batch), err)
			if attempt >= 8 { // keep the batch for the next tick rather than spin forever
				return
			}
			time.Sleep(delay)
			if delay < 60*time.Second {
				delay *= 2
			}
		}
	}
	for {
		select {
		case r := <-vaultCh:
			batch = append(batch, r)
			if len(batch) >= vaultBatchMax {
				flush()
			}
		case <-t.C:
			flush()
		}
	}
}

func registerVault() {
	if !vaultEnabled() {
		log.Println("vault: disabled (TAFARI_VAULT_URL / TAFARI_VAULT_KEY not set)")
		return
	}
	vaultOnce.Do(func() { go vaultLoop() })
	log.Printf("vault: capturing all chats to %s", vaultURL())
	http.HandleFunc("/vault/status", func(w http.ResponseWriter, r *http.Request) {
		if !spAuthed(w, r, http.MethodGet) {
			return
		}
		last, _ := vaultLastErr.Load().(string)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"enabled": true, "queued_total": vaultQueued.Load(), "sent": vaultSent.Load(),
			"dropped": vaultDropped.Load(), "post_failures": vaultFailed.Load(),
			"waiting": len(vaultCh), "last_error": last,
		})
	})
}
