package backend

import (
	"context"
	"fmt"
	"strings"

	core "wg-turn-client"
)

// VKAccountStatus — состояние входа в аккаунт VK и гостевого WorkSpace.
type VKAccountStatus struct {
	LoggedIn       bool   `json:"loggedIn"`
	Mode           string `json:"mode"`           // account/anonymous
	WorkspaceReady bool   `json:"workspaceReady"` // гостевой звонок WorkSpace создан
}

// GetVKAccountStatus возвращает состояние веб-сессии VK.
func (a *App) GetVKAccountStatus() VKAccountStatus {
	settings := a.store.LoadSettings()
	status := VKAccountStatus{
		Mode:           settings.VKAuthMode,
		WorkspaceReady: strings.TrimSpace(settings.VKWorkspaceLink) != "",
	}
	if raw, err := a.store.LoadVKCookies(); err == nil && hasRemixsid(raw) {
		status.LoggedIn = true
	}
	if status.Mode == "" {
		status.Mode = "anonymous"
	}
	return status
}

// VKLogin открывает отдельное окно входа VK и сохраняет cookies сессии.
func (a *App) VKLogin() (VKAccountStatus, error) {
	raw, err := runVKLoginWindow(a.store.VKCookiesPath())
	if err != nil {
		return a.GetVKAccountStatus(), err
	}
	if !hasRemixsid(raw) {
		return a.GetVKAccountStatus(), fmt.Errorf("VK не вернул активную сессию (remixsid)")
	}
	if err := a.store.SaveVKCookies(raw); err != nil {
		return a.GetVKAccountStatus(), fmt.Errorf("сохранить куки VK: %w", err)
	}
	core.SetVKCookiesRaw(raw)

	settings := a.store.LoadSettings()
	settings.VKAuthMode = "account"
	if err := a.store.SaveSettings(settings); err != nil {
		return a.GetVKAccountStatus(), fmt.Errorf("сохранить режим VK: %w", err)
	}
	a.onBridgeEvent("log", "INFO", "[VK] Аккаунт VK подключён")
	return a.GetVKAccountStatus(), nil
}

// VKLogout удаляет сохранённую веб-сессию VK и возвращает анонимный режим.
func (a *App) VKLogout() (VKAccountStatus, error) {
	core.ClearVKCookies()
	if err := a.store.DeleteVKCookies(); err != nil {
		return a.GetVKAccountStatus(), fmt.Errorf("удалить куки VK: %w", err)
	}
	settings := a.store.LoadSettings()
	settings.VKAuthMode = "anonymous"
	if err := a.store.SaveSettings(settings); err != nil {
		return a.GetVKAccountStatus(), fmt.Errorf("сохранить режим VK: %w", err)
	}
	a.onBridgeEvent("log", "INFO", "[VK] Выполнен выход из аккаунта VK")
	return a.GetVKAccountStatus(), nil
}

// VKCreateWorkspaceCall создаёт новый гостевой звонок VK WorkSpace и сохраняет
// ссылку. Аккаунт VK для этого не нужен.
func (a *App) VKCreateWorkspaceCall() (VKAccountStatus, error) {
	link, err := core.CreateWorkspaceCall(context.Background())
	if err != nil {
		return a.GetVKAccountStatus(), fmt.Errorf("создать гостевой звонок WorkSpace: %w", err)
	}
	settings := a.store.LoadSettings()
	settings.VKWorkspaceLink = link
	if err := a.store.SaveSettings(settings); err != nil {
		return a.GetVKAccountStatus(), fmt.Errorf("сохранить ссылку WorkSpace: %w", err)
	}
	a.onBridgeEvent("log", "INFO", "[VK] Гостевой звонок WorkSpace создан")
	return a.GetVKAccountStatus(), nil
}

// SetVKAuthMode переключает режим получения TURN: account/anonymous.
func (a *App) SetVKAuthMode(mode string) (VKAccountStatus, error) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode != "account" && mode != "anonymous" {
		return a.GetVKAccountStatus(), fmt.Errorf("неизвестный режим VK: %s", mode)
	}
	if mode == "account" {
		raw, err := a.store.LoadVKCookies()
		if err != nil || !hasRemixsid(raw) {
			return a.GetVKAccountStatus(), fmt.Errorf("сначала войдите в аккаунт VK")
		}
		core.SetVKCookiesRaw(raw)
	}
	settings := a.store.LoadSettings()
	settings.VKAuthMode = mode
	// При переключении в гостевой режим сразу создаём звонок WorkSpace,
	// чтобы пользователю не нужно было ничего нажимать вручную.
	if mode == "anonymous" && strings.TrimSpace(settings.VKWorkspaceLink) == "" {
		if link, err := core.CreateWorkspaceCall(context.Background()); err == nil {
			settings.VKWorkspaceLink = link
			a.onBridgeEvent("log", "INFO", "[VK] Гостевой звонок WorkSpace создан")
		} else {
			a.onBridgeEvent("log", "INFO", "[VK] Гостевой звонок создастся при подключении: "+err.Error())
		}
	}
	if err := a.store.SaveSettings(settings); err != nil {
		return a.GetVKAccountStatus(), fmt.Errorf("сохранить режим VK: %w", err)
	}
	return a.GetVKAccountStatus(), nil
}

// hasRemixsid проверяет, что в строке Cookie есть непустой remixsid.
func hasRemixsid(raw string) bool {
	for _, part := range strings.Split(raw, ";") {
		part = strings.TrimSpace(part)
		if len(part) < 9 {
			continue
		}
		if !strings.EqualFold(part[:8], "remixsid") {
			continue
		}
		rest := strings.TrimSpace(part[8:])
		if strings.HasPrefix(rest, "=") && len(strings.TrimSpace(rest[1:])) >= 8 {
			return true
		}
	}
	return false
}
