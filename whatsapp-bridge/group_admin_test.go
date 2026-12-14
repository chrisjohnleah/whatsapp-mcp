package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

const testGroupJID = "120363000000000001@g.us"

type fakeGroupClient struct {
	connected bool
	loggedOut bool // socket up, but not paired or still logging in
	calls     []string

	createReq whatsmeow.ReqCreateGroup
	created   *types.GroupInfo
	createErr error

	updateGroup  types.JID
	updateJIDs   []types.JID
	updateAction whatsmeow.ParticipantChange
	updated      []types.GroupParticipant
	updateErr    error

	renamedGroup types.JID
	renamedTo    string
	renameErr    error
}

func (f *fakeGroupClient) IsConnected() bool { return f.connected }
func (f *fakeGroupClient) IsLoggedIn() bool  { return f.connected && !f.loggedOut }

func (f *fakeGroupClient) CreateGroup(_ context.Context, req whatsmeow.ReqCreateGroup) (*types.GroupInfo, error) {
	f.calls = append(f.calls, "create")
	f.createReq = req
	return f.created, f.createErr
}

func (f *fakeGroupClient) UpdateGroupParticipants(_ context.Context, group types.JID, jids []types.JID, action whatsmeow.ParticipantChange) ([]types.GroupParticipant, error) {
	f.calls = append(f.calls, "participants")
	f.updateGroup, f.updateJIDs, f.updateAction = group, jids, action
	return f.updated, f.updateErr
}

func (f *fakeGroupClient) SetGroupName(_ context.Context, group types.JID, name string) error {
	f.calls = append(f.calls, "name")
	f.renamedGroup, f.renamedTo = group, name
	return f.renameErr
}

// fakeResolve maps a bare number to a LID, as resolveRecipientJID does for a known contact.
func fakeResolve(member string) (types.JID, error) {
	if strings.Contains(member, "@") {
		return types.ParseJID(member)
	}
	return types.NewJID(member, types.HiddenUserServer), nil
}

func newGroupHandlers(client *fakeGroupClient) *groupAdminHandlers {
	return &groupAdminHandlers{client: client, resolve: fakeResolve}
}

func captureGroupAudit(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := groupAdminAudit
	groupAdminAudit = &buf
	t.Cleanup(func() { groupAdminAudit = prev })
	return &buf
}

func postGroup(handler http.HandlerFunc, method, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/api/group/x", strings.NewReader(body))
	rec := httptest.NewRecorder()
	handler(rec, req)
	return rec
}

func TestParseGroupJID(t *testing.T) {
	good := []string{testGroupJID, "  " + testGroupJID + " "}
	for _, raw := range good {
		jid, err := parseGroupJID(raw)
		if err != nil || jid.String() != testGroupJID {
			t.Errorf("parseGroupJID(%q) = %v, %v", raw, jid, err)
		}
	}
	for _, raw := range []string{"", "   ", "447700900001", "447700900001@s.whatsapp.net", "@g.us", "12345@broadcast", "a@b@g.us"} {
		if _, err := parseGroupJID(raw); err == nil {
			t.Errorf("parseGroupJID(%q) accepted", raw)
		}
	}
}

func TestValidateGroupName(t *testing.T) {
	if name, err := validateGroupName("  KFMES team \n"); err != nil || name != "KFMES team" {
		t.Fatalf("got %q, %v", name, err)
	}
	if _, err := validateGroupName(strings.Repeat("é", maxGroupNameRunes)); err != nil {
		t.Errorf("a name of exactly the limit (in runes) was refused: %v", err)
	}
	for _, raw := range []string{"", "  \t ", strings.Repeat("a", maxGroupNameRunes+1)} {
		if _, err := validateGroupName(raw); err == nil {
			t.Errorf("validateGroupName(%q) accepted", raw)
		}
	}
}

