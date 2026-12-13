import { useState } from 'react';
import { Brand } from '../components/Brand';
import { VideoStage } from '../components/VideoStage';
import { useChannelStatus } from '../hooks/useChannelStatus';
import { useViewer } from '../hooks/useViewer';
import { usePeerStats } from '../hooks/usePeerStats';
import type { LatencyMode, ServerConfig } from '../types';

function defaultLatencyMode(): LatencyMode {
  const host = window.location.hostname.replace(/^\[|\]$/g, '').toLowerCase();
  if (
    host === 'localhost' ||
    host === '::1' ||
    host.endsWith('.local') ||
    host.endsWith('.lan') ||
    /^127\./.test(host) ||
    /^10\./.test(host) ||
    /^192\.168\./.test(host) ||
    /^172\.(1[6-9]|2\d|3[01])\./.test(host) ||
    host.startsWith('fd') ||
    host.startsWith('fc')
  )
    return 'lan';

  return 'buffer';
}

export function Watch({ nickname, config }: { nickname: string; config: ServerConfig | null }) {
  const { status, reachable } = useChannelStatus(nickname);
  const [latencyMode, setLatencyMode] = useState<LatencyMode>(defaultLatencyMode);
  const hevcUnsupported =
    status?.codec?.toLowerCase() === 'video/h265' &&
    (typeof RTCRtpReceiver === 'undefined' ||
      !RTCRtpReceiver.getCapabilities('video')?.codecs.some(
        (codec) => codec.mimeType.toLowerCase() === 'video/h265',
      ));
  const viewer = useViewer(
    nickname,
    status?.sessionId ?? '',
    !!status?.live && !hevcUnsupported,
    config,
    { latencyMode },
  );
  const stats = usePeerStats(viewer.pc, false);

  return (
    <div className="watch-page">
      <header className="watch-header">
        <Brand />
        <button
          type="button"
          className={`watch-latency-toggle ${latencyMode === 'lan' ? 'lan' : ''}`}
          aria-pressed={latencyMode === 'lan'}
          onClick={() => setLatencyMode((current) => (current === 'lan' ? 'buffer' : 'lan'))}
          title={
            latencyMode === 'lan'
              ? 'Минимальная задержка (~20 мс) для локальной сети. Нажмите для сглаживающего буфера 250 мс.'
              : 'Сглаживающий буфер (250 мс) для стабильного воспроизведения через интернет. Нажмите для режима LAN.'
          }
        >
          {latencyMode === 'lan' ? 'LAN · 20 мс' : 'Буфер · 250 мс'}
        </button>
      </header>
      <main className="watch-content">
        <section className="watch-player" aria-label={`Трансляция ${nickname}`}>
          <VideoStage
            stream={viewer.stream}
            waiting={!status?.live}
            connectionError={
              hevcUnsupported
                ? 'Этот браузер не предлагает H.265 для WebRTC. Откройте эфир в Chrome или Edge 136+ на устройстве с поддержкой HEVC.'
                : viewer.error
            }
            title={
              !reachable
                ? 'Восстанавливаем связь с сервером'
                : hevcUnsupported
                  ? 'Для этого эфира нужен H.265'
                  : status?.live
                    ? 'Подключаемся к эфиру'
                    : `${nickname} сейчас не в эфире`
            }
            subtitle={
              !reachable
                ? 'Оставьте страницу открытой — попробуем снова.'
                : hevcUnsupported
                  ? 'Попросите ведущего выбрать H.264 в студии для просмотра в этом браузере.'
                  : status?.live
                    ? 'Подготавливаем видео и звук…'
                    : 'Трансляция появится здесь, как только начнётся.'
            }
          />
        </section>
        <div className="watch-channel">
          <h1 title={nickname}>{nickname}</h1>
          {viewer.connected && (
            <div className="watch-details">
              {!!stats.height && <span>{stats.height}p</span>}
              {!!stats.fps && <span>{Math.round(stats.fps)} FPS</span>}
              {stats.bitrate != null && <span>{stats.bitrate.toFixed(1)} Мбит/с</span>}
              {stats.lossPercent != null && <span>Потери {stats.lossPercent.toFixed(1)}%</span>}
              {!!stats.freezeCount && <span>Паузы {stats.freezeCount}</span>}
            </div>
          )}
        </div>
      </main>
    </div>
  );
}
