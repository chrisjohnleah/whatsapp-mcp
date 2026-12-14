package main

// Group creation and administration over REST (adapted from the open upstream
// PRs verygoodplugins/whatsapp-mcp #302 and #303, rewritten for this fork):
//
//	POST /api/group/create       {name, participants[]}                  -> {jid, failed[]}
//	POST /api/group/participants {jid, action, participants[]}           -> {ok, results[]}
//	POST /api/group/name         {jid, name}                             -> {ok, jid, name}
//
// These write to real chats (a new group sends invites, an add pulls people
// in), so they sit behind the same bearer-token and Host checks as /api/send,
// refuse staff-wake protocol text in a name, and leave one audit line per
// attempt. The MCP server's WA_SEND_DISABLED seat refuses before a request
// ever reaches the bridge; the bridge itself has no read-only mode.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

const (
	// groupRequestTimeout bounds each call to WhatsApp.
	groupRequestTimeout = 30 * time.Second
	// maxGroupNameRunes is a sanity cap. whatsmeow documents 25 characters,
	// current WhatsApp accepts more; the server stays the authority and a
	// too-long name comes back as its 406.
	maxGroupNameRunes = 100
	// maxGroupMembersPerRequest stops a runaway list reaching WhatsApp.
	maxGroupMembersPerRequest = 256
	groupRequestMaxBytes      = 64 << 10
)

// groupAdminClient is the slice of *whatsmeow.Client the group endpoints use,
// so tests can stand in for WhatsApp.
type groupAdminClient interface {
	IsConnected() bool
	IsLoggedIn() bool
	CreateGroup(context.Context, whatsmeow.ReqCreateGroup) (*types.GroupInfo, error)
	UpdateGroupParticipants(context.Context, types.JID, []types.JID, whatsmeow.ParticipantChange) ([]types.GroupParticipant, error)
	SetGroupName(context.Context, types.JID, string) error
}

var bareGroupMemberRe = regexp.MustCompile(`^[0-9]{6,20}$`)

var groupParticipantActions = map[string]whatsmeow.ParticipantChange{
	"add":     whatsmeow.ParticipantChangeAdd,
	"remove":  whatsmeow.ParticipantChangeRemove,
	"promote": whatsmeow.ParticipantChangePromote,
	"demote":  whatsmeow.ParticipantChangeDemote,
}

// parseGroupJID accepts only a group JID (...@g.us). types.ParseJID would let
// "" or a bare number through as a user JID.
func parseGroupJID(raw string) (types.JID, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return types.JID{}, fmt.Errorf("jid is required")
	}
	jid, err := types.ParseJID(raw)
	if err != nil {
		return types.JID{}, fmt.Errorf("invalid jid: %v", err)
	}
	if jid.Server != types.GroupServer || jid.User == "" {
		return types.JID{}, fmt.Errorf("%q is not a group JID (expected ...@g.us)", raw)
	}
	return jid, nil
}

// validateGroupName trims and bounds a group name. WhatsApp shows it to
// everyone in the group.
func validateGroupName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", fmt.Errorf("name is required")
	}
	if n := utf8.RuneCountInString(name); n > maxGroupNameRunes {
		return "", fmt.Errorf("name is %d characters; the limit is %d", n, maxGroupNameRunes)
	}
	return name, nil
}

// validateGroupMembers returns the members as canonical strings for
// resolveRecipientJID: bare digits (country code, no +) or a user JID
// (@s.whatsapp.net or @lid, no device). Anything else is refused, group and
// broadcast JIDs included. Duplicates are dropped.
func validateGroupMembers(raw []string, allowEmpty bool) ([]string, error) {
	if len(raw) == 0 && !allowEmpty {
		return nil, fmt.Errorf("participants are required")
	}
	if len(raw) > maxGroupMembersPerRequest {
		return nil, fmt.Errorf("too many participants (%d); the limit is %d per request", len(raw), maxGroupMembersPerRequest)
	}
	seen := make(map[string]bool, len(raw))
	members := make([]string, 0, len(raw))
	for _, entry := range raw {
		entry = strings.TrimSpace(entry)
		var canonical string
		switch {
		case bareGroupMemberRe.MatchString(entry):
			canonical = entry
		case strings.Contains(entry, "@"):
			jid, err := types.ParseJID(entry)
			if err != nil || jid.User == "" || (jid.Server != types.DefaultUserServer && jid.Server != types.HiddenUserServer) {
				return nil, fmt.Errorf("invalid participant %q: expected a phone number or a user JID", entry)
			}
			canonical = jid.ToNonAD().String()
		default:
			return nil, fmt.Errorf("invalid participant %q: expected digits with country code and no +, or a user JID", entry)
		}
		if !seen[canonical] {
			seen[canonical] = true
			members = append(members, canonical)
		}
	}
	return members, nil
}