func TestValidateGroupMembers(t *testing.T) {
	got, err := validateGroupMembers([]string{" 447700900001 ", "447700900001", "447700900002@s.whatsapp.net", "98765@lid", "447700900003:12@s.whatsapp.net"}, false)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"447700900001", "447700900002@s.whatsapp.net", "98765@lid", "447700900003@s.whatsapp.net"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("got %v want %v", got, want)
	}
	if got, err := validateGroupMembers(nil, true); err != nil || len(got) != 0 {
		t.Errorf("empty list refused where allowed: %v %v", got, err)
	}
	if _, err := validateGroupMembers(nil, false); err == nil {
		t.Error("empty list accepted where a member is required")
	}
	bad := []string{"", "+447700900001", "44 7700 900001", "abc", "12345", testGroupJID, "status@broadcast", "@s.whatsapp.net", "123@newsletter"}
	for _, entry := range bad {
		if _, err := validateGroupMembers([]string{"447700900001", entry}, false); err == nil {
			t.Errorf("participant %q accepted", entry)
		}
	}
	tooMany := make([]string, maxGroupMembersPerRequest+1)
	for i := range tooMany {
		tooMany[i] = "447700900001"
	}
	if _, err := validateGroupMembers(tooMany, false); err == nil {
		t.Error("an oversized list was accepted")
	}
}

func TestGroupCreateHandler(t *testing.T) {
	audit := captureGroupAudit(t)
	group := types.NewJID("120363000000000001", types.GroupServer)
	client := &fakeGroupClient{connected: true, created: &types.GroupInfo{
		JID: group,
		Participants: []types.GroupParticipant{
			{JID: types.NewJID("111", types.HiddenUserServer)},
			{JID: types.NewJID("222", types.HiddenUserServer), Error: 403},
		},
	}}
	rec := postGroup(newGroupHandlers(client).create, http.MethodPost, `{"name":" Kingsland jobs ","participants":["447700900001","447700900002"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		JID    string              `json:"jid"`
		Failed []groupMemberResult `json:"failed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.JID != testGroupJID {
		t.Errorf("jid = %q", resp.JID)
	}
	if len(resp.Failed) != 1 || resp.Failed[0].JID != "222@lid" || resp.Failed[0].Error != 403 {
		t.Errorf("failed = %+v", resp.Failed)
	}
	if client.createReq.Name != "Kingsland jobs" {
		t.Errorf("name sent = %q", client.createReq.Name)
	}
	if len(client.createReq.Participants) != 2 || client.createReq.Participants[0].String() != "447700900001@lid" {
		t.Errorf("participants went to WhatsApp unresolved: %v", client.createReq.Participants)
	}
	line := audit.String()
	if !strings.Contains(line, `[group-admin-audit]`) || !strings.Contains(line, `"action":"create"`) || !strings.Contains(line, testGroupJID) {
		t.Errorf("audit line = %q", line)
	}
}

