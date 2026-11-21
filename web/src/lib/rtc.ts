import type { StreamSettings, StreamStats } from '../types';
import { AUDIO_BITRATE, GAME_AUDIO_CONSTRAINTS, withGameAudio } from './audio';

export async function offer(pc: RTCPeerConnection): Promise<RTCSessionDescriptionInit> {
  const done = new Promise<void>((resolve, reject) => {
    const cleanup = () => {
      clearTimeout(timer);
      pc.removeEventListener('icegatheringstatechange', check);
      pc.removeEventListener('connectionstatechange', closed);
    };

    const check = () => {
      if (pc.iceGatheringState === 'complete') {
        cleanup();
        resolve();
      }
    };

    const closed = () => {
      if (pc.connectionState === 'closed') {
        cleanup();
        reject(new Error('Подключение остановлено.'));
      }
    };

    const timer = setTimeout(() => {
      cleanup();
      reject(new Error('Сеть не ответила вовремя. Проверьте доступность STUN/TURN.'));
    }, 12000);

    pc.addEventListener('icegatheringstatechange', check);
    pc.addEventListener('connectionstatechange', closed);
  });

  void done.catch(() => {});
  await pc.setLocalDescription(withGameAudio(await pc.createOffer()));
  await done;

  return pc.localDescription!.toJSON();
}

export async function capture(settings: StreamSettings) {
  if (!window.isSecureContext || !navigator.mediaDevices?.getDisplayMedia)
    throw new Error('Для захвата экрана откройте студию через localhost на компьютере ведущего.');

  const windowAudio = settings.audioSource === 'window';
  const options = {
    // Keep the bitrate budget focused on 60 complete frames per second.
    video: { frameRate: { ideal: 60, max: 60 }, displaySurface: 'window' },
    // Let Chrome start the audio source with its own defaults. Apply the
    // game-audio preferences to the track only after capture succeeds.
    audio: settings.includeAudio,
    systemAudio: windowAudio ? 'exclude' : 'include',
    windowAudio: windowAudio ? 'window' : 'system',
    ...(windowAudio ? { monitorTypeSurfaces: 'exclude' } : {}),
    selfBrowserSurface: 'exclude',
  } as DisplayMediaStreamOptions;
  const stream = await navigator.mediaDevices.getDisplayMedia(options);

  // Allow stronger compression for game motion. The explicit sender preference
  // below decides whether resolution or frame rate may be reduced.
  for (const track of stream.getVideoTracks()) track.contentHint = 'motion';

  for (const track of stream.getAudioTracks()) {
    track.contentHint = 'music';
    await track.applyConstraints(GAME_AUDIO_CONSTRAINTS).catch(() => {});
  }

  return stream;
}

export async function tune(pc: RTCPeerConnection, settings: StreamSettings, videoBitrate: number) {
  for (const sender of pc.getSenders()) {
    const p = sender.getParameters();

    if (!p.encodings?.length) continue;

    if (sender.track?.kind === 'video')
      p.degradationPreference =
        settings.videoPriority === 'motion' ? 'maintain-framerate' : 'maintain-resolution';

    for (const e of p.encodings) {
      e.maxBitrate = sender.track?.kind === 'video' ? videoBitrate : AUDIO_BITRATE;

      if (sender.track?.kind === 'video') {
        e.scaleResolutionDownBy = 1;
      }
    }

    await sender.setParameters(p);
  }
}

export interface VideoStatsSample {
  bytes: number;
  timestamp: number;
  packetsLost?: number;
  packetsReceived?: number;
}

export async function stats(
  pc: RTCPeerConnection,
  outbound: boolean,
  last: Map<string, VideoStatsSample>,
): Promise<StreamStats> {
  const report = await pc.getStats();
  const result: StreamStats = {};

  for (const item of report.values()) {
    if (
      item.type === 'candidate-pair' &&
      item.state === 'succeeded' &&
      item.nominated &&
      item.currentRoundTripTime != null
    )
      result.rtt = Math.round(item.currentRoundTripTime * 1000);

    if (item.type !== (outbound ? 'outbound-rtp' : 'inbound-rtp') || item.kind !== 'video')
      continue;

    const bytes = outbound ? item.bytesSent : item.bytesReceived;
    const prev = last.get(item.id);

    if (prev && item.timestamp > prev.timestamp)
      result.bitrate = Math.max(
        0,
        ((bytes - prev.bytes) * 8) / (item.timestamp - prev.timestamp) / 1000,
      );

    if (!outbound) {
      if (
        prev &&
        Number.isFinite(item.packetsLost) &&
        Number.isFinite(item.packetsReceived) &&
        prev.packetsLost != null &&
        prev.packetsReceived != null
      ) {
        const lost = Math.max(0, item.packetsLost - prev.packetsLost);
        const received = Math.max(0, item.packetsReceived - prev.packetsReceived);

        result.lossPercent = (lost * 100) / Math.max(1, lost + received);
      }

      result.freezeCount = item.freezeCount;
    }

    last.set(item.id, {
      bytes,
      timestamp: item.timestamp,
      packetsLost: outbound ? undefined : item.packetsLost,
      packetsReceived: outbound ? undefined : item.packetsReceived,
    });
    result.fps = item.framesPerSecond;
    result.width = item.frameWidth;
    result.height = item.frameHeight;
    result.codec = report.get(item.codecId)?.mimeType?.replace('video/', '');
  }

  return result;
}
