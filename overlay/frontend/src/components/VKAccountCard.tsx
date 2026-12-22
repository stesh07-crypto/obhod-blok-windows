import { useEffect, useState } from 'react';
import { IconBrandVk } from '@tabler/icons-react';
import { GetVKAccountStatus, VKCreateWorkspaceCall, VKLogin, VKLogout } from '../../wailsjs/go/backend/App';
import { toastStore } from '../lib/stores/toastStore';
import './VKAccountCard.css';

interface VKStatus {
  loggedIn: boolean;
  mode: string;
  workspaceReady?: boolean;
}

export default function VKAccountCard() {
  const [status, setStatus] = useState<VKStatus>({ loggedIn: false, mode: 'account', workspaceReady: false });
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    GetVKAccountStatus().then(setStatus).catch(() => {});
  }, []);

  const login = async () => {
    if (busy) return;
    setBusy(true);
    try {
      const next = await VKLogin();
      setStatus(next);
      if (next.loggedIn) toastStore.show('Аккаунт VK подключён', 3000);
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

  return (
    <div className={`vk-card${status.loggedIn ? ' vk-card--on' : ''}`}>
      <span className="vk-card-icon"><IconBrandVk size={20} /></span>
      <div className="vk-card-info">
        <div className="vk-card-title">Аккаунт VK</div>
        <div className="vk-card-sub">
          {status.loggedIn
            ? 'Подключён — обход идёт через ваш аккаунт'
            : 'Необязателен — обход работает и без входа'}
        </div>
        {!status.loggedIn && (
          <div className="vk-card-ws">
            <span>{status.workspaceReady ? 'Гостевой звонок готов' : 'Гостевой звонок создастся при подключении'}</span>
            <button type="button" className="vk-card-link" onClick={refreshWorkspace} disabled={busy}>
              {busy ? 'Создаём…' : status.workspaceReady ? 'обновить' : 'создать'}
            </button>
          </div>
        )}
      </div>
      {status.loggedIn ? (
        <div className="vk-card-right">
          <span className="vk-card-state"><span className="vk-card-dot" />Вошли</span>
          <button type="button" className="vk-card-link" onClick={logout} disabled={busy}>
            {busy ? '…' : 'Выйти'}
          </button>
        </div>
      ) : (
        <button type="button" className="vk-card-btn vk-card-btn--ghost" onClick={login} disabled={busy}>
          {busy ? 'Подождите…' : 'Войти'}
        </button>
      )}
    </div>
  );
}
