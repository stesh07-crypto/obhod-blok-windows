package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	neturl "net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
	tlsclient "github.com/bogdanfinn/tls-client"
	"github.com/bogdanfinn/tls-client/profiles"
	"github.com/google/uuid"
)

// Account-mode VK authentication.
//
// The anonymous VK Calls path mints TURN credentials without a user session.
// Account mode instead reuses the cookies of a real VK web login (remixsid),
// exactly like the Android/iOS clients do. Cookies are supplied by the native
// VK login window in backend/vk_login_windows.go and stored in a small text
// file ("name=value; name=value").

const (
	vkCookieWebTokenURL = "https://login.vk.ru/?act=web_token"
	vkCookieAPIBaseURL  = "https://api.vk.ru/method/"
	vkCookieAppID       = "6287487"
	vkCookieAPIVersion  = "5.280"
	vkCookieAppKeyDef   = "CGMMEJLGDIHBABABA"
	vkCookieAppVersion  = "1.1"
	vkCookieUA          = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/146.0.0.0 Safari/537.36"
	vkCookieTokenTTL    = 4 * time.Minute
)

// CookieRejectedError means the saved VK session cookies are missing,
// incomplete, or rejected by VK (re-login required).
type CookieRejectedError struct {
	Reason string
}

func (e *CookieRejectedError) Error() string {
	if e == nil || e.Reason == "" {
		return "VK session cookies rejected or expired (re-login required)"
	}
	return fmt.Sprintf("VK session cookies rejected (%s)", e.Reason)
}

func isCookieRejectedError(err error) bool {
	var rej *CookieRejectedError
	return errors.As(err, &rej)
}

// FloodControlError is returned when VK rate-limits the web token endpoint.
type FloodControlError struct {
	Err error
}

func (e *FloodControlError) Error() string {
	if e == nil || e.Err == nil {
		return "VK web token rate limit"
	}
	return fmt.Sprintf("VK web token rate limit: %v", e.Err)
}

func (e *FloodControlError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

type vkCookieEntry struct {
	name  string
	value string
}

type vkCookieJarStore struct {
	mu      sync.RWMutex
	entries []vkCookieEntry
	index   map[string]int
	path    string // optional persistence target; guarded by mu
	modTime time.Time
	size    int64
}

var (
	globalVkCookies = &vkCookieJarStore{index: make(map[string]int)}

	vkCookieTokenMu       sync.Mutex
	vkCookieTokenFetchMu  sync.Mutex
	cachedWebAccessToken  string
	cachedWebTokenExpires time.Time
	cachedOkPublicKey     string
)

func (s *vkCookieJarStore) SetRaw(raw string) {
	parsed := parseVKCookieEntries(raw)
	s.mu.Lock()
	s.entries = s.entries[:0]
	clear(s.index)
	for _, e := range parsed {
		s.index[e.name] = len(s.entries)
		s.entries = append(s.entries, e)
	}
	s.mu.Unlock()
	invalidateCachedWebToken()
}

func (s *vkCookieJarStore) HasSession() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, e := range s.entries {
		if strings.EqualFold(e.name, "remixsid") && len(strings.TrimSpace(e.value)) >= 8 {
			return true
		}
	}
	return false
}

func (s *vkCookieJarStore) Header() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.headerLocked()
}

func (s *vkCookieJarStore) headerLocked() string {
	if len(s.entries) == 0 {
		return ""
	}
	var b strings.Builder
	for i, e := range s.entries {
		if i > 0 {
			b.WriteString("; ")
		}
		b.WriteString(e.name)
		b.WriteByte('=')
		b.WriteString(e.value)
	}
	return b.String()
}

