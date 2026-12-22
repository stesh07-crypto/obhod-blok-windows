package core

// VK WorkSpace (VK Teams) guest TURN path.
//
// Since December 2026 VK refuses anonymous joins of ordinary VK calls, so the
// old anonymous path cannot mint TURN credentials any more. A VK WorkSpace
// call link (https://calls.myteam.mail.ru/join/<code>) can still be joined as
// a guest with no VK account at all, and that join returns TURN credentials of
// the same kind on the same relays.
//
// The flow mirrors the WorkSpace web client:
//  1. rapi/auth/guest           {name, scopes:["calls/<code>"]} -> guest token, sn, ts
//  2. wim/aim/startSession      guest token as `a`             -> aimsid
//  3. rapi/okcalls/getAuthToken {aimsid}                       -> call token
//  4. okcdn auth.anonymLogin    session_data{auth_token,...}   -> session_key
//  5. okcdn vchat.joinConversationByLink                       -> turn_server
//  6. okcdn vchat.hangupConversation                           -> leave the call
//
// Every mint is a fresh guest; the guest leaves immediately after the join,
// while the issued TURN credentials keep working. A call can also be created
// by a guest (vchat.startConversation + createJoinLink) so the client needs no
// account and no pre-shared call link.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	neturl "net/url"
	"strings"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
	tlsclient "github.com/bogdanfinn/tls-client"
	"github.com/google/uuid"
)

const (
	workspaceCallsHost  = "calls.myteam.mail.ru"
	workspaceAPIBase    = "https://u.myteam.vmailru.net/api/v150/"
	workspaceOKEndpoint = "https://calls.okcdn.ru/fb.do"
	workspaceOKAppKey   = "CIAPPDKGDIHBABABA"
	workspaceOrigin     = "https://myteam.mail.ru"
	workspaceReferer    = "https://myteam.mail.ru/"
	workspaceWimDevKey  = "ic1zmlWFTdkiTnkL"
	workspaceAssertCaps = "094613584C7F11D18222444553540000,0946135C4C7F11D18222444553540000,0946135b4c7f11d18222444553540000,0946135E4C7F11D18222444553540000"
	workspaceEvents     = "myInfo,presence,buddylist,typing,hist,webrtcMsg"
	workspaceLinkPrefix = "workspace:"
	workspaceStatusDone = 20000
)

// workspaceCodeFromLink returns the join code when link is a WorkSpace call
// link (or an already tagged code). Anything else is not ours.
func workspaceCodeFromLink(link string) (string, bool) {
	s := strings.TrimSpace(link)
	if code, ok := strings.CutPrefix(s, workspaceLinkPrefix); ok {
		code = cleanWorkspaceCode(code)
		return code, code != ""
	}
	raw := s
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := neturl.Parse(raw)
	if err != nil || u.User != nil || !strings.EqualFold(u.Hostname(), workspaceCallsHost) {
		return "", false
	}
	rest, ok := strings.CutPrefix(u.EscapedPath(), "/join/")
	if !ok {
		return "", false
	}
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		rest = rest[:i]
	}
	code := cleanWorkspaceCode(rest)
	return code, code != ""
}

func cleanWorkspaceCode(code string) string {
	if code == "" || len(code) > 256 {
		return ""
	}
	for _, c := range code {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_':
		default:
			return ""
		}
	}
	return code
}

// getVKCredsViaWorkspace mints TURN credentials by joining a WorkSpace call as
// a guest. Nothing secret reaches the log.
func getVKCredsViaWorkspace(ctx context.Context, code string, streamID int) (string, string, []string, error) {
	if code == "" {
		return "", "", nil, fmt.Errorf("workspace: empty call code")
	}
	log.Printf("[STREAM %d] [Workspace] guest join, code %d chars", streamID, len(code))
	guest, err := workspaceGuestSession(ctx, "calls/"+code)
	if err != nil {
		return "", "", nil, err
	}

	resp, err := workspacePostForm(ctx, guest.client, workspaceOKEndpoint, neturl.Values{
		"method":          {"vchat.joinConversationByLink"},
		"format":          {"JSON"},
		"application_key": {workspaceOKAppKey},
		"joinLink":        {code},
		"session_key":     {guest.sessionKey},
		"anonymToken":     {guest.callToken},
		"isVideo":         {"false"},
		"protocolVersion": {"6"},
		"capabilities":    {"253F"},
	}, "step5 (joinConversationByLink)")
	if err != nil {
		return "", "", nil, err
	}

	// Leave the call as soon as the join answered; the TURN credentials stay
	// valid. The guest otherwise remains listed in the call.
	if callID, err := extractVKCallsStr(resp, "id"); err == nil && callID != "" {
		go workspaceHangup(guest.client, guest.sessionKey, callID, streamID)
	} else {
		log.Printf("[STREAM %d] [Workspace] join answer has no conversation id, hangup skipped", streamID)
	}

	user, err := extractVKCallsStr(resp, "turn_server", "username")
	if err != nil {
		return "", "", nil, fmt.Errorf("workspace join: no TURN username: %w", err)
	}
	pass, err := extractVKCallsStr(resp, "turn_server", "credential")
	if err != nil {
		return "", "", nil, fmt.Errorf("workspace join: no TURN credential: %w", err)
	}
	addrs := parseVKCallsTURNAddresses(resp)
	if len(addrs) == 0 {
		return "", "", nil, fmt.Errorf("workspace join: turn_server.urls empty")
	}
	log.Printf("[STREAM %d] [Workspace] TURN issued (urls=%d)", streamID, len(addrs))
	return user, pass, addrs, nil
}

