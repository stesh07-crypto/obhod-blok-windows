#!/usr/bin/env python3
from __future__ import annotations

import shutil
import sys
from pathlib import Path

ROOT = Path(sys.argv[1] if len(sys.argv) > 1 else ".").resolve()
OVERLAY = Path(sys.argv[2] if len(sys.argv) > 2 else Path(__file__).resolve().parents[1] / "overlay").resolve()


def read(rel: str) -> str:
    return (ROOT / rel).read_text(encoding="utf-8")


def write(rel: str, text: str) -> None:
    p = ROOT / rel
    p.parent.mkdir(parents=True, exist_ok=True)
    p.write_text(text, encoding="utf-8")


def replace_once(rel: str, old: str, new: str) -> None:
    s = read(rel)
    if old not in s:
        # The target files are CRLF on Windows while markers use LF. Retry with CRLF markers.
        old_crlf = old.replace("\r\n", "\n").replace("\n", "\r\n")
        new_crlf = new.replace("\r\n", "\n").replace("\n", "\r\n")
        if old_crlf in s:
            old, new = old_crlf, new_crlf
        else:
            raise RuntimeError(f"marker not found in {rel}: {old[:100]!r}")
    write(rel, s.replace(old, new, 1))


# 1. Account-mode VK implementation and the native Windows login window.
for rel in [
    "core/vk_cookie.go",
    "core/creds_workspace.go",
    "backend/vk_account.go",
    "backend/vk_login_windows.go",
    "backend/vk_login_other.go",
]:
    src = OVERLAY / rel
    dst = ROOT / rel
    dst.parent.mkdir(parents=True, exist_ok=True)
    shutil.copy2(src, dst)

# 1b. VK account card for the main Connect screen (same place as on Android).
for rel in [
    "frontend/src/components/VKAccountCard.tsx",
    "frontend/src/components/VKAccountCard.css",
]:
    src = OVERLAY / rel
    dst = ROOT / rel
    dst.parent.mkdir(parents=True, exist_ok=True)
    shutil.copy2(src, dst)

# 2. Core config: account mode plus the cookie file path.
replace_once(
    "core/main.go",
    """\tCaptchaMode string   // auto/rjs/wv
\tObfsMode    string   // audio/video
\tFingerprint string   // chrome/android/ios/safari/firefox
\tTurnTCP     bool     // использовать TCP транспорт
}
""",
    """\tCaptchaMode   string // auto/rjs/wv
\tObfsMode      string // audio/video
\tFingerprint   string // chrome/android/ios/safari/firefox
\tTurnTCP       bool   // использовать TCP транспорт
\tVKAuthMode      string // account/vkcalls/legacy
\tVKCookiesFile   string // путь к сохранённым кукам VK (account mode)
\tVKWorkspaceLink string // гостевая ссылка VK WorkSpace (режим без аккаунта)
}
""",
)

replace_once(
    "core/main.go",
    '\tc.vkAuthMode.Store(normalizeVKAuthMode("vkcalls"))',
    "\tc.vkAuthMode.Store(normalizeVKAuthMode(cfg.VKAuthMode))",
)

replace_once(
    "core/main.go",
    """func normalizeVKAuthMode(mode string) string {
\tswitch strings.ToLower(strings.TrimSpace(mode)) {
\tcase "legacy":
\t\treturn "legacy"
\tdefault:
\t\treturn "vkcalls"
\t}
}
""",
    """func normalizeVKAuthMode(mode string) string {
\tswitch strings.ToLower(strings.TrimSpace(mode)) {
\tcase "account":
\t\treturn "account"
\tcase "legacy":
\t\treturn "legacy"
\tdefault:
\t\treturn "vkcalls"
\t}
}
""",
)

