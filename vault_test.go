package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

func TestVaultClassify(t *testing.T) {
	cases := []struct {
		name     string
		msg      *waE2E.Message
		wantKind string
		wantText string
	}{
		{"plain text", &waE2E.Message{Conversation: proto.String("hi")}, "text", "hi"},
		{"image caption", &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: proto.String("look"), Mimetype: proto.String("image/jpeg")}}, "image", "look"},
		{"voice note", &waE2E.Message{AudioMessage: &waE2E.AudioMessage{PTT: proto.Bool(true), Seconds: proto.Uint32(7)}}, "voice", ""},
		{"audio file", &waE2E.Message{AudioMessage: &waE2E.AudioMessage{}}, "audio", ""},
		{"document", &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{FileName: proto.String("a.pdf")}}, "document", ""},
		{"sticker", &waE2E.Message{StickerMessage: &waE2E.StickerMessage{}}, "sticker", ""},
		{"housekeeping", &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{}}, "other", ""},
	}
	for _, c := range cases {
		k, txt, _ := vaultClassify(c.msg)
		if k != c.wantKind || txt != c.wantText {
			t.Errorf("%s: got (%q,%q) want (%q,%q)", c.name, k, txt, c.wantKind, c.wantText)
		}
	}
	if k, _, _ := vaultClassify(nil); k != "other" {
		t.Errorf("nil message should be other, got %q", k)
	}
	_, _, media := vaultClassify(&waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{FileName: proto.String("a.pdf"), Mimetype: proto.String("application/pdf")}})
	if media["filename"] != "a.pdf" || media["mimetype"] != "application/pdf" {
		t.Errorf("document media details wrong: %v", media)
	}
}

func TestVaultPostSendsKeyAndShape(t *testing.T) {
	var gotAuth, gotPath string
	var got struct {
		Messages []vaultRec `json:"messages"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotPath = r.Header.Get("Authorization"), r.URL.Path
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &got)
		w.WriteHeader(200)
	}))
	defer srv.Close()
	t.Setenv("TAFARI_VAULT_URL", srv.URL+"/")
	t.Setenv("TAFARI_VAULT_KEY", "k123")
	rec := vaultRec{WAID: "A1", Chat: "x@g.us", IsGroup: true, TS: 1796000000, Kind: "text", Text: "hi", Source: "live"}
	if err := vaultPost([]vaultRec{rec}); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/ingest" || gotAuth != "Bearer k123" {
		t.Errorf("path %q auth %q", gotPath, gotAuth)
	}
	if len(got.Messages) != 1 || got.Messages[0].WAID != "A1" || got.Messages[0].Text != "hi" {
		t.Errorf("body not as sent: %+v", got.Messages)
	}
}

func TestVaultPostReportsServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"unauthorized"}`, 401)
	}))
	defer srv.Close()
	t.Setenv("TAFARI_VAULT_URL", srv.URL)
	t.Setenv("TAFARI_VAULT_KEY", "bad")
	if err := vaultPost([]vaultRec{{WAID: "A1", Chat: "x"}}); err == nil {
		t.Error("expected an error on HTTP 401")
	}
}

func TestVaultDisabledWithoutConfig(t *testing.T) {
	t.Setenv("TAFARI_VAULT_URL", "")
	t.Setenv("TAFARI_VAULT_KEY", "")
	if vaultEnabled() {
		t.Error("vault must be off when unconfigured")
	}
	before := vaultQueued.Load()
	vaultCapture(nil) // must not panic or queue
	if vaultQueued.Load() != before {
		t.Error("nothing should be queued when disabled")
	}
}