type workspaceGuest struct {
	client     tlsclient.HttpClient
	callToken  string
	sessionKey string
}

// workspaceGuestSession performs steps 1-4 and returns the guest's services.
func workspaceGuestSession(ctx context.Context, scope string) (*workspaceGuest, error) {
	client, err := newVKCookieHTTPClient()
	if err != nil {
		return nil, fmt.Errorf("workspace: HTTP client: %w", err)
	}
	name := generateName()
	deviceID := strings.ReplaceAll(uuid.New().String(), "-", "")

	body, err := json.Marshal(map[string]interface{}{
		"reqId":  uuid.New().String(),
		"params": map[string]interface{}{"name": name, "scopes": []string{scope}},
	})
	if err != nil {
		return nil, fmt.Errorf("workspace step1: %w", err)
	}
	resp1, err := workspacePostJSON(ctx, client, workspaceAPIBase+"rapi/auth/guest", body, "step1 (auth/guest)")
	if err != nil {
		return nil, err
	}
	if err := workspaceStatus(resp1, "step1 (auth/guest)"); err != nil {
		return nil, err
	}
	guestToken, _ := extractVKCallsStr(resp1, "results", "token")
	sn, _ := extractVKCallsStr(resp1, "results", "sn")
	ts := workspaceScalar(resp1, "results", "ts")
	if guestToken == "" || sn == "" || ts == "" {
		return nil, fmt.Errorf("workspace step1: answer lacks token/sn/ts")
	}

	resp2, err := workspacePostForm(ctx, client, workspaceAPIBase+"wim/aim/startSession", neturl.Values{
		"k":              {workspaceWimDevKey},
		"view":           {"online"},
		"clientName":     {"webVKTeams"},
		"language":       {"en-US"},
		"sessionTimeout": {"2592000"},
		"assertCaps":     {workspaceAssertCaps},
		"events":         {workspaceEvents},
		"a":              {guestToken},
		"ts":             {ts},
		"userSn":         {sn},
		"deviceId":       {deviceID},
	}, "step2 (startSession)")
	if err != nil {
		return nil, err
	}
	aimsid, _ := extractVKCallsStr(resp2, "response", "data", "aimsid")
	if aimsid == "" {
		return nil, fmt.Errorf("workspace step2: answer has no aimsid")
	}

	body3, err := json.Marshal(map[string]interface{}{"reqId": uuid.New().String(), "aimsid": aimsid})
	if err != nil {
		return nil, fmt.Errorf("workspace step3: %w", err)
	}
	resp3, err := workspacePostJSON(ctx, client, workspaceAPIBase+"rapi/okcalls/getAuthToken", body3, "step3 (getAuthToken)")
	if err != nil {
		return nil, err
	}
	if err := workspaceStatus(resp3, "step3 (getAuthToken)"); err != nil {
		return nil, err
	}
	callToken, _ := extractVKCallsStr(resp3, "results", "token")
	if callToken == "" {
		return nil, fmt.Errorf("workspace step3: answer has no call token")
	}
	if server, _ := extractVKCallsStr(resp3, "results", "apiServer"); strings.TrimRight(server, "/") != "https://calls.okcdn.ru" {
		return nil, fmt.Errorf("workspace step3: unexpected call API server")
	}

	sessionData, err := json.Marshal(map[string]interface{}{
		"auth_token":     callToken,
		"device_id":      deviceID,
		"version":        3,
		"client_version": 1.1,
		"client_type":    "SDK_JS",
	})
	if err != nil {
		return nil, fmt.Errorf("workspace step4: %w", err)
	}
	resp4, err := workspacePostForm(ctx, client, workspaceOKEndpoint, neturl.Values{
		"method":          {"auth.anonymLogin"},
		"format":          {"JSON"},
		"application_key": {workspaceOKAppKey},
		"session_data":    {string(sessionData)},
	}, "step4 (auth.anonymLogin)")
	if err != nil {
		return nil, err
	}
	if err := workspaceOKError(resp4, "step4 (auth.anonymLogin)"); err != nil {
		return nil, err
	}
	sessionKey, _ := extractVKCallsStr(resp4, "session_key")
	if sessionKey == "" {
		return nil, fmt.Errorf("workspace step4: answer has no session_key")
	}
	return &workspaceGuest{client: client, callToken: callToken, sessionKey: sessionKey}, nil
}

