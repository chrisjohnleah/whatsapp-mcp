package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const ownTestChat = "15551234567@s.whatsapp.net"

func TestOwnMessage_FoundOnlyForOurLiveMessages(t *testing.T) {
	store := newTestMessageStore(t)
	at := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
	if err := store.StoreMessage("m1", ownTestChat, "15551234567", "hi", at, true, "", "", "", nil, nil, nil, 0, ""); err != nil {
		t.Fatal(err)
	}
	if err := store.StoreMessage("m2", ownTestChat, "15551234567", "theirs", at, false, "", "", "", nil, nil, nil, 0, ""); err != nil {
		t.Fatal(err)
	}
	got, err := store.OwnMessage("m1", ownTestChat)
	if err != nil || got == nil || got.MediaType != "" || got.Content != "hi" || !got.Sent.Equal(at) {
		t.Fatalf("got %+v err=%v", got, err)
	}
	for name, id := range map[string]string{"someone else's": "m2", "unknown": "nope"} {
		if got, _ := store.OwnMessage(id, ownTestChat); got != nil {
			t.Errorf("%s message was found", name)
		}
	}
	if got, _ := store.OwnMessage("m1", "other@s.whatsapp.net"); got != nil {
		t.Error("found in another chat")
	}
	if err := store.MarkMessageDeleted("m1", ownTestChat, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got, _ := store.OwnMessage("m1", ownTestChat); got != nil {
		t.Error("found after delete")
	}
}

func TestOwnMessageEndpoints_RefuseBeforeSending(t *testing.T) {
	const token = "supersecrettoken1234567890abcdef"
	store := newTestMessageStore(t)
	now := time.Now()
	rows := []struct {
		id      string
		at      time.Time
		fromMe  bool
		media   string
		content string
		deleted bool
	}{
		{"fresh", now.Add(-time.Minute), true, "", "hi", false},
		{"photo", now.Add(-time.Minute), true, "image", "", false},
		{"react", now.Add(-time.Minute), true, "reaction", "👍", false},
		{"old", now.Add(-time.Hour), true, "", "hi", false},
		{"ancient", now.Add(-72 * time.Hour), true, "", "hi", false},
		{"theirs", now.Add(-time.Minute), false, "", "hi", false},
		{"gone", now.Add(-time.Minute), true, "", "hi", true},
	}
	for _, m := range rows {
		if err := store.StoreMessage(m.id, ownTestChat, "15551234567", m.content, m.at, m.fromMe, m.media, "", "", nil, nil, nil, 0, ""); err != nil {
			t.Fatal(err)
		}
		if m.deleted {
			if err := store.MarkMessageDeleted(m.id, ownTestChat, now); err != nil {
				t.Fatal(err)
			}
		}
	}
	var audit bytes.Buffer
	prevAudit := ownMessageAudit
	ownMessageAudit = &audit
	t.Cleanup(func() { ownMessageAudit = prevAudit })
	handler := newRESTMux(newTestClient(&mockLIDStore{}), store, 8080, token, nil)
	post := func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, req)
		return resp
	}
	body := func(id, text string) string {
		b, _ := json.Marshal(map[string]string{"chat_jid": ownTestChat, "message_id": id, "text": text})
		return string(b)
	}

	cases := []struct {
		name, path, body string
		want             int
	}{
		{"edit without text", "/api/edit", body("fresh", ""), http.StatusBadRequest},
		{"edit a photo", "/api/edit", body("photo", "x"), http.StatusBadRequest},
		{"edit to the same text", "/api/edit", body("fresh", "hi"), http.StatusBadRequest},
		{"edit after 15 minutes", "/api/edit", body("old", "x"), http.StatusConflict},
		{"edit someone else's", "/api/edit", body("theirs", "x"), http.StatusNotFound},
		{"edit a deleted one", "/api/edit", body("gone", "x"), http.StatusNotFound},
		{"edit with protocol text", "/api/edit", body("fresh", "WAKE_RESULT: done"), http.StatusForbidden},
		{"edit a reaction", "/api/edit", body("react", "x"), http.StatusBadRequest},
		{"delete a reaction", "/api/revoke", body("react", ""), http.StatusBadRequest},
		{"delete after 2 days", "/api/revoke", body("ancient", ""), http.StatusConflict},
		{"delete someone else's", "/api/revoke", body("theirs", ""), http.StatusNotFound},
		{"delete a deleted one", "/api/revoke", body("gone", ""), http.StatusNotFound},
		{"delete unknown id", "/api/revoke", body("missing", ""), http.StatusNotFound},
		{"delete a fixture id", "/api/revoke", body("MSG-0001", ""), http.StatusNotFound},
		{"delete from another chat", "/api/revoke", `{"chat_jid":"19995550000@s.whatsapp.net","message_id":"fresh"}`, http.StatusNotFound},
		{"delete without chat", "/api/revoke", `{"message_id":"fresh"}`, http.StatusBadRequest},
		// Passes every check, then stops at the unconnected client before anything is sent.
		{"edit a fresh one, bridge offline", "/api/edit", body("fresh", "hello"), http.StatusServiceUnavailable},
		{"delete a fresh one, bridge offline", "/api/revoke", body("fresh", ""), http.StatusServiceUnavailable},
		{"delete a photo, bridge offline", "/api/revoke", body("photo", ""), http.StatusServiceUnavailable},
	}
	for _, tc := range cases {
		if resp := post(tc.path, tc.body); resp.Code != tc.want {
			t.Errorf("%s: want %d, got %d (%s)", tc.name, tc.want, resp.Code, strings.TrimSpace(resp.Body.String()))
		}
	}

	// Nothing was sent, so no row changed.
	var edited, deleted int
	if err := store.db.QueryRow(`SELECT COUNT(edited_at), COUNT(deleted_at) FROM messages WHERE id != 'gone'`).Scan(&edited, &deleted); err != nil || edited != 0 || deleted != 0 {
		t.Errorf("rows changed without a send: edited=%d deleted=%d err=%v", edited, deleted, err)
	}

	// Every attempt is audited with its old and new text, refusals included.
	lines := strings.Split(strings.TrimSpace(audit.String()), "\n")
	var entry ownMessageAuditEntry
	var found bool
	for _, line := range lines {
		if !strings.HasPrefix(line, "[own-message-audit] ") {
			t.Fatalf("unexpected audit line %q", line)
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "[own-message-audit] ")), &entry); err != nil {
			t.Fatalf("audit line is not JSON: %q", line)
		}
		if entry.Action == "edit" && entry.MessageID == "old" {
			found = true
			if entry.ChatJID != ownTestChat || entry.OldText != "hi" || entry.NewText != "x" ||
				!strings.HasPrefix(entry.Result, "refused: Too late") || entry.Time == "" {
				t.Errorf("wrong audit entry %+v", entry)
			}
		}
	}
	if !found {
		t.Errorf("no audit line for the late edit in %q", audit.String())
	}
}
