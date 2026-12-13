package media

import (
	"io"
	"testing"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

type testViewerWriter struct {
	err           error
	packets       int
	lastTimestamp uint32
}

func (w *testViewerWriter) WriteRTP(header *rtp.Header, payload []byte) (int, error) {
	w.packets++
	if header != nil {
		w.lastTimestamp = header.Timestamp
	}
	return len(payload), w.err
}

func (w *testViewerWriter) Write(payload []byte) (int, error) {
	return len(payload), w.err
}

type testViewerContext struct {
	id     string
	codec  webrtc.RTPCodecParameters
	writer webrtc.TrackLocalWriter
}

func (c testViewerContext) CodecParameters() []webrtc.RTPCodecParameters {
	return []webrtc.RTPCodecParameters{c.codec}
}
func (c testViewerContext) HeaderExtensions() []webrtc.RTPHeaderExtensionParameter { return nil }
func (c testViewerContext) SSRC() webrtc.SSRC                                      { return 1 }
func (c testViewerContext) SSRCRetransmission() webrtc.SSRC                        { return 0 }
func (c testViewerContext) SSRCForwardErrorCorrection() webrtc.SSRC                { return 0 }
func (c testViewerContext) WriteStream() webrtc.TrackLocalWriter                   { return c.writer }
func (c testViewerContext) ID() string                                             { return c.id }
func (c testViewerContext) RTCPReader() interceptor.RTCPReader                     { return nil }

func TestNativePublisherKeepsStreamingWhenViewerWriterCloses(t *testing.T) {
	videoCodec := webrtc.RTPCodecParameters{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, PayloadType: 96}
	video, err := webrtc.NewTrackLocalStaticRTP(videoCodec.RTPCodecCapability, "video", "live")
	if err != nil {
		t.Fatal(err)
	}
	closed := &testViewerWriter{err: io.ErrClosedPipe}
	healthy := &testViewerWriter{}
	for _, viewer := range []testViewerContext{{id: "closed", codec: videoCodec, writer: closed}, {id: "healthy", codec: videoCodec, writer: healthy}} {
		if _, err := video.Bind(viewer); err != nil {
			t.Fatal(err)
		}
	}
	publisher := &NativePublisher{video: video, codec: webrtc.MimeTypeVP8}
	if err := publisher.WriteVideo([]byte{1, 2, 3}, time.Now()); err != nil {
		t.Fatalf("closed viewer stopped video: %v", err)
	}
	if healthy.packets == 0 {
		t.Fatal("healthy viewer received no video")
	}

	audioCodec := webrtc.RTPCodecParameters{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, PayloadType: 111}
	audio, err := webrtc.NewTrackLocalStaticRTP(audioCodec.RTPCodecCapability, "audio", "live")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := audio.Bind(testViewerContext{id: "closed", codec: audioCodec, writer: closed}); err != nil {
		t.Fatal(err)
	}
	publisher.audio = audio
	if err := publisher.WriteAudio([]byte{1, 2, 3}); err != nil {
		t.Fatalf("closed viewer stopped audio: %v", err)
	}
}

func TestNativeAudioReanchorsAfterSilenceGap(t *testing.T) {
	audioCodec := webrtc.RTPCodecParameters{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, PayloadType: 111}
	audio, err := webrtc.NewTrackLocalStaticRTP(audioCodec.RTPCodecCapability, "audio", "live")
	if err != nil {
		t.Fatal(err)
	}
	sink := &testViewerWriter{}
	if _, err := audio.Bind(testViewerContext{id: "viewer", codec: audioCodec, writer: sink}); err != nil {
		t.Fatal(err)
	}
	publisher := &NativePublisher{audio: audio}
	base := time.Unix(1000, 0)
	_ = publisher.WriteAudioAt([]byte{1}, base)
	if sink.lastTimestamp != 0 {
		t.Fatalf("first audio timestamp = %d, want 0", sink.lastTimestamp)
	}
	_ = publisher.WriteAudioAt([]byte{1}, base.Add(20*time.Millisecond))
	if sink.lastTimestamp != 960 {
		t.Fatalf("second audio timestamp = %d, want 960", sink.lastTimestamp)
	}
	// Simulate 2 seconds of WASAPI loopback silence followed by new audio.
	_ = publisher.WriteAudioAt([]byte{1}, base.Add(2*time.Second))
	if sink.lastTimestamp != 96000 {
		t.Fatalf("post-silence audio timestamp = %d, want 96000", sink.lastTimestamp)
	}
}
