package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

// Media posting for campaigns.
//
//	POST /status/post  {"media_url":"https://…mp4","kind":"video","caption":"…","seconds":56,"thumb_url":"https://…jpg"}
//	POST /media/send   {"phones":["+2547…","1203…@g.us"],"media_url":"…","kind":"video","caption":"…","seconds":56}
//
// Authorization: Bearer $TAFARI_POST_KEY (falls back to $TAFARI_OTP_KEY). Disabled (404) when neither is set.
// /media/send runs in the background, one recipient at a time with a 15–30 s gap, max 60 per call,
// so the number is not flagged for bulk sending. Phone numbers are never logged, only counts.

const maxMedia = 64 << 20

var phoneRe = regexp.MustCompile(`^\+?[1-9][0-9]{7,14}$`)
var groupRe = regexp.MustCompile(`^[0-9]+(-[0-9]+)?@g\.us$`)

type mediaReq struct {
	Phones   []string `json:"phones"`
	MediaURL string   `json:"media_url"`
	ThumbURL string   `json:"thumb_url"`
	Kind     string   `json:"kind"`
	Caption  string   `json:"caption"`
	Seconds  uint32   `json:"seconds"`
}

func postKey() string {
	if k := os.Getenv("TAFARI_POST_KEY"); k != "" {
		return k
	}
	return os.Getenv("TAFARI_OTP_KEY")
}

func fetch(ctx context.Context, url string) ([]byte, string, error) {
	if !strings.HasPrefix(url, "https://") {
		return nil, "", fmt.Errorf("media_url must be https")
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	resp, err := (&http.Client{Timeout: 2 * time.Minute}).Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, "", fmt.Errorf("media fetch status %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxMedia+1))
	if err == nil && len(b) > maxMedia {
		err = fmt.Errorf("media larger than 64 MB")
	}
	return b, resp.Header.Get("Content-Type"), err
}

// buildMedia downloads and uploads the media once; the message can be sent to many chats.
func buildMedia(ctx context.Context, r mediaReq) (*waE2E.Message, error) {
	data, ctype, err := fetch(ctx, r.MediaURL)
	if err != nil {
		return nil, err
	}
	var thumb []byte
	if r.ThumbURL != "" {
		thumb, _, _ = fetch(ctx, r.ThumbURL)
	}
	switch r.Kind {
	case "video":
		up, err := cli.Upload(ctx, data, whatsmeow.MediaVideo)
		if err != nil {
			return nil, err
		}
		return &waE2E.Message{VideoMessage: &waE2E.VideoMessage{
			Caption: proto.String(r.Caption), Mimetype: proto.String("video/mp4"),
			URL: &up.URL, DirectPath: &up.DirectPath, MediaKey: up.MediaKey,
			FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: &up.FileLength,
			Seconds: proto.Uint32(r.Seconds), JPEGThumbnail: thumb,
		}}, nil
	case "image":
		if ctype == "" || !strings.HasPrefix(ctype, "image/") {
			ctype = "image/jpeg"
		}
		up, err := cli.Upload(ctx, data, whatsmeow.MediaImage)
		if err != nil {
			return nil, err
		}
		return &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
			Caption: proto.String(r.Caption), Mimetype: proto.String(ctype),
			URL: &up.URL, DirectPath: &up.DirectPath, MediaKey: up.MediaKey,
			FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: &up.FileLength,
			JPEGThumbnail: thumb,
		}}, nil
	}
	return nil, fmt.Errorf(`kind must be "video" or "image"`)
}

func authed(w http.ResponseWriter, r *http.Request) (mediaReq, bool) {
	var m mediaReq
	key := postKey()
	if key == "" {
		http.NotFound(w, r)
		return m, false
	}
	got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if r.Method != http.MethodPost || subtle.ConstantTimeCompare([]byte(got), []byte(key)) != 1 {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return m, false
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&m); err != nil || m.MediaURL == "" {
		http.Error(w, `{"error":"bad_request"}`, http.StatusBadRequest)
		return m, false
	}
	if !(waTransport{}).Connected() {
		http.Error(w, `{"error":"whatsapp_not_connected"}`, http.StatusServiceUnavailable)
		return m, false
	}
	return m, true
}

var sendMu sync.Mutex // one campaign send at a time

func registerMedia() {
	http.HandleFunc("/status/post", func(w http.ResponseWriter, r *http.Request) {
		m, ok := authed(w, r)
		if !ok {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 4*time.Minute)
		defer cancel()
		msg, err := buildMedia(ctx, m)
		if err != nil {
			http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusBadGateway)
			return
		}
		resp, err := cli.SendMessage(ctx, types.StatusBroadcastJID, msg)
		if err != nil {
			http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusBadGateway)
			return
		}
		log.Printf("status posted (%s)", m.Kind)
		_ = json.NewEncoder(w).Encode(map[string]string{"id": resp.ID})
	})
	http.HandleFunc("/media/send", func(w http.ResponseWriter, r *http.Request) {
		m, ok := authed(w, r)
		if !ok {
			return
		}
		if len(m.Phones) == 0 || len(m.Phones) > 60 {
			http.Error(w, `{"error":"phones must have 1-60 numbers"}`, http.StatusBadRequest)
			return
		}
		for _, p := range m.Phones {
			if !phoneRe.MatchString(p) && !groupRe.MatchString(p) {
				http.Error(w, `{"error":"bad phone format"}`, http.StatusBadRequest)
				return
			}
		}
		if !sendMu.TryLock() {
			http.Error(w, `{"error":"a send is already running"}`, http.StatusConflict)
			return
		}
		go func() {
			defer sendMu.Unlock()
			ctx := context.Background()
			bctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
			msg, err := buildMedia(bctx, m)
			cancel()
			if err != nil {
				log.Printf("media/send: build failed: %v", err)
				return
			}
			sent, failed := 0, 0
			for i, p := range m.Phones {
				if i > 0 {
					time.Sleep(time.Duration(15+rand.Intn(16)) * time.Second)
				}
				jid := types.NewJID(strings.TrimPrefix(p, "+"), types.DefaultUserServer)
				if groupRe.MatchString(p) {
					jid, _ = types.ParseJID(p)
				}
				if _, err := cli.SendMessage(ctx, jid, msg); err != nil {
					failed++
				} else {
					sent++
				}
			}
			log.Printf("media/send done: %d sent, %d failed", sent, failed)
		}()
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]int{"queued": len(m.Phones)})
	})
}