replace_once(
    "core/main.go",
    """func getVKAuthMode() string {
\tif ac := getActiveCore(); ac != nil {
\t\treturn ac.getVKAuthMode()
\t}
\treturn "vkcalls"
}
""",
    """func getVKAuthMode() string {
\tif ac := getActiveCore(); ac != nil {
\t\treturn ac.getVKAuthMode()
\t}
\treturn "vkcalls"
}

// getVKCookiesFile возвращает путь к сохранённой веб-сессии VK.
func getVKCookiesFile() string {
\tif ac := getActiveCore(); ac != nil {
\t\treturn ac.cfg.VKCookiesFile
\t}
\treturn ""
}

// getVKWorkspaceLink возвращает гостевую ссылку VK WorkSpace (режим без аккаунта).
func getVKWorkspaceLink() string {
\tif ac := getActiveCore(); ac != nil {
\t\treturn strings.TrimSpace(ac.cfg.VKWorkspaceLink)
\t}
\treturn ""
}
""",
)

# 3. TURN credentials: try the real VK account first, then fall back to the
# anonymous VK Calls path. A missing/expired login never blocks connection.
# 2b. The TURN credential cache lives at package level and survives Connect/
# Disconnect. Stale creds (~10 min lifetime) made reconnects fail in anonymous
# mode, so reset the caches on every core creation.
replace_once(
    "core/vk_auth.go",
    """var credentialsStore = struct {
\tmu     sync.RWMutex
\tcaches map[int]*StreamCredentialsCache
}{
\tcaches: make(map[int]*StreamCredentialsCache),
}
""",
    """var credentialsStore = struct {
\tmu     sync.RWMutex
\tcaches map[int]*StreamCredentialsCache
}{
\tcaches: make(map[int]*StreamCredentialsCache),
}

// ResetVkCredsCache clears all cached TURN credentials. Called on every connect
// so a stale in-memory cache can never be reused after disconnect.
func ResetVkCredsCache() {
\tcredentialsStore.mu.Lock()
\tcredentialsStore.caches = make(map[int]*StreamCredentialsCache)
\tcredentialsStore.mu.Unlock()
}
""",
)

replace_once(
    "core/main.go",
    """\tc.captchaMode.Store(normalizeCaptchaMode(cfg.CaptchaMode))
\tc.vkAuthMode.Store(normalizeVKAuthMode(cfg.VKAuthMode))
\treturn c
""",
    """\tc.captchaMode.Store(normalizeCaptchaMode(cfg.CaptchaMode))
\tc.vkAuthMode.Store(normalizeVKAuthMode(cfg.VKAuthMode))
\tResetVkCredsCache()
\treturn c
""",
)