func (s *vkCookieJarStore) MergeSetCookies(cookies []*fhttp.Cookie, now time.Time) bool {
	if len(cookies) == 0 {
		return false
	}
	s.mu.Lock()
	changed := false
	for _, c := range cookies {
		if c == nil || strings.TrimSpace(c.Name) == "" {
			continue
		}
		name := strings.TrimSpace(c.Name)
		val := strings.TrimSpace(c.Value)
		expired := strings.EqualFold(val, "DELETED") ||
			c.MaxAge < 0 ||
			(!c.Expires.IsZero() && !c.Expires.After(now))
		if expired {
			if idx, ok := s.index[name]; ok {
				s.entries = append(s.entries[:idx], s.entries[idx+1:]...)
				delete(s.index, name)
				for i := idx; i < len(s.entries); i++ {
					s.index[s.entries[i].name] = i
				}
				changed = true
			}
			continue
		}
		if val == "" {
			continue
		}
		if idx, ok := s.index[name]; ok {
			if s.entries[idx].value != val {
				s.entries[idx].value = val
				changed = true
			}
			continue
		}
		s.index[name] = len(s.entries)
		s.entries = append(s.entries, vkCookieEntry{name: name, value: val})
		changed = true
	}
	if changed && s.path != "" {
		if err := s.persistLocked(); err != nil {
			log.Printf("[VK Cookie] Не удалось обновить файл кук: %v", err)
		}
	}
	s.mu.Unlock()
	return changed
}

