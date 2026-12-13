import { useEffect, useState } from 'react';
import { channelPath, getStatus } from '../lib/api';
import type { ChannelStatus } from '../types';

export function useChannelStatus(nickname: string) {
  const [status, setStatus] = useState<ChannelStatus | null>(null);
  const [reachable, setReachable] = useState(true);

  useEffect(() => {
    setStatus(null);

    if (!nickname) return;

    const controller = new AbortController();
    let timer: ReturnType<typeof setTimeout>;
    let source: EventSource | null = null;

    if (typeof EventSource !== 'undefined') {
      source = new EventSource(`/api${channelPath(nickname)}/events`);
      source.addEventListener('status', (event) => {
        if (controller.signal.aborted) return;

        try {
          const next = JSON.parse((event as MessageEvent<string>).data) as ChannelStatus;
          setStatus(next);
          setReachable(true);
        } catch {
          // Ignore malformed event payloads.
        }
      });
    }

    async function poll() {
      try {
        const next = await getStatus(nickname, controller.signal);

        if (!controller.signal.aborted) {
          setStatus(next);
          setReachable(true);
        }
      } catch {
        if (!controller.signal.aborted) setReachable(false);
      } finally {
        if (!controller.signal.aborted) timer = setTimeout(poll, source ? 3500 : 2000);
      }
    }

    void poll();

    return () => {
      controller.abort();
      clearTimeout(timer);
      source?.close();
    };
  }, [nickname]);

  return { status, reachable };
}