func TestGroupCreateWithoutParticipantsMakesAGroupOfOne(t *testing.T) {
	captureGroupAudit(t)
	client := &fakeGroupClient{connected: true, created: &types.GroupInfo{JID: types.NewJID("120363000000000001", types.GroupServer)}}
	rec := postGroup(newGroupHandlers(client).create, http.MethodPost, `{"name":"Just me"}`)
	if rec.Code != http.StatusOK || len(client.createReq.Participants) != 0 {
		t.Fatalf("status %d, participants %v: %s", rec.Code, client.createReq.Participants, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"failed":[]`) {
		t.Errorf("failed must be an empty list, got %s", rec.Body.String())
	}
}

func TestGroupEndpointsRefuseBeforeTouchingWhatsApp(t *testing.T) {
	audit := captureGroupAudit(t)
	cases := []struct {
		name    string
		method  string
		path    string // create | participants | name
		body    string
		connect bool
		want    int
	}{
		{"create GET", http.MethodGet, "create", ``, true, http.StatusMethodNotAllowed},
		{"create bad json", http.MethodPost, "create", `{`, true, http.StatusBadRequest},
		{"create unknown field", http.MethodPost, "create", `{"name":"x","admin":true}`, true, http.StatusBadRequest},
		{"create no name", http.MethodPost, "create", `{"name":" ","participants":["447700900001"]}`, true, http.StatusBadRequest},
		{"create name too long", http.MethodPost, "create", `{"name":"` + strings.Repeat("a", 101) + `"}`, true, http.StatusBadRequest},
		{"create protocol name", http.MethodPost, "create", `{"name":"WAKE_RESULT: done","participants":["447700900001"]}`, true, http.StatusForbidden},
		{"create group as member", http.MethodPost, "create", `{"name":"x","participants":["` + testGroupJID + `"]}`, true, http.StatusBadRequest},
		{"create bad number", http.MethodPost, "create", `{"name":"x","participants":["+44 7700"]}`, true, http.StatusBadRequest},
		{"create offline", http.MethodPost, "create", `{"name":"x","participants":["447700900001"]}`, false, http.StatusServiceUnavailable},

		{"participants GET", http.MethodGet, "participants", ``, true, http.StatusMethodNotAllowed},
		{"participants bad action", http.MethodPost, "participants", `{"jid":"` + testGroupJID + `","action":"ban","participants":["447700900001"]}`, true, http.StatusBadRequest},
		{"participants no action", http.MethodPost, "participants", `{"jid":"` + testGroupJID + `","participants":["447700900001"]}`, true, http.StatusBadRequest},
		{"participants not a group", http.MethodPost, "participants", `{"jid":"447700900001@s.whatsapp.net","action":"add","participants":["447700900002"]}`, true, http.StatusBadRequest},
		{"participants no group", http.MethodPost, "participants", `{"action":"add","participants":["447700900002"]}`, true, http.StatusBadRequest},
		{"participants none", http.MethodPost, "participants", `{"jid":"` + testGroupJID + `","action":"add","participants":[]}`, true, http.StatusBadRequest},
		{"participants a group as member", http.MethodPost, "participants", `{"jid":"` + testGroupJID + `","action":"add","participants":["` + testGroupJID + `"]}`, true, http.StatusBadRequest},
		{"participants offline", http.MethodPost, "participants", `{"jid":"` + testGroupJID + `","action":"add","participants":["447700900001"]}`, false, http.StatusServiceUnavailable},

		{"name GET", http.MethodGet, "name", ``, true, http.StatusMethodNotAllowed},
		{"name no group", http.MethodPost, "name", `{"name":"x"}`, true, http.StatusBadRequest},
		{"name not a group", http.MethodPost, "name", `{"jid":"447700900001@s.whatsapp.net","name":"x"}`, true, http.StatusBadRequest},
		{"name empty", http.MethodPost, "name", `{"jid":"` + testGroupJID + `","name":""}`, true, http.StatusBadRequest},
		{"name protocol text", http.MethodPost, "name", `{"jid":"` + testGroupJID + `","name":"OBJECTIVE: x"}`, true, http.StatusForbidden},
		{"name offline", http.MethodPost, "name", `{"jid":"` + testGroupJID + `","name":"New name"}`, false, http.StatusServiceUnavailable},
	}
	for _, tc := range cases {
		client := &fakeGroupClient{connected: tc.connect}
		h := newGroupHandlers(client)
		handler := map[string]http.HandlerFunc{"create": h.create, "participants": h.participants, "name": h.name}[tc.path]
		rec := postGroup(handler, tc.method, tc.body)
		if rec.Code != tc.want {
			t.Errorf("%s: want %d, got %d (%s)", tc.name, tc.want, rec.Code, strings.TrimSpace(rec.Body.String()))
		}
		if len(client.calls) != 0 {
			t.Errorf("%s: reached WhatsApp: %v", tc.name, client.calls)
		}
	}
	if !strings.Contains(audit.String(), `"result":"refused: Not connected to WhatsApp"`) {
		t.Errorf("a refusal was not audited: %q", audit.String())
	}
}

func TestGroupEndpointsRefuseASocketThatIsNotLoggedIn(t *testing.T) {
	captureGroupAudit(t)
	client := &fakeGroupClient{connected: true, loggedOut: true}
	h := newGroupHandlers(client)
	for name, tc := range map[string]struct {
		handler http.HandlerFunc
		body    string
	}{
		"create":       {h.create, `{"name":"x","participants":["447700900001"]}`},
		"participants": {h.participants, `{"jid":"` + testGroupJID + `","action":"add","participants":["447700900001"]}`},
		"name":         {h.name, `{"jid":"` + testGroupJID + `","name":"x"}`},
	} {
		rec := postGroup(tc.handler, http.MethodPost, tc.body)
		if rec.Code != http.StatusServiceUnavailable || len(client.calls) != 0 {
			t.Errorf("%s: status %d, calls %v", name, rec.Code, client.calls)
		}
	}
}

func TestGroupParticipantsHandler(t *testing.T) {
	captureGroupAudit(t)
	for _, action := range []string{"add", "remove", "promote", "demote", " Promote "} {
		client := &fakeGroupClient{connected: true, updated: []types.GroupParticipant{{JID: types.NewJID("111", types.HiddenUserServer)}}}
		body := `{"jid":"` + testGroupJID + `","action":"` + action + `","participants":["447700900001"]}`
		rec := postGroup(newGroupHandlers(client).participants, http.MethodPost, body)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
			t.Fatalf("%s: status %d: %s", action, rec.Code, rec.Body.String())
		}
		if string(client.updateAction) != strings.ToLower(strings.TrimSpace(action)) || client.updateGroup.String() != testGroupJID {
			t.Errorf("%s: sent action %q to %v", action, client.updateAction, client.updateGroup)
		}
		if len(client.updateJIDs) != 1 || client.updateJIDs[0].String() != "447700900001@lid" {
			t.Errorf("%s: participants went to WhatsApp unresolved: %v", action, client.updateJIDs)
		}
	}

	// One participant refused: still 200, but ok is false and the code is shown.
	client := &fakeGroupClient{connected: true, updated: []types.GroupParticipant{
		{JID: types.NewJID("111", types.HiddenUserServer)},
		{JID: types.NewJID("222", types.HiddenUserServer), Error: 409},
	}}
	rec := postGroup(newGroupHandlers(client).participants, http.MethodPost, `{"jid":"`+testGroupJID+`","action":"add","participants":["447700900111","447700900222"]}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":false`) || !strings.Contains(rec.Body.String(), `"error":409`) {
		t.Errorf("partial failure: %d %s", rec.Code, rec.Body.String())
	}

	// WhatsApp refusing the whole request (for example, we are not an admin) is a 500 with its words.
	client = &fakeGroupClient{connected: true, updateErr: errors.New("403 forbidden")}
	rec = postGroup(newGroupHandlers(client).participants, http.MethodPost, `{"jid":"`+testGroupJID+`","action":"remove","participants":["447700900111"]}`)
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "403 forbidden") {
		t.Errorf("whole-request failure: %d %s", rec.Code, rec.Body.String())
	}
}

func TestGroupNameHandler(t *testing.T) {
	captureGroupAudit(t)
	client := &fakeGroupClient{connected: true}
	rec := postGroup(newGroupHandlers(client).name, http.MethodPost, `{"jid":"`+testGroupJID+`","name":" New name "}`)
	if rec.Code != http.StatusOK || client.renamedTo != "New name" || client.renamedGroup.String() != testGroupJID {
		t.Fatalf("status %d, renamed %v to %q: %s", rec.Code, client.renamedGroup, client.renamedTo, rec.Body.String())
	}
	client = &fakeGroupClient{connected: true, renameErr: errors.New("not-authorized")}
	rec = postGroup(newGroupHandlers(client).name, http.MethodPost, `{"jid":"`+testGroupJID+`","name":"x"}`)
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "not-authorized") {
		t.Errorf("failure: %d %s", rec.Code, rec.Body.String())
	}
}

