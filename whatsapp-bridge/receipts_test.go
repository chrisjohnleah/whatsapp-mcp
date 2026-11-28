package main

import (
	"database/sql"
	"os"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func TestStoreReceiptKeepsTheFirstOfEachKind(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`CREATE TABLE receipts (message_id TEXT, chat_jid TEXT, reader TEXT, type TEXT,
		timestamp TIMESTAMP, PRIMARY KEY (message_id, chat_jid, reader, type))`); err != nil {
		t.Fatalf("schema: %v", err)
	}
	store := &MessageStore{db: db}
	chat := "12025550100@s.whatsapp.net"
	// a receipt in another UTC offset (e.g. across a DST change) still compares as an instant
	first := time.Date(2026, 10, 20, 23, 0, 0, 0, time.FixedZone("CEST", 2*3600))
	if err := store.StoreReceipt(chat, "12025550100", "delivered", []string{"m1", "m2"}, first); err != nil {
		t.Fatalf("store delivered: %v", err)
	}
	if err := store.StoreReceipt(chat, "12025550100", "read", []string{"m1"}, first.Add(time.Minute)); err != nil {
		t.Fatalf("store read: %v", err)
	}
	// a repeated receipt keeps the first time
	if err := store.StoreReceipt(chat, "12025550100", "read", []string{"m1"}, first.Add(time.Hour).In(time.FixedZone("CET", 3600))); err != nil {
		t.Fatalf("store read again: %v", err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM receipts`).Scan(&n); err != nil || n != 3 {
		t.Fatalf("rows = %d (%v), want 3", n, err)
	}
	var at time.Time
	if err := db.QueryRow(`SELECT timestamp FROM receipts WHERE message_id = 'm1' AND type = 'read'`).Scan(&at); err != nil {
		t.Fatalf("read row: %v", err)
	}
	if !at.Equal(first.Add(time.Minute)) {
		t.Fatalf("read at %v, want the first receipt's time", at)
	}
}

func TestStoreOthersReceiptResolvesLIDAndIgnoresOtherTypes(t *testing.T) {
	lid := types.JID{User: "9999", Server: types.HiddenUserServer}
	pn := types.JID{User: "12025550100", Server: types.DefaultUserServer}
	client := newTestClient(&mockLIDStore{pnByLID: map[types.JID]types.JID{lid: pn}})
	ms := newTestMessageStore(t)
	if _, err := ms.db.Exec(`CREATE TABLE receipts (message_id TEXT, chat_jid TEXT, reader TEXT, type TEXT,
		timestamp TIMESTAMP, PRIMARY KEY (message_id, chat_jid, reader, type))`); err != nil {
		t.Fatalf("schema: %v", err)
	}
	group := types.JID{User: "120363000000000000", Server: types.GroupServer}
	receipt := func(kind types.ReceiptType, ids ...types.MessageID) *events.Receipt {
		return &events.Receipt{
			MessageSource: types.MessageSource{Chat: group, Sender: lid, IsGroup: true},
			MessageIDs:    ids,
			Timestamp:     time.Unix(1710000000, 0),
			Type:          kind,
		}
	}
	storeOthersReceipt(client, ms, receipt(types.ReceiptTypeDelivered, "m1", "m2"), testLogger())
	storeOthersReceipt(client, ms, receipt(types.ReceiptTypeRead, "m1"), testLogger())
	storeOthersReceipt(client, ms, receipt(types.ReceiptTypeSender, "m1"), testLogger())

	rows, err := ms.db.Query(`SELECT message_id, chat_jid, reader, type FROM receipts ORDER BY message_id, type`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var got []string
	for rows.Next() {
		var id, chat, reader, kind string
		if err := rows.Scan(&id, &chat, &reader, &kind); err != nil {
			t.Fatalf("scan: %v", err)
		}
		got = append(got, id+"|"+chat+"|"+reader+"|"+kind)
	}
	g := group.String()
	want := []string{"m1|" + g + "|12025550100|delivered", "m1|" + g + "|12025550100|read", "m2|" + g + "|12025550100|delivered"}
	if len(got) != len(want) {
		t.Fatalf("receipts = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("receipts = %v, want %v", got, want)
		}
	}
}

// An existing store (written before edits and receipts) opens unchanged: rows
// keep their values, the two edit columns appear empty and the receipts table
// appears. The upgrade only adds.
func TestNewMessageStoreUpgradeKeepsExistingRows(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Mkdir("store", 0o700); err != nil {
		t.Fatal(err)
	}
	old, err := sql.Open("sqlite3", "file:store/messages.db")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec(`
		CREATE TABLE chats (jid TEXT PRIMARY KEY, name TEXT, last_message_time TIMESTAMP);
		CREATE TABLE messages (id TEXT, chat_jid TEXT, sender TEXT, content TEXT, timestamp TIMESTAMP,
			is_from_me BOOLEAN, media_type TEXT, filename TEXT, url TEXT, media_key BLOB, file_sha256 BLOB,
			file_enc_sha256 BLOB, file_length INTEGER, PRIMARY KEY (id, chat_jid));
		INSERT INTO chats (jid, name) VALUES ('c1@s.whatsapp.net', 'C');
		INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me)
			VALUES ('m1', 'c1@s.whatsapp.net', 's', 'hello', '2026-10-20 21:00:00+00:00', 0),
			       ('m2', 'c1@s.whatsapp.net', 's', 'world', '2026-10-20 21:01:00+00:00', 1);
	`); err != nil {
		t.Fatalf("old schema: %v", err)
	}
	_ = old.Close()

	ms, err := NewMessageStore()
	if err != nil {
		t.Fatalf("NewMessageStore on an old store: %v", err)
	}
	defer func() { _ = ms.Close() }()

	var n int
	if err := ms.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE edited_at IS NULL AND original_content IS NULL
		AND content IN ('hello', 'world')`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("rows after upgrade = %d (%v), want 2 untouched", n, err)
	}
	if err := ms.StoreReceipt("c1@s.whatsapp.net", "s", "read", []string{"m1"}, time.Now()); err != nil {
		t.Fatalf("receipts table missing after upgrade: %v", err)
	}
}
