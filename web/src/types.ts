export interface Identity {
  nickname: string;
  token: string;
}

export interface ServerConfig {
  publicUrl: string;
  localUrl: string;
  iceServers: RTCIceServer[];
  maxViewers: number;
  maxVideoBitrate: number;
  experimentalHEVC: boolean;
  addresses: string[];
}

export interface ChannelStatus {
  nickname: string;
  exists: boolean;
  live: boolean;
  viewers: number;
  sessionId: string;
  codec?: string;
}

export type LatencyMode = 'lan' | 'buffer';

export interface StreamSettings {
  videoCodec: 'h265' | 'h264';
  videoBitrate: 10 | 15 | 20 | 25 | 30;
  videoPriority: 'resolution' | 'motion';
  audioSource: 'window' | 'system';
  sourceId: string;
  includeAudio: boolean;
}

export interface Negotiation {
  description: RTCSessionDescriptionInit;
  sessionId: string;
  viewerId?: string;
}

export interface StreamStats {
  fps?: number;
  bitrate?: number;
  lossPercent?: number;
  freezeCount?: number;
  width?: number;
  height?: number;
  rtt?: number;
  codec?: string;
}
