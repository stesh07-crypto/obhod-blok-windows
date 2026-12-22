import { useEffect, useState } from 'react';
import { IconBrandVk, IconCheck } from '@tabler/icons-react';
import { GetVKAccountStatus, SetVKAuthMode, VKCreateWorkspaceCall, VKLogin, VKLogout } from '../../wailsjs/go/backend/App';
import { toastStore } from '../lib/stores/toastStore';
import './VKAccountCard.css';

interface VKStatus {
  loggedIn: boolean;
  mode: string;
  workspaceReady?: boolean;
}

export default function VKAccountCard() {
  const [status, setStatus] = useState<VKStatus>({ loggedIn: false, mode: 'anonymous', workspaceReady: false });
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    GetVKAccountStatus().then(setStatus).catch(() => {});
  }, []);

  // Текущий режим: аккаунт активен только если есть cookies и режим задан как account.
  const accountActive = status.loggedIn && status.mode === 'account';
  const guestActive = !accountActive;

  const login = async () => {
    if (busy) return;
    setBusy(true);
    try {
      const next = await VKLogin();
      setStatus(next);
      if (next.loggedIn) {
        const switched = await SetVKAuthMode('account').catch(() => null);
        if (switched) setStatus(switched);
        toastStore.show('Аккаунт VK подключён', 3000);
      }
    } catch (e) {
      const msg = e instanceof Error ? e.message : String(e);
      if (!msg.includes('отменён')) toastStore.show(msg, 5000);
    } finally {
      setBusy(false);
    }
  };

  const logout = async () => {
    if (busy) return;
    setBusy(true);
    try {
      const next = await VKLogout();
      setStatus(next);
      toastStore.show('Вы вышли из аккаунта VK', 3000);
    } catch (e) {
      toastStore.show(e instanceof Error ? e.message : String(e), 4000);
    } finally {
      setBusy(false);
    }
  };

  const refreshWorkspace = async () => {
    if (busy) return;
    setBusy(true);
    try {
      const next = await VKCreateWorkspaceCall();
      setStatus(next);
      toastStore.show('Гостевой звонок WorkSpace создан', 3000);
    } catch (e) {
      toastStore.show(e instanceof Error ? e.message : String(e), 5000);
    } finally {
      setBusy(false);
    }
  };

  const selectMode = async (mode: 'account' | 'anonymous') => {
    if (busy) return;
    const active = mode === 'account' ? accountActive : guestActive;
    if (active) return;
    if (mode === 'account' && !status.loggedIn) {
      await login();
      return;
    }
    setBusy(true);
    try {
      const next = await SetVKAuthMode(mode);
      setStatus(next);
      toastStore.show(mode === 'account' ? 'Режим: аккаунт VK' : 'Гостевой режим (без аккаунта)', 3000);
    } catch (e) {
      toastStore.show(e instanceof Error ? e.message : String(e), 5000);
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className={`vk-card${accountActive ? ' vk-card--on' : ''}`}>
      <div className="vk-card-head">
        <span className="vk-card-icon"><IconBrandVk size={18} /></span>
        <div className="vk-card-head-info">
          <div className="vk-card-title">Режим обхода</div>
          <div className="vk-card-sub">
            {accountActive
              ? 'Аккаунт VK — обход через ваш аккаунт'
              : 'Гостевой режим — обход по ссылкам WorkSpace, аккаунт не нужен'}
          </div>
        </div>
        {accountActive && (
          <button type="button" className="vk-card-link" onClick={logout} disabled={busy}>
            {busy ? '…' : 'Выйти'}
          </button>
        )}
      </div>

      <div className="vk-modes">
        <button
          type="button"
          className={`vk-mode${accountActive ? ' vk-mode--on' : ''}`}
          onClick={() => selectMode('account')}
          disabled={busy}
        >
          <span className="vk-mode-title">Войти в аккаунт VK</span>
          <span className="vk-mode-sub">
            {accountActive ? 'Аккаунт подключён' : status.loggedIn ? 'Переключиться на аккаунт' : 'Откроется окно входа VK'}
          </span>
          {accountActive && <IconCheck size={16} className="vk-mode-check" />}
        </button>

        <button
          type="button"
          className={`vk-mode${guestActive ? ' vk-mode--on' : ''}`}
          onClick={() => selectMode('anonymous')}
          disabled={busy}
        >
          <span className="vk-mode-title">Гостевой режим (без аккаунта)</span>
          <span className="vk-mode-sub">
            {status.workspaceReady
              ? 'Гостевой звонок готов'
              : 'Создаст звонок WorkSpace при подключении'}
          </span>
          {guestActive && <IconCheck size={16} className="vk-mode-check" />}
        </button>
      </div>

      {guestActive && (
        <div className="vk-card-ws">
          <span>{status.workspaceReady ? 'Гостевой звонок WorkSpace готов' : 'Гостевой звонок создастся при подключении'}</span>
          <button type="button" className="vk-card-link" onClick={refreshWorkspace} disabled={busy}>
            {busy ? 'Создаём…' : status.workspaceReady ? 'обновить' : 'создать'}
          </button>
        </div>
      )}
    </div>
  );
}