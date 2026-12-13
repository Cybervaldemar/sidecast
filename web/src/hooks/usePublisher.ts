import { useCallback, useEffect, useRef, useState } from 'react';
import { api, channelPath, errorMessage } from '../lib/api';
import { capture, offer, tune } from '../lib/rtc';
import { nativeCapture, type NativeStatus } from '../lib/native';
import { useViewer } from './useViewer';
import type { Identity, Negotiation, ServerConfig, StreamSettings } from '../types';

interface Active {
  pc: RTCPeerConnection;
  stream: MediaStream;
  session?: string;
  identity: Identity;
  eventsAbort?: AbortController;
  targetTimer?: number;
  targetBusy?: boolean;
  videoBitrate?: number;
}

interface NativeActive {
  session: string;
  timer: number;
}

export function usePublisher(identity: Identity | null, config: ServerConfig | null) {
  const active = useRef<Active | null>(null);
  const generation = useRef(0);
  const locked = useRef(false);
  const nativeActive = useRef<NativeActive | null>(null);

  const [stream, setStream] = useState<MediaStream | null>(null);
  const [pc, setPC] = useState<RTCPeerConnection | null>(null);
  const [phase, setPhase] = useState<'idle' | 'starting' | 'live'>('idle');
  const [error, setError] = useState('');
  const [nativeSession, setNativeSession] = useState('');
  const [nativeStatus, setNativeStatus] = useState<NativeStatus | null>(null);
  const [previewEnabled, setPreviewEnabled] = useState(true);
  const [windowVisible, setWindowVisible] = useState(
    () => typeof document === 'undefined' || document.visibilityState !== 'hidden',
  );

  useEffect(() => {
    const onVisibility = () => setWindowVisible(document.visibilityState !== 'hidden');

    document.addEventListener('visibilitychange', onVisibility);

    return () => document.removeEventListener('visibilitychange', onVisibility);
  }, []);

  const native = !!nativeCapture();
  const nativePreviewLive = native && !!nativeSession && previewEnabled && windowVisible;
  const viewer = useViewer(identity?.nickname ?? '', nativeSession, nativePreviewLive, config, {
    preview: true,
    secret: identity?.token,
    latencyMode: 'lan',
  });

  const stop = useCallback(() => {
    generation.current++;

    const current = active.current;

    active.current = null;
    const currentNative = nativeActive.current;
    nativeActive.current = null;
    if (currentNative) {
      window.clearInterval(currentNative.timer);
      void nativeCapture()
        ?.Stop()
        .catch(() => {});
    }

    if (current) {
      current.eventsAbort?.abort();
      window.clearInterval(current.targetTimer);
      current.pc.close();
      current.stream.getTracks().forEach((track) => track.stop());

      if (current.session)
        void api(
          `${channelPath(current.identity.nickname)}/publish/${current.session}`,
          { method: 'DELETE', keepalive: true },
          current.identity.token,
        ).catch(() => {});
    }

    setPC(null);
    setStream(null);
    setNativeSession('');
    setNativeStatus(null);
    setPhase('idle');
  }, []);

  useEffect(() => {
    const cleanup = () => stop();

    window.addEventListener('pagehide', cleanup);

    return () => {
      window.removeEventListener('pagehide', cleanup);
      stop();
    };
  }, [stop]);

  const start = async (settings: StreamSettings) => {
    if (!identity || !config || locked.current || active.current || nativeActive.current) return;

    locked.current = true;

    const revision = ++generation.current;

    setError('');
    setPhase('starting');

    let current: Active | null = null;

    try {
      const desktopCapture = nativeCapture();
      if (desktopCapture) {
        if (!settings.sourceId) throw new Error('Выберите монитор или окно для трансляции.');
        const audioMode = settings.sourceId.startsWith('window:') ? settings.audioSource : 'system';
        const session = await desktopCapture.Start(
          identity.nickname,
          identity.token,
          settings.sourceId,
          settings.includeAudio,
          audioMode,
          config.experimentalHEVC ? settings.videoCodec : 'h264',
          settings.videoBitrate * 1_000_000,
        );
        if (revision !== generation.current) {
          await desktopCapture.Stop();

          return;
        }
        const refresh = async () => {
          const status = await desktopCapture.Status();
          if (revision !== generation.current) return;
          if (status.sessionId !== session) {
            stop();
            setError(status.error || 'Нативный захват остановился. Запустите эфир снова.');
          } else setNativeStatus(status);
        };
        nativeActive.current = {
          session,
          timer: window.setInterval(() => void refresh().catch(() => {}), 1000),
        };
        setNativeSession(session);
        setPhase('live');
        void refresh().catch(() => {});

        return;
      }
      const media = await capture(settings);

      if (revision !== generation.current) {
        media.getTracks().forEach((track) => track.stop());

        return;
      }

      const peer = new RTCPeerConnection({ iceServers: config.iceServers });

      current = { pc: peer, stream: media, identity };
      active.current = current;
      setStream(media);
      setPC(peer);
      media.getVideoTracks()[0].addEventListener('ended', stop, { once: true });

      for (const track of media.getTracks()) peer.addTrack(track, media);

      peer.onconnectionstatechange = () => {
        if (active.current !== current) return;

        if (peer.connectionState === 'connected') setPhase('live');

        if (peer.connectionState === 'failed') {
          stop();
          setError('Соединение потеряно. Запустите эфир снова — ссылка сохранена.');
        }
      };

      const pendingCandidates: RTCIceCandidateInit[] = [];
      const sendCandidate = (candidate: RTCIceCandidateInit) => {
        if (active.current !== current) return;

        if (!current?.session) {
          pendingCandidates.push(candidate);

          return;
        }

        void api(
          `${channelPath(identity.nickname)}/publish/${current.session}/candidates`,
          { method: 'POST', body: JSON.stringify(candidate) },
          identity.token,
        ).catch(() => {});
      };

      const description = await offer(peer, sendCandidate);

      if (revision !== generation.current) return;

      const result = await api<Negotiation>(
        `${channelPath(identity.nickname)}/publish`,
        {
          method: 'POST',
          body: JSON.stringify({
            description,
            audio: media.getAudioTracks().length > 0,
            videoBitrate: settings.videoBitrate * 1_000_000,
          }),
        },
        identity.token,
      );

      current.session = result.sessionId;

      if (revision !== generation.current) {
        void api(
          `${channelPath(identity.nickname)}/publish/${result.sessionId}`,
          { method: 'DELETE' },
          identity.token,
        ).catch(() => {});

        return;
      }

      await peer.setRemoteDescription(result.description);
      for (const candidate of pendingCandidates.splice(0)) sendCandidate(candidate);

      const publishing = current;
      if (!publishing) return;
      publishing.videoBitrate = settings.videoBitrate * 1_000_000;
      await tune(peer, settings, publishing.videoBitrate);

      const applyBitrate = async (bitrate: number) => {
        if (active.current !== publishing || !Number.isFinite(bitrate) || bitrate < 500_000) return;

        const capped = Math.min(bitrate, settings.videoBitrate * 1_000_000);
        if (
          Math.abs(capped - (publishing.videoBitrate ?? 0)) <
          (publishing.videoBitrate ?? 0) * 0.1
        )
          return;

        await tune(peer, settings, capped);
        publishing.videoBitrate = capped;
      };

      const refreshTarget = async () => {
        if (active.current !== publishing || !publishing.session || publishing.targetBusy) return;
        publishing.targetBusy = true;

        try {
          const { bitrate } = await api<{ bitrate: number }>(
            `${channelPath(identity.nickname)}/publish/${publishing.session}/target`,
            { signal: AbortSignal.timeout(3000) },
            identity.token,
          );
          await applyBitrate(bitrate);
        } catch {
          // The sender's own WebRTC congestion control remains active.
        } finally {
          publishing.targetBusy = false;
        }
      };

      const watchTargetStream = async () => {
        if (!publishing.session) return;
        const eventsAbort = new AbortController();
        publishing.eventsAbort = eventsAbort;

        try {
          const response = await fetch(
            `/api${channelPath(identity.nickname)}/publish/${publishing.session}/events`,
            {
              headers: { Authorization: `Bearer ${identity.token}` },
              signal: eventsAbort.signal,
            },
          );
          if (!response.ok || !response.body) throw new Error('sse_unavailable');

          const reader = response.body.getReader();
          const decoder = new TextDecoder();
          let buffer = '';

          while (active.current === publishing && !eventsAbort.signal.aborted) {
            const { value, done } = await reader.read();
            if (done) break;
            buffer += decoder.decode(value, { stream: true });
            const lines = buffer.split('\n');
            buffer = lines.pop() ?? '';
            for (const line of lines) {
              if (!line.startsWith('data: ')) continue;
              const payload = JSON.parse(line.slice(6)) as { bitrate?: number };
              if (typeof payload.bitrate === 'number') await applyBitrate(payload.bitrate);
            }
          }
        } catch {
          if (active.current === publishing && !eventsAbort.signal.aborted) {
            publishing.targetTimer = window.setInterval(() => void refreshTarget(), 4000);
          }
        }
      };

      void watchTargetStream();
      void refreshTarget();
    } catch (e) {
      if (revision === generation.current) {
        stop();
        setError(errorMessage(e));
      }
    } finally {
      locked.current = false;
    }
  };

  return {
    start,
    stop,
    stream: previewEnabled ? (native ? viewer.stream : stream) : null,
    pc: native ? viewer.pc : pc,
    phase,
    error,
    native,
    nativeStatus,
    previewEnabled,
    previewPausedByWindow: native && !!nativeSession && previewEnabled && !windowVisible,
    togglePreview: () => setPreviewEnabled((current) => !current),
    hasAudio: native ? !!nativeStatus?.audio : !!stream?.getAudioTracks().length,
  };
}