func TestGroupCreateFailureFromWhatsApp(t *testing.T) {
	captureGroupAudit(t)
	for _, client := range []*fakeGroupClient{
		{connected: true, createErr: errors.New("406 not acceptable")},
		{connected: true}, // WhatsApp answered with no group at all
	} {
		rec := postGroup(newGroupHandlers(client).create, http.MethodPost, `{"name":"x","participants":["447700900001"]}`)
		if rec.Code != http.StatusInternalServerError {
			t.Errorf("status %d: %s", rec.Code, rec.Body.String())
		}
	}
}

// The real mux: same auth as /api/send, and an unconnected client (a bridge that is
// not logged in) gives a clean 503 and never reaches WhatsApp.
func TestGroupRoutesThroughRESTMux(t *testing.T) {
	captureGroupAudit(t)
	const token = "group-test-token-0123456789"
	mux := newRESTMux(newTestClient(&mockLIDStore{}), newTestMessageStore(t), 8080, token, nil)
	do := func(path, auth, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080"+path, strings.NewReader(body))
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	bodies := map[string]string{
		"/api/group/create":       `{"name":"x","participants":["447700900001"]}`,
		"/api/group/participants": `{"jid":"` + testGroupJID + `","action":"add","participants":["447700900001"]}`,
		"/api/group/name":         `{"jid":"` + testGroupJID + `","name":"x"}`,
	}
	for path, body := range bodies {
		if rec := do(path, "", body); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s without a token: %d", path, rec.Code)
		}
		if rec := do(path, "Bearer wrong-token-wrong-token", body); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s with a wrong token: %d", path, rec.Code)
		}
		rec := do(path, "Bearer "+token, body)
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "Not connected to WhatsApp") {
			t.Errorf("%s offline: %d %s", path, rec.Code, rec.Body.String())
		}
		if rec := do(path, "Bearer "+token, `{}`); rec.Code != http.StatusBadRequest {
			t.Errorf("%s with an empty body: %d", path, rec.Code)
		}
	}
}
