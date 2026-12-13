import { useEffect, useState } from 'react';
import { AppWindow, Monitor, RefreshCw, SlidersHorizontal, Volume2 } from 'lucide-react';
import type { StreamSettings as Settings } from '../types';
import { nativeCapture, type NativeSource } from '../lib/native';

export function StreamSettings({
  value,
  onChange,
  disabled,
  experimentalHEVC,
}: {
  value: Settings;
  onChange: (value: Settings) => void;
  disabled: boolean;
  experimentalHEVC: boolean;
}) {
  const native = nativeCapture();
  const [sources, setSources] = useState<NativeSource[]>([]);
  const [sourceError, setSourceError] = useState('');
  const [refreshing, setRefreshing] = useState(false);

  useEffect(() => {
    if (!native) return;
    let active = true;
    native
      .Sources()
      .then((items) => {
        if (!active) return;
        setSources(items);
        if (!value.sourceId && items.length) onChange({ ...value, sourceId: items[0].id });
      })
      .catch((error: unknown) => {
        if (active)
          setSourceError(error instanceof Error ? error.message : 'Не удалось найти источники');
      });
    return () => {
      active = false;
    };
  }, []);

  const refreshSources = async () => {
    if (!native || refreshing) return;
    setRefreshing(true);
    const started = performance.now();

    try {
      const items = await native.Sources();
      setSources(items);
      if (!items.some((item) => item.id === value.sourceId))
        onChange({ ...value, sourceId: items[0]?.id ?? '' });
      setSourceError('');
    } catch (error) {
      setSourceError(error instanceof Error ? error.message : 'Не удалось обновить список');
    } finally {
      const remaining = Math.max(0, 650 - (performance.now() - started));
      if (remaining) await new Promise<void>((resolve) => window.setTimeout(resolve, remaining));
      setRefreshing(false);
    }
  };

  return (
    <section className="card settings-card">
      <div className="section-heading">
        <span className="section-icon">
          <SlidersHorizontal size={18} />
        </span>
        <h2>Настройки эфира</h2>
      </div>
      <fieldset disabled={disabled}>
        {native && (
          <>
            <div className="setting-label native-source-heading">
              <span id="native-source-label">Источник видео</span>
              <button
                type="button"
                className={`native-source-refresh ${refreshing ? 'refreshing' : ''}`}
                aria-label={refreshing ? 'Обновляем список окон' : 'Обновить список окон'}
                aria-busy={refreshing}
                title="Обновить список окон"
                disabled={refreshing}
                onClick={() => void refreshSources()}
              >
                <RefreshCw size={18} aria-hidden="true" />
              </button>
            </div>
            <div
              className="native-source-list"
              role="radiogroup"
              aria-labelledby="native-source-label"
            >
              {!sources.length && <p className="native-source-empty">Источники не найдены</p>}
              {sources.map((source) => (
                <label
                  key={source.id}
                  className={`native-source-item ${value.sourceId === source.id ? 'selected' : ''}`}
                >
                  <input
                    type="radio"
                    name="native-source"
                    value={source.id}
                    checked={value.sourceId === source.id}
                    onChange={() => onChange({ ...value, sourceId: source.id })}
                  />
                  {source.icon ? (
                    <img src={source.icon} alt="" className="native-source-icon" />
                  ) : source.id.startsWith('display:') ? (
                    <Monitor size={23} className="native-source-icon" aria-hidden="true" />
                  ) : (
                    <AppWindow size={23} className="native-source-icon" aria-hidden="true" />
                  )}
                  <span className="native-source-name">{source.name}</span>
                </label>
              ))}
            </div>
            {sourceError && <p className="field-hint error">{sourceError}</p>}
          </>
        )}
        {!native && (
          <>
            <label className="setting-label" htmlFor="video-priority">
              Приоритет видео
            </label>
            <select
              id="video-priority"
              value={value.videoPriority}
              onChange={(e) =>
                onChange({ ...value, videoPriority: e.target.value as Settings['videoPriority'] })
              }
            >
              <option value="resolution">Сохранять разрешение</option>
              <option value="motion">Сохранять плавность</option>
            </select>
          </>
        )}
        {native && experimentalHEVC && (
          <>
            <div className="setting-label" id="video-codec-label">
              Кодек видео
            </div>
            <div className="segmented" role="group" aria-labelledby="video-codec-label">
              <button
                type="button"
                aria-pressed={value.videoCodec === 'h265'}
                className={value.videoCodec === 'h265' ? 'selected' : ''}
                onClick={() => onChange({ ...value, videoCodec: 'h265' })}
              >
                H.265 / HEVC
              </button>
              <button
                type="button"
                aria-pressed={value.videoCodec === 'h264'}
                className={value.videoCodec === 'h264' ? 'selected' : ''}
                onClick={() => onChange({ ...value, videoCodec: 'h264' })}
              >
                H.264
              </button>
            </div>
            <p className="field-hint">
              {value.videoCodec === 'h265'
                ? 'H.265 даёт лучшее качество в динамике: просмотр через Chrome или Edge 136+ с поддержкой HEVC. Если аппаратный HEVC недоступен, включится H.264.'
                : 'H.264 поддерживается большинством браузеров и устройств для просмотра через WebRTC.'}
            </p>
          </>
        )}
        <div className="bitrate-heading">
          <label className="setting-label" htmlFor="bitrate">
            Целевой максимум видео
          </label>
          <output htmlFor="bitrate">{value.videoBitrate} Мбит/с</output>
        </div>
        <input
          id="bitrate"
          className="bitrate-slider"
          type="range"
          min={10}
          max={30}
          step={5}
          value={value.videoBitrate}
          aria-valuetext={`${value.videoBitrate} Мбит/с`}
          onChange={(e) =>
            onChange({ ...value, videoBitrate: Number(e.target.value) as Settings['videoBitrate'] })
          }
        />
        <div className="bitrate-scale" aria-hidden="true">
          <span>10</span>
          <span>15</span>
          <span>20</span>
          <span>25</span>
          <span>30</span>
        </div>
        <p className="field-hint">
          Скорость может снижаться из-за сети. Аппаратный кодировщик иногда даёт краткие пики выше
          выбранного значения.
        </p>
        <label className="setting-label audio-checkbox">
          <input
            type="checkbox"
            checked={value.includeAudio}
            onChange={(e) => onChange({ ...value, includeAudio: e.target.checked })}
          />{' '}
          Передавать звук
        </label>
        {(!native || value.sourceId.startsWith('window:')) && (
          <>
            <div className="setting-label" id="audio-source-label">
              <Volume2 size={15} /> Источник звука
            </div>
            <div className="segmented" role="group" aria-labelledby="audio-source-label">
              <button
                type="button"
                aria-pressed={value.audioSource === 'window'}
                className={value.audioSource === 'window' ? 'selected' : ''}
                onClick={() => onChange({ ...value, audioSource: 'window' })}
              >
                Звук окна
              </button>
              <button
                type="button"
                aria-pressed={value.audioSource === 'system'}
                className={value.audioSource === 'system' ? 'selected' : ''}
                onClick={() => onChange({ ...value, audioSource: 'system' })}
              >
                Звук ПК
              </button>
            </div>
          </>
        )}
        {native ? (
          <p className="field-hint">
            {value.sourceId.startsWith('window:') && value.audioSource === 'window'
              ? 'Изолирует звук только выбранного окна приложения (без голосов из Discord и системных уведомлений).'
              : 'Передаёт общий звук основного устройства вывода Windows. Предпросмотр открыт без звука.'}
          </p>
        ) : (
          <p className="field-hint">
            В диалоге выбора источника отдельно включите или выключите передачу звука. Если
            переключатель выключен, эфир будет без аудио. «Звук ПК» может помочь убрать звуки
            DualSense, если они идут через отдельный выход.
          </p>
        )}
        <details className="settings-help">
          <summary>О видео и звуке</summary>
          <p className="field-hint">
            Разрешение — как у выбранного источника. Захват настроен на 60 FPS. Фактическая частота
            зависит от источника и нагрузки кодировщика. При перегрузке частота кадров или
            разрешение могут снизиться.
          </p>
          <p className="field-hint">
            Битрейт подбирается автоматически с целевым максимумом {value.videoBitrate} Мбит/с. Для
            каждого зрителя серверу нужен соответствующий запас исходящей скорости.
          </p>
          {!native && (
            <>
              <p className="field-hint">
                Выбор источника звука подсказывает системе захвата, какой звук предложить при выборе
                окна. Окончательное решение о передаче аудио вы принимаете в диалоге выбора
                источника. Для режима «Звук окна» выберите окно игры. Этот звук может включать
                сигналы DualSense, которые создаёт сама игра, даже если они выводятся через
                отдельное устройство. Браузер и ОС могут не поддерживать изоляцию звука окна и
                предложить системный звук или видео без звука.
              </p>
              <p className="field-hint">
                «Звук ПК» запрашивает системный звук: обычно это общий звук основного выхода,
                включая другие приложения. Звуки, направленные на отдельный аудиовыход DualSense,
                могут в него не попасть. При выборе окна браузер может предложить системный звук;
                доступность зависит от браузера и ОС.
              </p>
            </>
          )}
          <p className="field-hint">
            Если смотрите свой эфир на том же компьютере, выключите звук в окне зрителя: при захвате
            системного звука воспроизведение может снова попасть в эфир.
          </p>
        </details>
      </fieldset>
    </section>
  );
}
