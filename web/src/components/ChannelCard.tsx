import { useState } from 'react';
import { ArrowRight, Check, Copy, Download, KeyRound, Link2, RotateCcw } from 'lucide-react';
import { claimChannel, errorMessage } from '../lib/api';
import type { Identity, ServerConfig } from '../types';

export function shareOrigin(config: ServerConfig | null, address: string) {
  if (config?.publicUrl) return config.publicUrl;

  const current = new URL(
    window.location.hostname === 'wails.localhost' && config?.localUrl
      ? config.localUrl
      : window.location.origin,
  );

  if (
    address &&
    (current.hostname === 'localhost' ||
      current.hostname === '127.0.0.1' ||
      current.hostname === '[::1]' ||
      config?.addresses.includes(current.hostname.replace(/^\[|\]$/g, '')))
  )
    current.hostname = address.includes(':') ? `[${address}]` : address;

  return current.origin;
}

export function ChannelCard({
  identity,
  config,
  onIdentity,
  onReset,
  disabled,
}: {
  identity: Identity | null;
  config: ServerConfig | null;
  onIdentity: (identity: Identity) => void;
  onReset: () => void;
  disabled: boolean;
}) {
  const [nickname, setNickname] = useState('');
  const [key, setKey] = useState('');
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);
  const [copied, setCopied] = useState(false);
  const [showLink, setShowLink] = useState(false);
  const [shareError, setShareError] = useState('');
  const [address, setAddress] = useState('');

  const hostname = location.hostname.replace(/^\[|\]$/g, '');
  const localAddress = config?.addresses.includes(hostname);
  const selectedAddress = config?.addresses.includes(address)
    ? address
    : localAddress
      ? hostname
      : config?.addresses[0] || '';
  const origin = shareOrigin(config, selectedAddress);
  const link = identity ? `${origin}/watch/${identity.nickname}` : '';

  async function claim(event: React.FormEvent) {
    event.preventDefault();
    setBusy(true);
    setError('');

    try {
      onIdentity(await claimChannel(nickname.toLowerCase().trim(), key.trim() || undefined));
    } catch (e) {
      setError(errorMessage(e));
    } finally {
      setBusy(false);
    }
  }

  async function copy() {
    try {
      await navigator.clipboard.writeText(link);
      setShareError('');
      setShowLink(false);
      setCopied(true);
      setTimeout(() => setCopied(false), 2200);
    } catch {
      setCopied(false);
      setShowLink(true);
      setShareError('Не удалось скопировать автоматически. Скопируйте ссылку из поля ниже.');
    }
  }

  function backup() {
    const blob = new Blob([JSON.stringify(identity, null, 2)], { type: 'application/json' });
    const url = URL.createObjectURL(blob);
    const anchor = document.createElement('a');

    anchor.href = url;
    anchor.download = `sidecast-${identity!.nickname}-key.json`;
    anchor.click();
    setTimeout(() => URL.revokeObjectURL(url), 1000);
  }

  function reset() {
    if (!identity || disabled) return;
    if (
      !window.confirm(
        `Сбросить @${identity.nickname} на этом устройстве? Сохраните ключ владельца перед сбросом, если хотите вернуться к этому каналу.`,
      )
    )
      return;
    onReset();
  }

  return (
    <section className="card channel-card">
      <div className="section-heading">
        <span className="section-icon">
          <Link2 size={19} />
        </span>
        <h2>Канал</h2>
        {identity && (
          <span className="channel-nickname" title={`Канал @${identity.nickname}`}>
            @{identity.nickname}
          </span>
        )}
      </div>
      {identity ? (
        <>
          <div className="share-row">
            <button className="button secondary" type="button" onClick={copy}>
              {copied ? <Check size={16} /> : <Copy size={16} />}
              {copied ? 'Ссылка скопирована' : 'Ссылка на стрим'}
            </button>
            {shareError && (
              <p className="error" role="alert">
                {shareError}
              </p>
            )}
            {showLink && (
              <input
                aria-label="Ссылка на стрим для копирования"
                readOnly
                value={link}
                onFocus={(event) => event.target.select()}
              />
            )}
          </div>
          {!config?.publicUrl &&
            (localAddress ||
              hostname === 'localhost' ||
              hostname === '127.0.0.1' ||
              hostname === '::1') &&
            !!config &&
            config.addresses.length > 1 && (
              <label className="network-select">
                Адрес для зрителей
                <select value={selectedAddress} onChange={(e) => setAddress(e.target.value)}>
                  {config.addresses.map((ip) => (
                    <option key={ip} value={ip}>
                      {ip}
                    </option>
                  ))}
                </select>
              </label>
            )}
          <details className="key-details">
            <summary>
              <KeyRound size={14} /> Ключ владельца и восстановление
            </summary>
            <p>
              Сохраните ключ, чтобы вернуться к каналу в другом браузере. Он разрешает вести эфир —
              храните его у себя.
            </p>
            <button className="button secondary" onClick={backup}>
              <Download size={15} /> Сохранить ключ
            </button>
            <label>
              Ключ владельца
              <input
                readOnly
                type="password"
                value={identity.token}
                onFocus={(e) => e.target.select()}
              />
            </label>
          </details>
          <div className="channel-reset">
            <button className="button secondary" type="button" onClick={reset} disabled={disabled}>
              <RotateCcw size={15} /> Сбросить канал
            </button>
            <p className="field-hint">
              Удалит сохранённые имя и ключ на этом устройстве. Сам канал останется доступен по
              старому ключу.
            </p>
          </div>
        </>
      ) : (
        <>
          <p className="muted">Выберите никнейм — он станет адресом вашей трансляции.</p>
          <form onSubmit={claim} className="claim-form">
            <label htmlFor="nickname">Никнейм</label>
            <div className="claim-row">
              <span className="input-prefix">/watch/</span>
              <input
                id="nickname"
                autoComplete="username"
                placeholder="your-nickname"
                value={nickname}
                onChange={(e) => setNickname(e.target.value.toLowerCase())}
                pattern="[a-z0-9][a-z0-9_\-]{2,31}"
                minLength={3}
                maxLength={32}
                required
                disabled={busy || disabled}
              />
              <button className="button primary" disabled={busy || disabled}>
                {busy ? 'Создаём…' : 'Создать канал'}
                <ArrowRight size={16} />
              </button>
            </div>
            <span className="field-hint">3–32 символа: a–z, 0–9, дефис, подчёркивание</span>
            <details className="key-details">
              <summary>
                <KeyRound size={14} /> У меня уже есть канал
              </summary>
              <label>
                Ключ владельца
                <input
                  type="password"
                  autoComplete="off"
                  value={key}
                  onChange={(e) => setKey(e.target.value)}
                  placeholder="Вставьте ключ из сохранённого файла"
                />
              </label>
              <p>Введите свой никнейм выше и нажмите «Создать канал», чтобы восстановить доступ.</p>
            </details>
          </form>
        </>
      )}
      {error && (
        <p className="error" role="alert">
          {error}
        </p>
      )}
    </section>
  );
}