// groupAdminAudit receives one JSON line per attempt, refused ones included.
var groupAdminAudit io.Writer = os.Stdout

type groupAuditEntry struct {
	Time         string   `json:"time"`
	Action       string   `json:"action"` // create | add | remove | promote | demote | rename
	GroupJID     string   `json:"group_jid,omitempty"`
	Name         string   `json:"name,omitempty"`
	Participants []string `json:"participants,omitempty"`
	Result       string   `json:"result"`
}

// finish writes the audit line and the JSON reply for one attempt.
func (e *groupAuditEntry) finish(w http.ResponseWriter, code int, payload any, result string) {
	e.Time = time.Now().UTC().Format(time.RFC3339)
	e.Result = result
	line, _ := json.Marshal(e)
	_, _ = fmt.Fprintf(groupAdminAudit, "[group-admin-audit] %s\n", line) // a failed log write must not fail the request
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(payload)
}

func (e *groupAuditEntry) refuse(w http.ResponseWriter, code int, msg string) {
	e.finish(w, code, map[string]string{"error": msg}, "refused: "+msg)
}

func (e *groupAuditEntry) fail(w http.ResponseWriter, err error) {
	e.finish(w, http.StatusInternalServerError, map[string]string{"error": err.Error()}, "failed: "+err.Error())
}

type groupMemberResult struct {
	JID   string `json:"jid"`
	Error int    `json:"error"` // 0 = ok, otherwise the WhatsApp error code (403 not allowed, 409 already a member, ...)
}

type groupAdminHandlers struct {
	client  groupAdminClient
	resolve func(string) (types.JID, error)
}

// registerGroupAdminEndpoints wires the three group endpoints onto mux.
func registerGroupAdminEndpoints(mux *http.ServeMux, auth func(http.HandlerFunc) http.HandlerFunc, client *whatsmeow.Client) {
	h := &groupAdminHandlers{
		client:  client,
		resolve: func(member string) (types.JID, error) { return resolveRecipientJID(client, member) },
	}
	mux.HandleFunc("/api/group/create", auth(h.create))
	mux.HandleFunc("/api/group/participants", auth(h.participants))
	mux.HandleFunc("/api/group/name", auth(h.name))
}

// decodeGroupRequest enforces POST and a small, strict JSON body.
func decodeGroupRequest(w http.ResponseWriter, r *http.Request, req any) bool {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return false
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, groupRequestMaxBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(req); err != nil {
		http.Error(w, "Invalid request format", http.StatusBadRequest)
		return false
	}
	return true
}

// online is false for a bridge that is down, still connecting, or not paired (a
// socket can be up while waiting for the QR scan).
func (h *groupAdminHandlers) online() bool {
	return h.client.IsConnected() && h.client.IsLoggedIn()
}

func (h *groupAdminHandlers) resolveAll(members []string) ([]types.JID, error) {
	jids := make([]types.JID, 0, len(members))
	for _, member := range members {
		jid, err := h.resolve(member)
		if err != nil {
			return nil, fmt.Errorf("invalid participant %q: %v", member, err)
		}
		jids = append(jids, jid)
	}
	return jids, nil
}