// persistLocked writes the current cookie header to s.path. Caller holds s.mu.
func (s *vkCookieJarStore) persistLocked() error {
	hdr := s.headerLocked()
	if hdr == "" {
		return nil
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, []byte(hdr), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if st, err := os.Stat(s.path); err == nil {
		s.modTime = st.ModTime()
		s.size = st.Size()
	}
	return nil
}

func parseVKCookieEntries(raw string) []vkCookieEntry {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	if strings.HasPrefix(raw, "{") {
		var obj struct {
			Cookies string `json:"cookies"`
		}
		if err := json.Unmarshal([]byte(raw), &obj); err == nil {
			raw = strings.TrimSpace(obj.Cookies)
		}
	}
	if len(raw) >= 7 && strings.EqualFold(raw[:7], "cookie:") {
		raw = strings.TrimSpace(raw[7:])
	}
	var out []vkCookieEntry
	idx := make(map[string]int)
	for _, part := range strings.Split(raw, ";") {
		part = strings.TrimSpace(part)
		eq := strings.IndexByte(part, '=')
		if eq <= 0 {
			continue
		}
		name := strings.TrimSpace(part[:eq])
		val := strings.TrimSpace(part[eq+1:])
		if name == "" || val == "" || strings.EqualFold(val, "DELETED") {
			continue
		}
		if pos, ok := idx[name]; ok {
			out[pos].value = val
		} else {
			idx[name] = len(out)
			out = append(out, vkCookieEntry{name: name, value: val})
		}
	}
	return out
}

// SetVKCookiesRaw installs cookies collected by the native login window.
func SetVKCookiesRaw(raw string) {
	globalVkCookies.SetRaw(raw)
	if globalVkCookies.HasSession() {
		log.Printf("[VK Cookie] Веб-сессия VK установлена для получения TURN")
	} else {
		log.Printf("[VK Cookie] Куки установлены, но активный remixsid не найден")
	}
}

// ClearVKCookies drops the in-memory session (logout).
func ClearVKCookies() {
	globalVkCookies.mu.Lock()
	globalVkCookies.entries = nil
	clear(globalVkCookies.index)
	globalVkCookies.path = ""
	globalVkCookies.modTime = time.Time{}
	globalVkCookies.size = 0
	globalVkCookies.mu.Unlock()
	invalidateCachedWebToken()
	log.Printf("[VK Cookie] Веб-сессия VK очищена")
}

// LoadVKCookiesFile reads a cookie file once and remembers its path so that
// refreshed cookies are written back automatically.
func LoadVKCookiesFile(path string) error {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	globalVkCookies.SetRaw(string(raw))
	globalVkCookies.mu.Lock()
	globalVkCookies.path = path
	if st, statErr := os.Stat(path); statErr == nil {
		globalVkCookies.modTime = st.ModTime()
		globalVkCookies.size = st.Size()
	}
	globalVkCookies.mu.Unlock()
	if globalVkCookies.HasSession() {
		log.Printf("[VK Cookie] Загружена веб-сессия VK для фонового получения TURN")
	} else {
		log.Printf("[VK Cookie] Файл кук прочитан, но активный remixsid не найден")
	}
	return nil
}

// loadVKCookiesFileIfChanged reloads the file only when it was touched.
func loadVKCookiesFileIfChanged(path string) {
	path = strings.TrimSpace(path)
	if path == "" {
		return
	}
	st, err := os.Stat(path)
	if err != nil {
		return
	}
	globalVkCookies.mu.RLock()
	same := globalVkCookies.path == path &&
		globalVkCookies.size == st.Size() &&
		globalVkCookies.modTime.Equal(st.ModTime())
	globalVkCookies.mu.RUnlock()
	if same {
		return
	}
	if err := LoadVKCookiesFile(path); err != nil {
		log.Printf("[VK Cookie] Не удалось прочитать куки: %v", err)
	}
}

func hasVkCookieSession() bool {
	return globalVkCookies.HasSession()
}

func invalidateCachedWebToken() {
	vkCookieTokenMu.Lock()
	cachedWebAccessToken = ""
	cachedWebTokenExpires = time.Time{}
	cachedOkPublicKey = ""
	vkCookieTokenMu.Unlock()
}

func getCachedWebToken() (token, appKey string, ok bool) {
	vkCookieTokenMu.Lock()
	defer vkCookieTokenMu.Unlock()
	if cachedWebAccessToken == "" || time.Now().After(cachedWebTokenExpires) {
		return "", "", false
	}
	return cachedWebAccessToken, cachedOkPublicKey, true
}

func setCachedWebToken(token, appKey string) {
	vkCookieTokenMu.Lock()
	cachedWebAccessToken = token
	cachedOkPublicKey = appKey
	cachedWebTokenExpires = time.Now().Add(vkCookieTokenTTL)
	vkCookieTokenMu.Unlock()
}

func newVKCookieHTTPClient() (tlsclient.HttpClient, error) {
	return tlsclient.NewHttpClient(
		tlsclient.NewNoopLogger(),
		tlsclient.WithTimeoutSeconds(20),
		tlsclient.WithClientProfile(profiles.Chrome_146),
		tlsclient.WithNotFollowRedirects(),
	)
}

func vkCookiePostForm(
	ctx context.Context,
	client tlsclient.HttpClient,
	endpoint string,
	form neturl.Values,
	bearer string,
	sendCookies bool,
) (map[string]interface{}, error) {
	req, err := fhttp.NewRequestWithContext(ctx, "POST", endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", vkCookieUA)
	req.Header.Set("Accept", "*/*")
	if sendCookies {
		req.Header.Set("Origin", "https://vk.ru")
		req.Header.Set("Referer", "https://vk.ru/")
		if hdr := globalVkCookies.Header(); hdr != "" {
			req.Header.Set("Cookie", hdr)
		}
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if sendCookies {
		if parsed, parseErr := neturl.Parse(endpoint); parseErr == nil && isTrustedVKCookieHost(parsed.Hostname()) {
			globalVkCookies.MergeSetCookies(resp.Cookies(), time.Now())
		}
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		return nil, &CookieRejectedError{Reason: fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		loc := resp.Header.Get("Location")
		lower := strings.ToLower(loc)
		if strings.Contains(lower, "login") || strings.Contains(lower, "auth") {
			return nil, &CookieRejectedError{Reason: "redirect to login"}
		}
		return nil, fmt.Errorf("unexpected redirect (%s -> %s)", endpoint, loc)
	}
	var decoded map[string]interface{}
	if err := json.Unmarshal(body, &decoded); err != nil {
		ct := strings.ToLower(resp.Header.Get("Content-Type"))
		if strings.Contains(ct, "html") && strings.Contains(endpoint, "web_token") {
			return nil, &CookieRejectedError{Reason: "web_token returned HTML login page"}
		}
		return nil, fmt.Errorf("json decode (%s, status=%d): %w", endpoint, resp.StatusCode, err)
	}
	return decoded, nil
}

func isTrustedVKCookieHost(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	return host == "vk.ru" || host == "vk.com" ||
		strings.HasSuffix(host, ".vk.ru") || strings.HasSuffix(host, ".vk.com")
}

func obtainCookieWebTokenAndKey(ctx context.Context, client tlsclient.HttpClient) (string, string, error) {
	vkCookieTokenFetchMu.Lock()
	defer vkCookieTokenFetchMu.Unlock()

	if tok, key, ok := getCachedWebToken(); ok {
		return tok, key, nil
	}

	webResp, err := vkCookiePostForm(ctx, client, vkCookieWebTokenURL, neturl.Values{
		"version": {"1"},
		"app_id":  {vkCookieAppID},
	}, "", true)
	if err != nil {
		return "", "", fmt.Errorf("web_token: %w", err)
	}
	vkToken, err := parseWebTokenResponse(webResp)
	if err != nil {
		return "", "", err
	}

	appKey := vkCookieAppKeyDef
	settingsResp, err := vkCookiePostForm(ctx, client, vkCookieAPIBaseURL+"calls.getSettings", neturl.Values{
		"v": {vkCookieAPIVersion},
	}, vkToken, true)
	if err != nil {
		log.Printf("[VK Cookie] calls.getSettings warning: %v (using default app key)", err)
	} else if apiErr := vkCookieAPIError(settingsResp); apiErr != nil {
		if isCookieRejectedError(apiErr) {
			return "", "", apiErr
		}
		log.Printf("[VK Cookie] calls.getSettings API warning: %v", apiErr)
	} else {
		if k, err := extractVKCallsStr(settingsResp, "response", "settings", "public_key"); err == nil && k != "" {
			appKey = k
		} else if k, err := extractVKCallsStr(settingsResp, "response", "public_key"); err == nil && k != "" {
			appKey = k
		}
	}

	setCachedWebToken(vkToken, appKey)
	return vkToken, appKey, nil
}

func parseWebTokenResponse(resp map[string]interface{}) (string, error) {
	if token, err := extractVKCallsStr(resp, "data", "access_token"); err == nil && strings.TrimSpace(token) != "" {
		return token, nil
	}
	info, _ := extractVKCallsStr(resp, "error_info")
	errCode := 0
	errMsg := ""
	if errObj, ok := resp["error"].(map[string]interface{}); ok {
		errCode = vkErrorCode(errObj["error_code"])
		errMsg, _ = errObj["error_msg"].(string)
	}
	lower := strings.ToLower(info + " " + errMsg)
	if errCode == 9 || errCode == 29 || strings.Contains(lower, "flood") || strings.Contains(lower, "too many") {
		return "", &FloodControlError{Err: fmt.Errorf("web_token rate limit (code=%d %s)", errCode, info)}
	}
	reason := strings.TrimSpace(info)
	if reason == "" {
		reason = strings.TrimSpace(errMsg)
	}
	if reason == "" {
		reason = "empty web_token"
	}
	return "", &CookieRejectedError{Reason: reason}
}

func vkCookieAPIError(resp map[string]interface{}) error {
	errObj, ok := resp["error"].(map[string]interface{})
	if !ok {
		return nil
	}
	code := vkErrorCode(errObj["error_code"])
	msg, _ := errObj["error_msg"].(string)
	if code == 0 && msg == "" {
		return nil
	}
	if code == 5 || strings.Contains(strings.ToLower(msg), "user authorization failed") {
		invalidateCachedWebToken()
		return &CookieRejectedError{Reason: fmt.Sprintf("error_code=%d %s", code, msg)}
	}
	if callErr := fatalCallError(resp); callErr != nil {
		return callErr
	}
	return &vkCallsVKAPIError{Code: code, Message: msg}
}

func classifyCookieOKJoinError(resp map[string]interface{}) error {
	code := vkErrorCode(resp["error_code"])
	if code == 0 {
		return nil
	}
	msg, _ := resp["error_msg"].(string)
	lower := strings.ToLower(msg)
	if code == 951 || code == 954 || code == 9000 ||
		strings.Contains(lower, "not_found") ||
		strings.Contains(lower, "not found") ||
		strings.Contains(lower, "invalid") ||
		strings.Contains(lower, "ended") ||
		strings.Contains(lower, "finished") ||
		strings.Contains(lower, "conversation") {
		return &CallUnavailableError{Code: code, Message: msg}
	}
	return &vkCallsOKAPIError{Code: code, Message: msg}
}

// fetchVKCredsByCookies mints TURN credentials via the logged-in VK web
// session cookies (remixsid + p) without opening a WebView.
func fetchVKCredsByCookies(ctx context.Context, link string, streamID int) (string, string, []string, error) {
	if !hasVkCookieSession() {
		return "", "", nil, &CookieRejectedError{Reason: "no remixsid cookie"}
	}
	joinLink := strings.TrimSpace(link)
	if joinLink == "" {
		return "", "", nil, &CallUnavailableError{Code: 9000, Message: "empty call hash"}
	}

	client, err := newVKCookieHTTPClient()
	if err != nil {
		return "", "", nil, fmt.Errorf("cookie HTTP client: %w", err)
	}

	vkToken, appKey, err := obtainCookieWebTokenAndKey(ctx, client)
	if err != nil {
		return "", "", nil, err
	}

	callTokResp, err := vkCookiePostForm(ctx, client, vkCookieAPIBaseURL+"messages.getCallToken", neturl.Values{
		"v":   {vkCookieAPIVersion},
		"env": {"production"},
	}, vkToken, true)
	if err != nil {
		return "", "", nil, fmt.Errorf("messages.getCallToken: %w", err)
	}
	if apiErr := vkCookieAPIError(callTokResp); apiErr != nil {
		// Retry once with a fresh web_token if the cached token just expired.
		if isCookieRejectedError(apiErr) {
			vkToken, appKey, err = obtainCookieWebTokenAndKey(ctx, client)
			if err != nil {
				return "", "", nil, err
			}
			callTokResp, err = vkCookiePostForm(ctx, client, vkCookieAPIBaseURL+"messages.getCallToken", neturl.Values{
				"v":   {vkCookieAPIVersion},
				"env": {"production"},
			}, vkToken, true)
			if err != nil {
				return "", "", nil, fmt.Errorf("messages.getCallToken: %w", err)
			}
			apiErr = vkCookieAPIError(callTokResp)
		}
		if apiErr != nil {
			return "", "", nil, fmt.Errorf("messages.getCallToken: %w", apiErr)
		}
	}

	authToken, err := extractVKCallsStr(callTokResp, "response", "token")
	if err != nil {
		return "", "", nil, fmt.Errorf("messages.getCallToken missing token: %w", err)
	}
	apiBaseURL, err := extractVKCallsStr(callTokResp, "response", "api_base_url")
	if err != nil {
		return "", "", nil, fmt.Errorf("messages.getCallToken missing api_base_url: %w", err)
	}
	apiBaseURL = strings.TrimRight(apiBaseURL, "/")
	if !strings.HasSuffix(apiBaseURL, "/fb.do") {
		apiBaseURL += "/fb.do"
	}

	sessionData, _ := json.Marshal(map[string]interface{}{
		"version":        3,
		"device_id":      uuid.New().String(),
		"client_version": vkCookieAppVersion,
		"client_type":    "SDK_JS",
		"auth_token":     authToken,
	})
	loginResp, err := vkCookiePostForm(ctx, client, apiBaseURL, neturl.Values{
		"method":          {"auth.anonymLogin"},
		"application_key": {appKey},
		"format":          {"JSON"},
		"session_data":    {string(sessionData)},
	}, "", false)
	if err != nil {
		return "", "", nil, fmt.Errorf("okcdn auth.anonymLogin: %w", err)
	}
	if okErr := classifyCookieOKJoinError(loginResp); okErr != nil {
		return "", "", nil, fmt.Errorf("okcdn auth.anonymLogin: %w", okErr)
	}
	sessionKey, err := extractVKCallsStr(loginResp, "session_key")
	if err != nil {
		return "", "", nil, fmt.Errorf("okcdn auth.anonymLogin missing session_key: %w", err)
	}

	joinResp, err := vkCookiePostForm(ctx, client, apiBaseURL, neturl.Values{
		"method":          {"vchat.joinConversationByLink"},
		"session_key":     {sessionKey},
		"application_key": {appKey},
		"format":          {"JSON"},
		"joinLink":        {joinLink},
		"isVideo":         {"false"},
		"isAudio":         {"false"},
		"protocolVersion": {"5"},
		"capabilities":    {"2F7F"},
	}, "", false)
	if err != nil {
		return "", "", nil, fmt.Errorf("okcdn join: %w", err)
	}
	if okErr := classifyCookieOKJoinError(joinResp); okErr != nil {
		return "", "", nil, okErr
	}

	user, err := extractVKCallsStr(joinResp, "turn_server", "username")
	if err != nil {
		return "", "", nil, fmt.Errorf("okcdn join missing turn_server.username: %w", err)
	}
	pass, err := extractVKCallsStr(joinResp, "turn_server", "credential")
	if err != nil {
		return "", "", nil, fmt.Errorf("okcdn join missing turn_server.credential: %w", err)
	}
	addrs := parseVKCallsTURNAddresses(joinResp)
	if len(addrs) == 0 {
		return "", "", nil, fmt.Errorf("okcdn join: turn_server.urls empty")
	}

	// The signed-in account joins the call as a real participant just to mint
	// TURN credentials. Leave immediately: otherwise the account stays listed
	// in the call (and VK creates the "Звонок" chat for it). The relay keeps
	// accepting the credentials after the hang-up, so the tunnel is unaffected.
	go hangupVKCall(client, apiBaseURL, appKey, sessionKey, joinResp, streamID)

	log.Printf("[STREAM %d] [VK Cookie] TURN получены напрямую для %s… (urls=%d)", streamID, shortHashLog(joinLink), len(addrs))
	return user, pass, addrs, nil
}

// hangupVKCall takes the account out of the call as soon as the TURN
// credentials are minted. Best-effort: the mint result does not depend on it.
func hangupVKCall(
	client tlsclient.HttpClient,
	apiBaseURL, appKey, sessionKey string,
	joinResp map[string]interface{},
	streamID int,
) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[STREAM %d] [VK Cookie] hangup panic: %v", streamID, r)
		}
	}()

	conversationID := vkCookieConversationID(joinResp)
	if conversationID == "" {
		log.Printf("[STREAM %d] [VK Cookie] join response has no conversation id, hangup skipped", streamID)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resp, err := vkCookiePostForm(ctx, client, apiBaseURL, neturl.Values{
		"method":          {"vchat.hangupConversation"},
		"application_key": {appKey},
		"format":          {"JSON"},
		"conversationId":  {conversationID},
		"session_key":     {sessionKey},
		"reason":          {"HUNGUP"},
	}, "", false)
	if err != nil {
		log.Printf("[STREAM %d] [VK Cookie] hangup %s failed: %v", streamID, conversationID, err)
		return
	}
	if apiErr := classifyCookieOKJoinError(resp); apiErr != nil {
		log.Printf("[STREAM %d] [VK Cookie] hangup %s rejected: %v", streamID, conversationID, apiErr)
		return
	}
	log.Printf("[STREAM %d] [VK Cookie] вышли из звонка %s, TURN остаётся рабочим", streamID, conversationID)
}

// vkCookieConversationID reads the call/conversation id from the join
// response; OK API returns it as a string or a JSON number depending on the
// endpoint version.
func vkCookieConversationID(resp map[string]interface{}) string {
	switch v := resp["id"].(type) {
	case string:
		return strings.TrimSpace(v)
	case float64:
		return strconv.FormatInt(int64(v), 10)
	case json.Number:
		return v.String()
	default:
		return ""
	}
}

func shortHashLog(hash string) string {
	hash = strings.TrimSpace(hash)
	if len(hash) <= 10 {
		return hash
	}
	return hash[:10] + "…"
}