replace_once(
    "core/vk_auth.go",
    """func fetchVkCreds(ctx context.Context, link string, streamID int) (string, string, []string, error) {
\tif time.Now().Unix() < globalCaptchaLockout.Load() {
\t\treturn "", "", nil, fmt.Errorf("CAPTCHA_WAIT_REQUIRED: global lockout active")
\t}

\tif getVKAuthMode() == "vkcalls" {
\t\tif user, pass, addrs, err := getVKCredsViaVKCallsPath(ctx, link, streamID); err == nil {
\t\t\tlog.Printf("[STREAM %d] [VK Auth] Success via VK Calls path", streamID)
\t\t\treturn user, pass, addrs, nil
\t\t} else {
\t\t\tif callErr, ok := asCallUnavailableError(err); ok {
\t\t\t\tlog.Printf("[STREAM %d] [VK Auth] VK Calls path returned non-retryable call error: %v", streamID, callErr)
\t\t\t\treturn "", "", nil, callErr
\t\t\t}
\t\t\tlog.Printf("[STREAM %d] [VK Auth] VK Calls path failed (%s), falling back to legacy", streamID, describeVKCallsFailure(err))
\t\t}
\t} else {
\t\tlog.Printf("[STREAM %d] [VK Auth] Legacy mode selected, skipping VK Calls path", streamID)
\t}
""",
    """func fetchVkCreds(ctx context.Context, link string, streamID int) (string, string, []string, error) {
\tif time.Now().Unix() < globalCaptchaLockout.Load() {
\t\treturn "", "", nil, fmt.Errorf("CAPTCHA_WAIT_REQUIRED: global lockout active")
\t}

\tmode := getVKAuthMode()

\t// A VK WorkSpace call link is self-contained: join it as a guest, no
\t// VK account needed.
\tif code, ok := workspaceCodeFromLink(link); ok {
\t\tlog.Printf("[STREAM %d] [VK Auth] WorkSpace link, guest mode", streamID)
\t\treturn getVKCredsViaWorkspace(ctx, code, streamID)
\t}

\t// Account mode: reuse the cookies of a real VK web login. If the session is
\t// missing or rejected, fall through to the paths below so a connection is
\t// never blocked by an expired login.
\tif mode == "account" {
\t\tif cookiesFile := getVKCookiesFile(); cookiesFile != "" {
\t\t\tloadVKCookiesFileIfChanged(cookiesFile)
\t\t}
\t\tif hasVkCookieSession() {
\t\t\tif user, pass, addrs, err := fetchVKCredsByCookies(ctx, link, streamID); err == nil {
\t\t\t\tlog.Printf("[STREAM %d] [VK Auth] Success via VK account cookies", streamID)
\t\t\t\treturn user, pass, addrs, nil
\t\t\t} else if callErr, ok := asCallUnavailableError(err); ok {
\t\t\t\tlog.Printf("[STREAM %d] [VK Auth] VK account path returned non-retryable call error: %v", streamID, callErr)
\t\t\t\treturn "", "", nil, callErr
\t\t\t} else {
\t\t\t\tlog.Printf("[STREAM %d] [VK Auth] VK account path failed (%v), falling back to guest mode", streamID, err)
\t\t\t}
\t\t} else {
\t\t\tlog.Printf("[STREAM %d] [VK Auth] Нет активной сессии VK, используется гостевой WorkSpace", streamID)
\t\t}
\t}

\t// Guest mode without a VK account: the installation's own WorkSpace call.
\tif mode != "legacy" {
\t\tif wsLink := getVKWorkspaceLink(); wsLink != "" {
\t\t\tif code, ok := workspaceCodeFromLink(wsLink); ok {
\t\t\t\tif user, pass, addrs, err := getVKCredsViaWorkspace(ctx, code, streamID); err == nil {
\t\t\t\t\tlog.Printf("[STREAM %d] [VK Auth] Success via VK WorkSpace guest", streamID)
\t\t\t\t\treturn user, pass, addrs, nil
\t\t\t\t} else {
\t\t\t\t\tlog.Printf("[STREAM %d] [VK Auth] WorkSpace guest failed (%v), falling back", streamID, err)
\t\t\t\t}
\t\t\t}
\t\t}
\t}

\tif mode == "vkcalls" || mode == "account" {
\t\tif user, pass, addrs, err := getVKCredsViaVKCallsPath(ctx, link, streamID); err == nil {
\t\t\tlog.Printf("[STREAM %d] [VK Auth] Success via VK Calls path", streamID)
\t\t\treturn user, pass, addrs, nil
\t\t} else {
\t\t\tif callErr, ok := asCallUnavailableError(err); ok {
\t\t\t\tlog.Printf("[STREAM %d] [VK Auth] VK Calls path returned non-retryable call error: %v", streamID, callErr)
\t\t\t\treturn "", "", nil, callErr
\t\t\t}
\t\t\tlog.Printf("[STREAM %d] [VK Auth] VK Calls path failed (%s), falling back to legacy", streamID, describeVKCallsFailure(err))
\t\t}
\t} else {
\t\tlog.Printf("[STREAM %d] [VK Auth] Legacy mode selected, skipping VK Calls path", streamID)
\t}
""",
)

# 4. Backend models: account mode is an optional addition.
replace_once(
    "backend/types.go",
    """\tFingerprint string   `json:"fingerprint,omitempty"` // chrome/android/ios/safari/firefox
\tTurnTCP     bool     `json:"turnTcp,omitempty"`    // использовать TCP транспорт
}
""",
    """\tFingerprint string   `json:"fingerprint,omitempty"` // chrome/android/ios/safari/firefox
\tTurnTCP     bool     `json:"turnTcp,omitempty"`    // использовать TCP транспорт
\tVKAuthMode  string   `json:"vkAuthMode,omitempty"` // account/anonymous
}
""",
)

