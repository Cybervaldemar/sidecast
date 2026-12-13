export interface NativeSource {
  id: string;
  name: string;
  width: number;
  height: number;
  icon?: string;
}

export interface NativeStatus {
  sessionId: string;
  fps: number;
  width: number;
  height: number;
  bitrate: number;
  targetBitrate: number;
  audio: boolean;
  audioSource?: string;
  codec: string;
  rateControl: string;
  error: string;
}

interface NativeCapture {
  Sources(): Promise<NativeSource[]>;
  Start(
    nick: string,
    token: string,
    sourceId: string,
    audio: boolean,
    audioSource: 'window' | 'system',
    codec: 'h265' | 'h264',
    bitrate: number,
  ): Promise<string>;
  Stop(): Promise<void>;
  Status(): Promise<NativeStatus>;
}

declare global {
  interface Window {
    go?: { main?: { CaptureController?: NativeCapture } };
  }
}

export function nativeCapture(): NativeCapture | null {
  return window.go?.main?.CaptureController ?? null;
}
