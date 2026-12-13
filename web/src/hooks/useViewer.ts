import { useEffect, useState } from 'react';
import { api, channelPath, errorMessage } from '../lib/api';
import { offer } from '../lib/rtc';
import type { LatencyMode, Negotiation, ServerConfig } from '../types';

export interface ViewerOptions {
  preview?: boolean;
  secret?: string;
  latencyMode?: LatencyMode;
}

function applyJitterTarget(pc: RTCPeerConnection | null, mode: LatencyMode) {
  if (!pc) return;

  const targetMs = mode === 'lan' ? 20 : 250;

  for (const receiver of pc.getReceivers()) {
    try {
      if ('jitterBufferTarget' in receiver)
        (receiver as RTCRtpReceiver & { jitterBufferTarget: number }).jitterBufferTarget = targetMs;
    } catch {
      /* Optional browser hint. */
    }
  }
}

export function useViewer(
  nickname: string,
  session: string,
  live: boolean,
  config: ServerConfig | null,
  options?: ViewerOptions,
) {
  const [stream, setStream] = useState<MediaStream | null>(null);
  const [pc, setPC] = useState<RTCPeerConnection | null>(null);
  const [error, setError] = useState('');
  const [connected, setConnected] = useState(false);
  const configured = config !== null;
  const iceServers = JSON.stringify(config?.iceServers ?? []);
  const preview = !!options?.preview;
  const secret = options?.secret;
  const latencyMode: LatencyMode = options?.latencyMode ?? 'buffer';

  useEffect(() => {
    applyJitterTarget(pc, latencyMode);
  }, [pc, latencyMode]);

  useEffect(() => {
    setStream(null);
    setPC(null);
    setConnected(false);
    setError('');

    if (!live || !configured || !session) return;

    let active = true;
    let peer: RTCPeerConnection | null = null;
    let subscription: Negotiation | null = null;
    let timer: ReturnType<typeof setTimeout>;

    const unsubscribe = (value: Negotiation | null) => {
      if (value?.viewerId)
        void api(`${channelPath(nickname)}/subscribe/${value.sessionId}/${value.viewerId}`, {
          method: 'DELETE',
          keepalive: true,
        }).catch(() => {});
    };

    const release = () => {
      peer?.close();
      peer = null;
      unsubscribe(subscription);
      subscription = null;
    };

    async function connect() {
      if (!active) return;

      clearTimeout(timer);
      release();

      const current = new RTCPeerConnection({
        iceServers: JSON.parse(iceServers) as RTCIceServer[],
      });

      peer = current;

      const media = new MediaStream();
      const pendingCandidates: RTCIceCandidateInit[] = [];

      const sendCandidate = (candidate: RTCIceCandidateInit) => {
        if (!active || peer !== current) return;

        if (!subscription?.viewerId) {
          pendingCandidates.push(candidate);

          return;
        }

        void api(
          `${channelPath(nickname)}/subscribe/${subscription.sessionId}/${subscription.viewerId}/candidates`,
          {
            method: 'POST',
            body: JSON.stringify(candidate),
          },
        ).catch(() => {});
      };

      setPC(current);
      setConnected(false);
      current.addTransceiver('video', { direction: 'recvonly' });
      current.addTransceiver('audio', { direction: 'recvonly' });
      current.ontrack = (event) => {
        media.addTrack(event.track);

        try {
          if ('jitterBufferTarget' in event.receiver)
            (event.receiver as RTCRtpReceiver & { jitterBufferTarget: number }).jitterBufferTarget =
              latencyMode === 'lan' ? 20 : 250;
        } catch {
          /* Optional browser hint. */
        }

        if (active) setStream(media);
      };
      current.onconnectionstatechange = () => {
        if (!active || current !== peer) return;

        if (current.connectionState === 'connected') {
          clearTimeout(timer);
          setConnected(true);
          setError('');
        }

        if (current.connectionState === 'failed' || current.connectionState === 'disconnected') {
          setConnected(false);
          setError('Восстанавливаем соединение…');
          clearTimeout(timer);
          timer = setTimeout(() => {
            if (peer === current && current.connectionState !== 'connected') void connect();
          }, 3000);
        }
      };

      try {
        const description = await offer(current, sendCandidate);

        if (!active) return;

        const result = await api<Negotiation>(
          `${channelPath(nickname)}/subscribe`,
          {
            method: 'POST',
            body: JSON.stringify(preview ? { description, preview: true } : { description }),
          },
          preview ? secret : undefined,
        );

        if (!active || peer !== current) {
          unsubscribe(result);

          return;
        }

        subscription = result;
        await current.setRemoteDescription(result.description);

        for (const candidate of pendingCandidates.splice(0)) sendCandidate(candidate);

        if (active) setError('');
      } catch (e) {
        if (!active || peer !== current) return;

        setError(errorMessage(e));
        release();
        clearTimeout(timer);
        timer = setTimeout(connect, 4000);
      }
    }

    const pagehide = () => release();

    window.addEventListener('pagehide', pagehide);
    void connect();

    return () => {
      active = false;
      clearTimeout(timer);
      release();
      window.removeEventListener('pagehide', pagehide);
    };
  }, [nickname, session, live, configured, iceServers, preview, secret]);

  return { stream, pc, error, connected };
}
