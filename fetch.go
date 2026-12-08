package main

// POST /media/fetch  (Bearer = same key as /media/send)
//   {"direct_path":"/v/t62…","media_key":"<b64>","enc_sha256":"<b64>","sha256":"<b64>","type":"document|image|video|audio|sticker"}
// Downloads and decrypts one WhatsApp attachment with keys taken from the vault or a phone backup,
// and returns the raw file bytes. Read-only: it never sends anything.

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
)

type fetchReq struct {
	DirectPath string `json:"direct_path"`
	MediaKey   string `json:"media_key"`
	EncSHA256  string `json:"enc_sha256"`
	SHA256     string `json:"sha256"`
	Type       string `json:"type"`
}

var fetchTypes = map[string]whatsmeow.MediaType{
	"document": whatsmeow.MediaDocument,
	"image":    whatsmeow.MediaImage,
	"video":    whatsmeow.MediaVideo,
	"audio":    whatsmeow.MediaAudio,
	"sticker":  whatsmeow.MediaImage,
}

var fetchMMS = map[string]string{"document": "document", "image": "image", "video": "video", "audio": "audio", "sticker": "image"}

func b64(s string) []byte {
	if s == "" {
		return nil
	}
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		return b
	}
	b, _ := base64.URLEncoding.DecodeString(s)
	return b
}

// dlMsg is the part of an image/video/audio/document message needed to fetch it later via /media/fetch.
type dlMsg interface {
	GetDirectPath() string
	GetMediaKey() []byte
	GetFileEncSHA256() []byte
	GetFileSHA256() []byte
}

// withKeys adds download keys to a vault media record so the attachment can be fetched later.
func withKeys(md map[string]any, d dlMsg) map[string]any {
	if md == nil || d == nil || d.GetDirectPath() == "" || len(d.GetMediaKey()) != 32 {
		return md
	}
	enc := base64.StdEncoding.EncodeToString
	md["direct_path"] = d.GetDirectPath()
	md["media_key"] = enc(d.GetMediaKey())
	md["enc_sha256"] = enc(d.GetFileEncSHA256())
	md["sha256"] = enc(d.GetFileSHA256())
	return md
}

func registerFetch() {
	http.HandleFunc("/media/fetch", func(w http.ResponseWriter, r *http.Request) {
		key := postKey()
		if key == "" {
			http.NotFound(w, r)
			return
		}
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if r.Method != http.MethodPost || subtle.ConstantTimeCompare([]byte(got), []byte(key)) != 1 {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		var q fetchReq
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&q); err != nil ||
			!strings.HasPrefix(q.DirectPath, "/") || len(b64(q.MediaKey)) != 32 {
			http.Error(w, `{"error":"bad_request"}`, http.StatusBadRequest)
			return
		}
		mt, ok := fetchTypes[q.Type]
		if !ok {
			http.Error(w, `{"error":"bad_type"}`, http.StatusBadRequest)
			return
		}
		if !(waTransport{}).Connected() {
			http.Error(w, `{"error":"whatsapp_not_connected"}`, http.StatusServiceUnavailable)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
		defer cancel()
		data, err := cli.DownloadMediaWithPath(ctx, q.DirectPath, b64(q.EncSHA256), b64(q.SHA256), b64(q.MediaKey), mt, fetchMMS[q.Type], q.SHA256 == "")
		if err != nil {
			http.Error(w, `{"error":"download_failed"}`, http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(data)
	})
}