replace_once(
    "backend/types.go",
    """\tObfsAccepted bool   `json:"obfsAccepted"` // пользователь принял предупреждение об обфускации
\tTurnTCP      bool   `json:"turnTcp"`      // использовать TCP транспорт
}
""",
    """\tObfsAccepted    bool   `json:"obfsAccepted"`             // пользователь принял предупреждение об обфускации
\tTurnTCP         bool   `json:"turnTcp"`                  // использовать TCP транспорт
\tVKAuthMode      string `json:"vkAuthMode"`               // account/anonymous
\tVKWorkspaceLink string `json:"vkWorkspaceLink,omitempty"` // гостевая ссылка VK WorkSpace
}
""",
)

# 5. Persist the account mode and the VK cookie file.
# Account mode is the default; an explicit "anonymous" in config.json is respected.
_store_new = """func (s *Store) LoadSettings() AppSettings {
\tdefaults := AppSettings{AutoStart: true, ObfsMode: "audio", ObfsAccepted: false, VKAuthMode: "account"}
\tdata, err := os.ReadFile(filepath.Join(s.baseDir, "config.json"))
\tif err != nil {
\t\treturn defaults
\t}
\tvar settings AppSettings
\tif err := json.Unmarshal(data, &settings); err != nil {
\t\treturn defaults
\t}
\tif !settings.ObfsAccepted {
\t\tsettings.ObfsMode = "audio"
\t}
\tif settings.VKAuthMode != "anonymous" {
\t\tsettings.VKAuthMode = "account"
\t}
\treturn settings
}
"""
_store_old_upstream = """func (s *Store) LoadSettings() AppSettings {
\tdefaults := AppSettings{AutoStart: true, ObfsMode: "audio", ObfsAccepted: false}
\tdata, err := os.ReadFile(filepath.Join(s.baseDir, "config.json"))
\tif err != nil {
\t\treturn defaults
\t}
\tvar settings AppSettings
\tif err := json.Unmarshal(data, &settings); err != nil {
\t\treturn defaults
\t}
\tif !settings.ObfsAccepted {
\t\tsettings.ObfsMode = "audio"
\t}
\treturn settings
}
"""
_store_old_patched = """func (s *Store) LoadSettings() AppSettings {
\tdefaults := AppSettings{AutoStart: true, ObfsMode: "audio", ObfsAccepted: false, VKAuthMode: "anonymous"}
\tdata, err := os.ReadFile(filepath.Join(s.baseDir, "config.json"))
\tif err != nil {
\t\treturn defaults
\t}
\tvar settings AppSettings
\tif err := json.Unmarshal(data, &settings); err != nil {
\t\treturn defaults
\t}
\tif !settings.ObfsAccepted {
\t\tsettings.ObfsMode = "audio"
\t}
\tif settings.VKAuthMode != "account" {
\t\tsettings.VKAuthMode = "anonymous"
\t}
\treturn settings
}
"""
try:
    replace_once("backend/store.go", _store_old_upstream, _store_new)
except RuntimeError:
    replace_once("backend/store.go", _store_old_patched, _store_new)