func (h *groupAdminHandlers) create(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name         string   `json:"name"`
		Participants []string `json:"participants"`
	}
	if !decodeGroupRequest(w, r, &req) {
		return
	}
	audit := &groupAuditEntry{Action: "create", Name: req.Name, Participants: req.Participants}
	name, err := validateGroupName(req.Name)
	if err != nil {
		audit.refuse(w, http.StatusBadRequest, err.Error())
		return
	}
	if internalProtocolReason(name) != "" {
		audit.refuse(w, http.StatusForbidden, "outbound blocked: internal protocol")
		return
	}
	// An empty list is allowed: WhatsApp adds us implicitly, so this makes a
	// group of one that people can be added to afterwards.
	members, err := validateGroupMembers(req.Participants, true)
	if err != nil {
		audit.refuse(w, http.StatusBadRequest, err.Error())
		return
	}
	audit.Name, audit.Participants = name, members
	if !h.online() {
		audit.refuse(w, http.StatusServiceUnavailable, "Not connected to WhatsApp")
		return
	}
	jids, err := h.resolveAll(members)
	if err != nil {
		audit.refuse(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), groupRequestTimeout)
	defer cancel()
	info, err := h.client.CreateGroup(ctx, whatsmeow.ReqCreateGroup{Name: name, Participants: jids})
	if err == nil && info == nil {
		err = fmt.Errorf("WhatsApp returned no group")
	}
	if err != nil {
		audit.fail(w, err)
		return
	}
	// The group exists now; participants WhatsApp refused are reported, not fatal.
	failed := []groupMemberResult{}
	for _, p := range info.Participants {
		if p.Error != 0 {
			failed = append(failed, groupMemberResult{JID: p.JID.String(), Error: p.Error})
		}
	}
	audit.GroupJID = info.JID.String()
	audit.finish(w, http.StatusOK, map[string]any{"jid": info.JID.String(), "failed": failed}, fmt.Sprintf("ok, %d refused", len(failed)))
}

func (h *groupAdminHandlers) participants(w http.ResponseWriter, r *http.Request) {
	var req struct {
		JID          string   `json:"jid"`
		Action       string   `json:"action"`
		Participants []string `json:"participants"`
	}
	if !decodeGroupRequest(w, r, &req) {
		return
	}
	action := strings.ToLower(strings.TrimSpace(req.Action))
	audit := &groupAuditEntry{Action: action, GroupJID: strings.TrimSpace(req.JID), Participants: req.Participants}
	change, known := groupParticipantActions[action]
	if !known {
		audit.refuse(w, http.StatusBadRequest, "action must be add, remove, promote or demote")
		return
	}
	group, err := parseGroupJID(req.JID)
	if err != nil {
		audit.refuse(w, http.StatusBadRequest, err.Error())
		return
	}
	members, err := validateGroupMembers(req.Participants, false)
	if err != nil {
		audit.refuse(w, http.StatusBadRequest, err.Error())
		return
	}
	audit.GroupJID, audit.Participants = group.String(), members
	if !h.online() {
		audit.refuse(w, http.StatusServiceUnavailable, "Not connected to WhatsApp")
		return
	}
	jids, err := h.resolveAll(members)
	if err != nil {
		audit.refuse(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), groupRequestTimeout)
	defer cancel()
	changed, err := h.client.UpdateGroupParticipants(ctx, group, jids, change)
	if err != nil {
		audit.fail(w, err)
		return
	}
	results := make([]groupMemberResult, 0, len(changed))
	refused := 0
	for _, p := range changed {
		results = append(results, groupMemberResult{JID: p.JID.String(), Error: p.Error})
		if p.Error != 0 {
			refused++
		}
	}
	audit.finish(w, http.StatusOK, map[string]any{"ok": refused == 0, "results": results}, fmt.Sprintf("ok, %d refused", refused))
}

func (h *groupAdminHandlers) name(w http.ResponseWriter, r *http.Request) {
	var req struct {
		JID  string `json:"jid"`
		Name string `json:"name"`
	}
	if !decodeGroupRequest(w, r, &req) {
		return
	}
	audit := &groupAuditEntry{Action: "rename", GroupJID: strings.TrimSpace(req.JID), Name: req.Name}
	group, err := parseGroupJID(req.JID)
	if err != nil {
		audit.refuse(w, http.StatusBadRequest, err.Error())
		return
	}
	name, err := validateGroupName(req.Name)
	if err != nil {
		audit.refuse(w, http.StatusBadRequest, err.Error())
		return
	}
	if internalProtocolReason(name) != "" {
		audit.refuse(w, http.StatusForbidden, "outbound blocked: internal protocol")
		return
	}
	audit.GroupJID, audit.Name = group.String(), name
	if !h.online() {
		audit.refuse(w, http.StatusServiceUnavailable, "Not connected to WhatsApp")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), groupRequestTimeout)
	defer cancel()
	if err := h.client.SetGroupName(ctx, group, name); err != nil {
		audit.fail(w, err)
		return
	}
	audit.finish(w, http.StatusOK, map[string]any{"ok": true, "jid": group.String(), "name": name}, "ok")
}
