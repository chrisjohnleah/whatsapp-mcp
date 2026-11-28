package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

// WhatsApp's published limits for changing a sent message (Help Center, "How
// to edit messages" and "How to delete messages"): an edit within 15 minutes,
// delete for everyone within about 2 days. whatsmeow's own EditWindow is a
// looser 20 minutes, so the Help Center's 15 is the one enforced here, and
// whatsmeow defines no delete limit.
const (
	editWindow   = 15 * time.Minute
	revokeWindow = 48 * time.Hour
)

// OwnMessageRequest is the request body for /api/edit and /api/revoke.
type OwnMessageRequest struct {
	ChatJID   string `json:"chat_jid"`
	MessageID string `json:"message_id"`
	Text      string `json:"text,omitempty"` // /api/edit only: the new text
}

// ownMessage is the stored row of a message we sent.
type ownMessage struct {
	Sent      time.Time
	MediaType string
	Content   string
}

// OwnMessage returns the stored row for messageID in chatJID, or nil when there
// is none we may change: missing, in another chat, someone else's, or already
// deleted. This is the authority on "a message we sent"; the MCP server's own
// pre-check only gives a clearer error.
func (store *MessageStore) OwnMessage(messageID, chatJID string) (*ownMessage, error) {
	var m ownMessage
	var media, content sql.NullString
	err := store.db.QueryRow(
		`SELECT timestamp, media_type, content FROM messages
		 WHERE id = ? AND chat_jid = ? AND is_from_me = 1 AND deleted_at IS NULL`,
		messageID, chatJID,
	).Scan(&m.Sent, &media, &content)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	m.MediaType, m.Content = media.String, content.String
	return &m, nil
}

// ownMessageAudit receives one JSON line per edit or delete attempt, refused
// ones included, so staff mistakes stay reviewable in the bridge log. It is the
// one place message text is logged on purpose; /api/send never logs bodies.
var ownMessageAudit io.Writer = os.Stdout

type ownMessageAuditEntry struct {
	Time      string `json:"time"`
	Action    string `json:"action"` // "edit" or "delete"
	ChatJID   string `json:"chat_jid"`
	MessageID string `json:"message_id"`
	OldText   string `json:"old_text"`
	NewText   string `json:"new_text"`
	Result    string `json:"result"`
}

func auditOwnMessage(action, chat, id, oldText, newText, result string) {
	line, _ := json.Marshal(ownMessageAuditEntry{
		Time: time.Now().UTC().Format(time.RFC3339), Action: action, ChatJID: chat,
		MessageID: id, OldText: oldText, NewText: newText, Result: result,
	})
	_, _ = fmt.Fprintf(ownMessageAudit, "[own-message-audit] %s\n", line) // a failed log write must not fail the request
}

// registerOwnMessageEndpoints adds /api/edit (new text for one of our text
// messages) and /api/revoke (delete one of our messages for everyone). Our
// own sends never come back as events, so the store is updated here, the
// same way an edit or revoke from another of our devices is recorded.
func registerOwnMessageEndpoints(mux *http.ServeMux, auth func(http.HandlerFunc) http.HandlerFunc, client *whatsmeow.Client, store *MessageStore) {
	mux.HandleFunc("/api/edit", auth(func(w http.ResponseWriter, r *http.Request) {
		changeOwnMessage(w, r, client, store, false)
	}))
	mux.HandleFunc("/api/revoke", auth(func(w http.ResponseWriter, r *http.Request) {
		changeOwnMessage(w, r, client, store, true)
	}))
}

func changeOwnMessage(w http.ResponseWriter, r *http.Request, client *whatsmeow.Client, store *MessageStore, revoke bool) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req OwnMessageRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ChatJID == "" || req.MessageID == "" ||
		(!revoke && strings.TrimSpace(req.Text) == "") {
		http.Error(w, "chat_jid, message_id and (for an edit) text are required", http.StatusBadRequest)
		return
	}
	chatJID, err := types.ParseJID(req.ChatJID)
	if err != nil {
		http.Error(w, fmt.Sprintf("Invalid chat_jid: %v", err), http.StatusBadRequest)
		return
	}
	chatJID = chatJID.ToNonAD()
	chat := chatJID.String() // the form messages.chat_jid is stored in
	action, window, limit, newText := "edit", editWindow, "15 minutes", req.Text
	if revoke {
		action, window, limit, newText = "delete", revokeWindow, "2 days", ""
	}
	oldText := ""
	refuse := func(code int, reason string) {
		auditOwnMessage(action, chat, req.MessageID, oldText, newText, "refused: "+reason)
		http.Error(w, reason, code)
	}

	if !revoke && internalProtocolReason(req.Text) != "" {
		refuse(http.StatusForbidden, "outbound blocked: internal protocol")
		return
	}
	own, err := store.OwnMessage(req.MessageID, chat)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if own == nil {
		refuse(http.StatusNotFound, "Not a message we sent in this chat, or already deleted")
		return
	}
	oldText = own.Content
	switch {
	case own.MediaType == "reaction":
		refuse(http.StatusBadRequest, "A reaction cannot be edited or deleted; remove it with send_reaction")
	case !revoke && own.MediaType != "":
		refuse(http.StatusBadRequest, "Only text messages can be edited")
	case !revoke && own.Content == req.Text:
		refuse(http.StatusBadRequest, "The new text is the same as the current text")
	case time.Since(own.Sent) > window:
		refuse(http.StatusConflict, fmt.Sprintf("Too late: WhatsApp allows this within %s of sending, and this message was sent %s ago",
			limit, time.Since(own.Sent).Round(time.Minute)))
	case !client.IsConnected():
		refuse(http.StatusServiceUnavailable, "Not connected to WhatsApp")
	default:
		sendOwnMessageChange(w, client, store, revoke, chatJID, chat, req, own)
	}
}

// sendOwnMessageChange sends the edit or revoke for a row that passed every check.
func sendOwnMessageChange(w http.ResponseWriter, client *whatsmeow.Client, store *MessageStore, revoke bool, chatJID types.JID, chat string, req OwnMessageRequest, own *ownMessage) {
	action, newText := "edit", req.Text
	if revoke {
		action, newText = "delete", ""
	}
	target := chatJID
	if chatJID.Server == types.DefaultUserServer { // address a DM as /api/send does (phone JID -> LID)
		if resolved, err := resolveRecipientJID(client, chat); err == nil {
			target = resolved
		}
	}
	var msg *waProto.Message
	if revoke {
		msg = client.BuildRevoke(target, types.EmptyJID, req.MessageID)
	} else {
		msg = client.BuildEdit(target, req.MessageID, &waProto.Message{Conversation: proto.String(req.Text)})
	}
	resp, err := client.SendMessage(context.Background(), target, msg)
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		auditOwnMessage(action, chat, req.MessageID, own.Content, newText, "failed: "+err.Error())
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	result := "ok"
	if revoke {
		err = store.MarkMessageDeleted(req.MessageID, chat, resp.Timestamp)
	} else {
		// Our own edit: is_from_me=1 passes the author check added in #5.
		_, err = store.MarkMessageEdited(req.MessageID, chat, newText, resp.Timestamp, true, "")
	}
	if err != nil {
		result = "ok, but the store was not updated: " + err.Error()
		fmt.Printf("Sent, but failed to record it in the store: %v\n", err)
	}
	auditOwnMessage(action, chat, req.MessageID, own.Content, newText, result)
	_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
}