replace_once(
    "backend/store.go",
    """// SaveSettings сохраняет настройки в config.json (атомарно).
func (s *Store) SaveSettings(settings AppSettings) error {
\tdata, err := json.MarshalIndent(settings, "", "  ")
\tif err != nil {
\t\treturn err
\t}
\treturn atomicWrite(filepath.Join(s.baseDir, "config.json"), data)
}
""",
    """// SaveSettings сохраняет настройки в config.json (атомарно).
func (s *Store) SaveSettings(settings AppSettings) error {
\tdata, err := json.MarshalIndent(settings, "", "  ")
\tif err != nil {
\t\treturn err
\t}
\treturn atomicWrite(filepath.Join(s.baseDir, "config.json"), data)
}

// VKCookiesPath — файл с куками веб-сессии VK (account mode).
func (s *Store) VKCookiesPath() string {
\treturn filepath.Join(s.baseDir, "vk_cookies.txt")
}

// SaveVKCookies сохраняет строку Cookie, полученную из окна входа VK.
func (s *Store) SaveVKCookies(raw string) error {
\traw = strings.TrimSpace(raw)
\tif raw == "" {
\t\treturn fmt.Errorf("empty VK cookies")
\t}
\treturn atomicWrite(s.VKCookiesPath(), []byte(raw))
}

// LoadVKCookies читает сохранённые куки VK.
func (s *Store) LoadVKCookies() (string, error) {
\tdata, err := os.ReadFile(s.VKCookiesPath())
\tif err != nil {
\t\treturn "", err
\t}
\treturn strings.TrimSpace(string(data)), nil
}

// DeleteVKCookies удаляет сохранённую веб-сессию VK.
func (s *Store) DeleteVKCookies() error {
\terr := os.Remove(s.VKCookiesPath())
\tif errors.Is(err, os.ErrNotExist) {
\t\treturn nil
\t}
\treturn err
}
""",
)

replace_once(
    "backend/store.go",
    """import (
\t"encoding/json"
\t"fmt"
\t"os"
\t"path/filepath"
\t"strings"
\t"time"
\t"unicode"

\t"github.com/google/uuid"
)
""",
    """import (
\t"encoding/json"
\t"errors"
\t"fmt"
\t"os"
\t"path/filepath"
\t"strings"
\t"time"
\t"unicode"

\t"github.com/google/uuid"
)
""",
)

# 6. Bridge: pass account mode and cookie path into the core.
replace_once(
    "backend/bridge.go",
    """import (
\t"context"
\t"fmt"
\t"log"
\t"sync"

\tcore "wg-turn-client"
)
""",
    """import (
\t"context"
\t"fmt"
\t"log"
\t"strings"
\t"sync"

\tcore "wg-turn-client"
)
""",
)

replace_once(
    "backend/bridge.go",
    """\thashes := params.Hashes
\tif len(hashes) == 0 {
\t\tresetRunning()
\t\treturn fmt.Errorf("нет хешей VK")
\t}
""",
    """\thashes := params.Hashes
""",
)

replace_once(
    "backend/bridge.go",
    """\tcfg := core.Config{
\t\tPeerAddr:    params.PeerAddr,
\t\tPassword:    params.Password,
\t\tHashes:      hashes,
\t\tDeviceID:    deviceID,
\t\tWorkers:     workers,
\t\tCaptchaMode: params.CaptchaMode,
\t\tObfsMode:    params.ObfsMode,
\t\tFingerprint: params.Fingerprint,
\t\tTurnTCP:     params.TurnTCP,
\t}

\tc := core.New(cfg)
""",
    """\tsettings := b.store.LoadSettings()
\tvkMode := strings.TrimSpace(params.VKAuthMode)
\tif vkMode == "" {
\t\tvkMode = settings.VKAuthMode
\t}
\tif vkMode == "" {
\t\tvkMode = "anonymous"
\t}
\tvkCookiesPath := b.store.VKCookiesPath()
\twsLink := strings.TrimSpace(settings.VKWorkspaceLink)
\tif vkMode != "legacy" && wsLink == "" {
\t\tif link, err := core.CreateWorkspaceCall(context.Background()); err != nil {
\t\t\tlog.Printf("[BRIDGE] VK WorkSpace call: %v", err)
\t\t} else {
\t\t\twsLink = link
\t\t\tsettings.VKWorkspaceLink = link
\t\t\tif err := b.store.SaveSettings(settings); err != nil {
\t\t\t\tlog.Printf("[BRIDGE] save VK WorkSpace link: %v", err)
\t\t\t}
\t\t}
\t}
\tif len(hashes) == 0 && wsLink != "" {
\t\thashes = []string{wsLink}
\t}
\tif len(hashes) == 0 {
\t\tresetRunning()
\t\treturn fmt.Errorf("нет хешей VK и не удалось создать гостевой WorkSpace-звонок")
\t}

\tcfg := core.Config{
\t\tPeerAddr:        params.PeerAddr,
\t\tPassword:        params.Password,
\t\tHashes:          hashes,
\t\tDeviceID:        deviceID,
\t\tWorkers:         workers,
\t\tCaptchaMode:     params.CaptchaMode,
\t\tObfsMode:        params.ObfsMode,
\t\tFingerprint:     params.Fingerprint,
\t\tTurnTCP:         params.TurnTCP,
\t\tVKAuthMode:      vkMode,
\t\tVKCookiesFile:   vkCookiesPath,
\t\tVKWorkspaceLink: wsLink,
\t}

\tc := core.New(cfg)
\tif vkMode == "account" {
\t\tif err := core.LoadVKCookiesFile(vkCookiesPath); err != nil {
\t\t\tlog.Printf("[BRIDGE] VK account cookies: %v", err)
\t\t}
\t}
""",
)

