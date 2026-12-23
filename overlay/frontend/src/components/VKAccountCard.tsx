import { useEffect, useState } from 'react';
import { IconBrandVk, IconCheck } from '@tabler/icons-react';
import { GetVKAccountStatus, SetVKAuthMode } from '../../wailsjs/go/backend/App';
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

  // Анонимный обход — единственный режим на карточке.
  const guestActive = !status.loggedIn || status.mode !== 'account';

  const connect = async () => {
    if (busy) return;
    setBusy(true);
    try {
      const next = await SetVKAuthMode('anonymous');
      setStatus(next);
      toastStore.show(
        next.workspaceReady
          ? 'Анонимный обход — звонок создан'
          : 'Анонимный обход — звонок создастся при подключении',
        3000,
      );
    } catch (e) {
      toastStore.show(e instanceof Error ? e.message : String(e), 5000);
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className={`vk-card${guestActive ? ' vk-card--on' : ''}`}>
      <div className="vk-card-head">
        <span className="vk-card-icon"><IconBrandVk size={18} /></span>
        <div className="vk-card-head-info">
          <div className="vk-card-title">Обход</div>
          <div className="vk-card-sub">Через виртуальный звонок VK</div>
        </div>
      </div>

      <button
        type="button"
        className={`vk-mode${guestActive ? ' vk-mode--on' : ''}`}
        onClick={connect}
        disabled={busy}
      >
        <span className="vk-mode-title">Обход</span>
        <span className="vk-mode-sub">
          {status.workspaceReady ? 'Звонок готов' : 'Звонок создастся при подключении'}
        </span>
        {guestActive && <IconCheck size={16} className="vk-mode-check" />}
      </button>

    </div>
  );
}