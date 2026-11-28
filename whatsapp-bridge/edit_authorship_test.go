package main

import (
	"database/sql"
	"testing"
	"time"

	waProto "go.mau.fi/whatsmeow/binary/proto"
	waCommon "go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

// authorEditEvent is a MESSAGE_EDIT of targetID sent by editor in chat.
func authorEditEvent(chat, editor types.JID, fromMe bool, targetID, text string, ts time.Time) *events.Message {
	editType := waProto.ProtocolMessage_MESSAGE_EDIT
	return &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: chat, Sender: editor, IsFromMe: fromMe, IsGroup: chat.Server == types.GroupServer},
			ID:            "edit-" + targetID + ts.String(),
			Timestamp:     ts,
		},
		Message: &waProto.Message{ProtocolMessage: &waProto.ProtocolMessage{
			Type:          &editType,
			Key:           &waCommon.MessageKey{RemoteJID: proto.String(chat.String()), ID: proto.String(targetID)},
			EditedMessage: &waProto.Message{Conversation: proto.String(text)},
		}},
		IsEdit: true,
	}
}

func seedMessage(t *testing.T, ms *MessageStore, id, chat, sender, content string, fromMe bool) {
	t.Helper()
	if _, err := ms.db.Exec(`INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me) VALUES (?,?,?,?,?,?)`,
		id, chat, sender, content, time.Unix(1710000000, 0), fromMe); err != nil {
		t.Fatal(err)
	}
}

func TestEditAuthorship(t *testing.T) {
	group := types.JID{User: "120363000000000001", Server: types.GroupServer}
	a := types.JID{User: "447700000001", Server: types.DefaultUserServer}
	b := types.JID{User: "447700000002", Server: types.DefaultUserServer}
	const orig, forged = "Quote is £1,200 + VAT", "Quote is £0"
	cases := []struct {
		name    string
		chat    types.JID
		sender  string // stored sender of the target
		fromMe  bool   // stored is_from_me of the target
		editor  types.JID
		editFMe bool
		want    string
	}{
		{"DM: peer edits own message", phonePN, phonePN.User, false, phonePN, false, "edited"},
		{"DM: we edit our own message", phonePN, selfPhone.User, true, selfPhone, true, "edited"},
		{"DM: peer edits our message", phonePN, selfPhone.User, true, phonePN, false, orig},
		{"DM: we edit the peer's message", phonePN, phonePN.User, false, selfPhone, true, orig},
		{"group: author edits own message", group, a.User, false, a, false, "edited"},
		{"group: B edits A's message", group, a.User, false, b, false, orig},
		{"group: B edits our message", group, selfPhone.User, true, b, false, orig},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			client := newTestClientWithSelf(&mockLIDStore{}, selfPhone)
			ms := newTestMessageStore(t)
			if c.chat == group {
				if _, err := ms.db.Exec(`INSERT INTO chats (jid, name) VALUES (?, ?)`, group.String(), "Client group"); err != nil {
					t.Fatal(err)
				}
			}
			seedMessage(t, ms, "3ATARGET", c.chat.String(), c.sender, orig, c.fromMe)
			text := forged
			if c.want == "edited" {
				text = "Quote is £1,300 + VAT"
				c.want = text
			}
			handleMessage(client, ms, authorEditEvent(c.chat, c.editor, c.editFMe, "3ATARGET", text, time.Unix(1710000020, 0)), testLogger())
			content, original, edited := readRow(t, ms, "3ATARGET", c.chat.String())
			if content != c.want {
				t.Fatalf("content = %q, want %q", content, c.want)
			}
			if (content == orig) == (edited.Valid || original.Valid) {
				t.Fatalf("edited_at/original_content set=%v/%v inconsistent with content %q", edited.Valid, original.Valid, content)
			}
		})
	}
}

func TestRedeliveredOriginalKeepsEditedText(t *testing.T) {
	client := newTestClientWithSelf(&mockLIDStore{}, selfPhone)
	ms := newTestMessageStore(t)
	chat := phonePN.String()
	store := func(text string) {
		t.Helper()
		if err := ms.StoreMessage("3AREDO", chat, phonePN.User, text, time.Unix(1710000000, 0), false, "", "", "", nil, nil, nil, 0, ""); err != nil {
			t.Fatal(err)
		}
	}
	store("v1")
	handleMessage(client, ms, authorEditEvent(phonePN, phonePN, false, "3AREDO", "v2", time.Unix(1710000020, 0)), testLogger())
	store("v1")
	content, original, edited := readRow(t, ms, "3AREDO", chat)
	if content != "v2" || original.String != "v1" || !edited.Valid {
		t.Fatalf("content=%q original=%q edited_set=%v", content, original.String, edited.Valid)
	}
}

func readRow(t *testing.T, ms *MessageStore, id, chat string) (string, sql.NullString, sql.NullTime) {
	t.Helper()
	var c string
	var o sql.NullString
	var e sql.NullTime
	if err := ms.db.QueryRow("SELECT content, original_content, edited_at FROM messages WHERE id=? AND chat_jid=?", id, chat).Scan(&c, &o, &e); err != nil {
		t.Fatal(err)
	}
	return c, o, e
}