# 7. Frontend settings type.
replace_once(
    "frontend/src/lib/types.ts",
    "  turnTcp?: boolean;\n}",
    "  turnTcp?: boolean;\n  vkAuthMode?: 'account' | 'anonymous';\n  vkWorkspaceLink?: string;\n}",
)

# 7b. Hashes are optional now: a guest WorkSpace call is created on demand.
replace_once(
    "frontend/src/pages/Connect.tsx",
    """    if (hashes.length === 0) {
      toastStore.show(appSettings.useGlobalHashes ? 'Добавьте глобальные VK-хэши в настройках' : 'Добавьте хеши в профиле сервера');
      connectingRef.current = false;
      return;
    }
""",
    "",
)

# 8. Connect screen: explicit status badge and a labelled primary action.
replace_once(
    "frontend/src/pages/Connect.tsx",
    "  IconServer, IconGlobe, IconLockFilled, IconWifi,\n} from '@tabler/icons-react';",
    "  IconServer, IconGlobe, IconLockFilled, IconWifi, IconPower,\n} from '@tabler/icons-react';",
)

replace_once(
    "frontend/src/pages/Connect.tsx",
    "import AddServer from '../modals/Add-server';\n",
    "import AddServer from '../modals/Add-server';\nimport VKAccountCard from '../components/VKAccountCard';\n",
)

replace_once(
    "frontend/src/pages/Connect.tsx",
    """const TUNNEL_LABEL: Record<TunnelState, string> = {
  idle: 'Подключить',
  connecting: 'Подключение...',
  connected: 'Отключить',
  disconnecting: 'Отключение...',
};
""",
    """const TUNNEL_LABEL: Record<TunnelState, string> = {
  idle: 'Подключить',
  connecting: 'Подключение...',
  connected: 'Отключить',
  disconnecting: 'Отключение...',
};

const STATUS_LABEL: Record<TunnelState, string> = {
  idle: 'VPN выключен',
  connecting: 'Подключение…',
  connected: 'VPN включён',
  disconnecting: 'Отключение…',
};

const CTA_LABEL: Record<TunnelState, string> = {
  idle: 'Подключить',
  connecting: 'Отменить подключение',
  connected: 'Отключить',
  disconnecting: 'Отключение…',
};
""",
)

replace_once(
    "frontend/src/pages/Connect.tsx",
    '      className="power-btn"\n      onClick={onTunnel}',
    '      className={`power-btn power-btn--${tunnelState}`}\n      onClick={onTunnel}',
)