// CreateWorkspaceCall creates a new WorkSpace call as a guest and returns its
// full join link. No login, no cookies, no pre-existing call.
func CreateWorkspaceCall(ctx context.Context) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	scope := "calls/" + strings.ReplaceAll(uuid.New().String(), "-", "")[:12]
	guest, err := workspaceGuestSession(ctx, scope)
	if err != nil {
		return "", err
	}
	convID := uuid.New().String()
	resp, err := workspacePostForm(ctx, guest.client, workspaceOKEndpoint, neturl.Values{
		"method":          {"vchat.startConversation"},
		"format":          {"JSON"},
		"application_key": {workspaceOKAppKey},
		"session_key":     {guest.sessionKey},
		"anonymToken":     {guest.callToken},
		"conversationId":  {convID},
		"isVideo":         {"false"},
		"protocolVersion": {"6"},
		"createJoinLink":  {"true"},
	}, "create (startConversation)")
	if err != nil {
		// The request may have been accepted with its answer lost; the
		// conversation id is ours, so take the guest out by it.
		go workspaceHangup(guest.client, guest.sessionKey, convID, 0)
		return "", err
	}
	callID, _ := extractVKCallsStr(resp, "id")
	if callID == "" {
		callID = convID
	}
	go workspaceHangup(guest.client, guest.sessionKey, callID, 0)

	raw, _ := extractVKCallsStr(resp, "join_link")
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("workspace create: answer has no join link")
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + workspaceCallsHost + "/join/" + raw
	}
	code, ok := workspaceCodeFromLink(raw)
	if !ok {
		return "", fmt.Errorf("workspace create: answer's join link is not a WorkSpace call link")
	}
	link := "https://" + workspaceCallsHost + "/join/" + code
	log.Printf("[Workspace] call created (code %d chars)", len(code))
	return link, nil
}

func workspaceHangup(client tlsclient.HttpClient, sessionKey, conversationID string, streamID int) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[STREAM %d] [Workspace] hangup panic: %v", streamID, r)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resp, err := workspacePostForm(ctx, client, workspaceOKEndpoint, neturl.Values{
		"method":          {"vchat.hangupConversation"},
		"format":          {"JSON"},
		"application_key": {workspaceOKAppKey},
		"conversationId":  {conversationID},
		"session_key":     {sessionKey},
		"reason":          {"HUNGUP"},
	}, "step6 (hangupConversation)")
	if err != nil {
		log.Printf("[STREAM %d] [Workspace] hangup failed: %v", streamID, err)
		return
	}
	if err := workspaceOKError(resp, "step6 (hangupConversation)"); err != nil {
		log.Printf("[STREAM %d] [Workspace] hangup rejected: %v", streamID, err)
		return
	}
	log.Printf("[STREAM %d] [Workspace] left the call, TURN stays valid", streamID)
}

func workspacePostJSON(ctx context.Context, client tlsclient.HttpClient, endpoint string, body []byte, step string) (map[string]interface{}, error) {
	return workspacePostRaw(ctx, client, endpoint, "application/json", body, step)
}

func workspacePostForm(ctx context.Context, client tlsclient.HttpClient, endpoint string, form neturl.Values, step string) (map[string]interface{}, error) {
	return workspacePostRaw(ctx, client, endpoint, "application/x-www-form-urlencoded", []byte(form.Encode()), step)
}

func workspacePostRaw(ctx context.Context, client tlsclient.HttpClient, endpoint, contentType string, body []byte, step string) (map[string]interface{}, error) {
	req, err := fhttp.NewRequestWithContext(ctx, "POST", endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("workspace %s: %w", step, err)
	}
	req.Header.Set("User-Agent", vkCookieUA)
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Language", "en-GB,en;q=0.9")
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Origin", workspaceOrigin)
	req.Header.Set("Referer", workspaceReferer)

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("workspace %s: %w", step, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, fmt.Errorf("workspace %s: read answer: %w", step, err)
	}
	var decoded map[string]interface{}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, fmt.Errorf("workspace %s: answer is not JSON (HTTP %d, %d bytes)", step, resp.StatusCode, len(raw))
	}
	return decoded, nil
}

func workspaceStatus(resp map[string]interface{}, step string) error {
	st, _ := resp["status"].(map[string]interface{})
	codeV, ok := st["code"]
	if !ok {
		return fmt.Errorf("workspace %s: answer has no status code", step)
	}
	if int(vkErrorCode(codeV)) == workspaceStatusDone {
		return nil
	}
	reason, _ := st["reason"].(string)
	return fmt.Errorf("workspace %s: status %d %s", step, int(vkErrorCode(codeV)), reason)
}

func workspaceOKError(resp map[string]interface{}, step string) error {
	codeV, ok := resp["error_code"]
	if !ok {
		return nil
	}
	code := int(vkErrorCode(codeV))
	if code == 0 {
		return nil
	}
	msg, _ := resp["error_msg"].(string)
	return fmt.Errorf("workspace %s: okcdn error %d: %s", step, code, msg)
}

func workspaceScalar(resp map[string]interface{}, keys ...string) string {
	var cur interface{} = resp
	for _, k := range keys {
		m, ok := cur.(map[string]interface{})
		if !ok {
			return ""
		}
		cur = m[k]
	}
	switch v := cur.(type) {
	case string:
		return v
	case float64:
		return fmt.Sprintf("%.0f", v)
	}
	return ""
}
