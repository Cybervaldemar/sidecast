import { Brand } from '../components/Brand';
import { VideoStage } from '../components/VideoStage';
import { useChannelStatus } from '../hooks/useChannelStatus';
import { useViewer } from '../hooks/useViewer';
import { usePeerStats } from '../hooks/usePeerStats';
import type { ServerConfig } from '../types';

export function Watch({ nickname, config }: { nickname: string; config: ServerConfig | null }) {
  const { status, reachable } = useChannelStatus(nickname);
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
  );
  const stats = usePeerStats(viewer.pc, false);

  return (
    <div className="watch-page">
      <header className="watch-header">
        <Brand />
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