replace_once(
    "frontend/src/pages/Connect.tsx",
    """        <PowerButton
          theme={theme}
          tunnelState={tunnelState}
          isActive={isActive}
          isSpinning={isSpinning}
          linkFlash={linkFlash}
          selected={selected}
          onTunnel={handleTunnel}
        />

        <span className="tunnel-label">{selected ? TUNNEL_LABEL[tunnelState] : 'Нет серверов'}</span>
""",
    """        <div className="connect-hero">
          <PowerButton
            theme={theme}
            tunnelState={tunnelState}
            isActive={isActive}
            isSpinning={isSpinning}
            linkFlash={linkFlash}
            selected={selected}
            onTunnel={handleTunnel}
          />

          <div className={`state-badge state-badge--${selected ? tunnelState : 'empty'}`}>
            <span className="state-dot" />
            <span>{selected ? STATUS_LABEL[tunnelState] : 'Нет серверов'}</span>
          </div>

          <button
            type="button"
            className={`connect-cta connect-cta--${tunnelState}`}
            onClick={handleTunnel}
            disabled={!selected || tunnelState === 'disconnecting'}
          >
            <IconPower size={20} stroke={2.2} />
            <span>{selected ? CTA_LABEL[tunnelState] : 'Добавьте сервер'}</span>
          </button>

          <VKAccountCard />
        </div>
""",
)

replace_once(
    "frontend/src/pages/Connect.css",
    ".tunnel-label { position: absolute; top: 50%; left: 50%; transform: translate(-50%, calc(-50% + 80px)); font-size: 13px; color: var(--text-3); pointer-events: none; }",
    """.connect-hero { display: flex; flex-direction: column; align-items: center; gap: 14px; }
.state-badge { display: inline-flex; align-items: center; gap: 8px; padding: 7px 14px; border-radius: 999px; border: 1px solid var(--border); background: var(--bg-2); font-size: 13px; font-weight: 600; color: var(--text-3); }
.state-dot { width: 8px; height: 8px; border-radius: 50%; background: var(--text-4); flex: 0 0 auto; }
.state-badge--connected { color: #22c55e; border-color: rgba(34, 197, 94, 0.4); background: rgba(34, 197, 94, 0.1); }
.state-badge--connected .state-dot { background: #22c55e; box-shadow: 0 0 10px rgba(34, 197, 94, 0.7); }
.state-badge--connecting, .state-badge--disconnecting { color: #f59e0b; border-color: rgba(245, 158, 11, 0.4); background: rgba(245, 158, 11, 0.1); }
.state-badge--connecting .state-dot, .state-badge--disconnecting .state-dot { background: #f59e0b; animation: state-pulse 1s ease-in-out infinite; }
.state-badge--empty { color: var(--text-4); }
@keyframes state-pulse { 0%, 100% { opacity: 1; } 50% { opacity: 0.35; } }
.connect-cta { display: flex; align-items: center; justify-content: center; gap: 10px; min-width: 230px; padding: 14px 26px; border-radius: 14px; border: 1px solid var(--border); background: var(--bg-2); color: var(--text); font-family: 'Geist', sans-serif; font-size: 16px; font-weight: 650; cursor: pointer; transition: transform 0.15s, background 0.15s, border-color 0.15s, box-shadow 0.15s; }
.connect-cta:hover:not(:disabled) { transform: translateY(-1px); border-color: var(--accent); }
.connect-cta--connected { background: #16a34a; border-color: #16a34a; color: #fff; box-shadow: 0 10px 28px rgba(22, 163, 74, 0.3); }
.connect-cta--connected:hover:not(:disabled) { background: #15803d; border-color: #15803d; }
.connect-cta--connecting { background: rgba(245, 158, 11, 0.12); border-color: rgba(245, 158, 11, 0.5); color: #f59e0b; }
.connect-cta--disconnecting { opacity: 0.75; cursor: wait; }
.connect-cta:disabled { opacity: 0.5; cursor: not-allowed; transform: none; }
.power-btn--connected .orb { filter: drop-shadow(0 0 20px rgba(34, 197, 94, 0.55)); }
.power-btn--connecting .orb { filter: drop-shadow(0 0 20px rgba(245, 158, 11, 0.5)); }""",
)

print("VK account and connect-screen redesign applied successfully")
