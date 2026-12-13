//go:build windows && wails

package main

import (
	"context"
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	d3d11 "github.com/deploymenttheory/go-bindings-win32/bindings/win32/graphics/direct3d11"
	dxgicommon "github.com/deploymenttheory/go-bindings-win32/bindings/win32/graphics/dxgi/common"
	variant "github.com/deploymenttheory/go-bindings-win32/bindings/win32/system/variant"
	"github.com/go-mswin/screencapture"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"
	"sidecast/internal/channels"
	"sidecast/internal/media"
)

// Opt-in smoke test: no captured pixels or samples are written to disk or sent
// over the network. It exercises the actual Windows capture/audio devices.
func TestNativeDevicesLive(t *testing.T) {
	if os.Getenv("SIDECAST_NATIVE_LIVE") != "1" {
		t.Skip("set SIDECAST_NATIVE_LIVE=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	displays, err := screencapture.Displays(ctx)
	if err != nil || len(displays) == 0 {
		t.Fatalf("displays: %v (%d)", err, len(displays))
	}
	stream, err := screencapture.CaptureDisplay(ctx, displays[0], screencapture.Options{Width: 640, Height: 360, FPS: 30})
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	defer stream.Close()
	frame, err := stream.WaitFrame(ctx)
	if err != nil || !frame.Valid() {
		t.Fatalf("frame: %v", err)
	}
	ready := make(chan error, 1)
	audioCtx, stopAudio := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runLoopback(audioCtx, ready, func([]byte) error { return nil }) }()
	if err := <-ready; err != nil {
		stopAudio()
		<-done
		t.Fatalf("audio: %v", err)
	}
	stopAudio()
	if err := <-done; err != nil {
		t.Fatalf("audio shutdown: %v", err)
	}
}

func TestNativeWindowIconsLive(t *testing.T) {
	if os.Getenv("SIDECAST_NATIVE_LIVE") != "1" {
		t.Skip("set SIDECAST_NATIVE_LIVE=1")
	}
	controller := newCaptureController(nil, nil)
	sources, err := controller.Sources()
	if err != nil {
		t.Fatal(err)
	}
	var windows, icons int
	for _, source := range sources {
		if !strings.HasPrefix(source.ID, "window:") {
			continue
		}
		windows++
		if strings.HasPrefix(source.Icon, "data:image/png;base64,") {
			icons++
		}
	}
	if windows == 0 {
		t.Skip("no capturable windows")
	}
	if icons == 0 {
		t.Fatal("no application icons could be loaded")
	}
	t.Logf("icons loaded for %d of %d windows", icons, windows)
}

func TestNativeWindowStreamLive(t *testing.T) {
	if os.Getenv("SIDECAST_NATIVE_LIVE") != "1" {
		t.Skip("set SIDECAST_NATIVE_LIVE=1")
	}
	store, err := channels.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	token, err := store.Claim("native-smoke", "")
	if err != nil {
		t.Fatal(err)
	}
	hub := media.New(webrtc.NewAPI(), webrtc.Configuration{}, 2)
	defer hub.Close()
	controller := newCaptureController(store, hub)
	defer controller.Stop()
	sources, err := controller.Sources()
	if err != nil {
		t.Fatal(err)
	}
	var source string
	for _, candidate := range sources {
		if strings.HasPrefix(candidate.ID, "window:") && strings.HasPrefix(candidate.Name, "Sidecast ·") {
			source = candidate.ID
			break
		}
	}
	if source == "" {
		t.Skip("Sidecast test window not open")
	}
	session, err := controller.Start("native-smoke", token, source, false, "window", "h265", media.DefaultVideoBitrate)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(12 * time.Second)
	for time.Now().Before(deadline) {
		status := controller.Status()
		if status.Error != "" {
			t.Fatal(status.Error)
		}
		if status.SessionID == session && status.FPS > 0 {
			time.Sleep(3 * time.Second)
			status = controller.Status()
			t.Logf("native window %dx%d, %s: %.1f encoded FPS, %.1f Mbit/s", status.Width, status.Height, status.Codec, status.FPS, float64(status.Bitrate)/1_000_000)
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("native window stream did not encode a frame")
}

func TestHardwareH264ProbeLive(t *testing.T) {
	if os.Getenv("SIDECAST_NATIVE_LIVE") != "1" {
		t.Skip("set SIDECAST_NATIVE_LIVE=1")
	}
	count, err := countHardwareH264()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("Windows reports %d hardware H.264 encoders", count)
}

func TestHardwareH264OpenLive(t *testing.T) {
	if os.Getenv("SIDECAST_NATIVE_LIVE") != "1" {
		t.Skip("set SIDECAST_NATIVE_LIVE=1")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	encoder, err := openHardwareH264(2560, 1440, 60, media.MaxVideoBitrate)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("1440p60 H.264 rate control: %s", encoder.rateControl)
	if encoder.codecAPI != nil {
		var quality variant.VARIANT
		if err := encoder.codecAPI.GetValue(&codecQualityVsSpeed, &quality); err != nil {
			t.Logf("H.264 quality/speed setting unavailable: %v", err)
		} else if selected, ok := codecUint32Value(&quality); ok {
			t.Logf("H.264 quality/speed selected: %d/100", selected)
		}
	}
	encoder.Close()
}

func TestHardwareH264EncodeLive(t *testing.T) {
	if os.Getenv("SIDECAST_NATIVE_LIVE") != "1" {
		t.Skip("set SIDECAST_NATIVE_LIVE=1")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	encoder, err := openHardwareH264(640, 360, 60, 4_000_000)
	if err != nil {
		t.Fatal(err)
	}
	defer encoder.Close()
	if err := encoder.SetBitrate(2_000_000); err != nil {
		t.Logf("driver does not expose dynamic H.264 bitrate: %v", err)
	}
	if err := encoder.ForceKeyframe(); err != nil {
		t.Logf("driver does not expose H.264 keyframe request: %v", err)
	}
	nv12 := make([]byte, 640*360*3/2)
	for i := range nv12[:640*360] {
		nv12[i] = 80
	}
	for i := range nv12[640*360:] {
		nv12[640*360+i] = 128
	}
	deadline := time.Now().Add(3 * time.Second)
	var outputs int
	var forced bool
	for time.Now().Before(deadline) {
		if outputs >= 30 && !forced {
			if err := encoder.ForceKeyframe(); err == nil {
				forced = true
			}
		}
		frames, err := encoder.Poll(nv12, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		for _, frame := range frames {
			outputs++
			if outputs == 1 {
				t.Logf("first H.264 output: %d bytes, prefix %x", len(frame.Data), frame.Data[:min(16, len(frame.Data))])
			}
			if forced && outputs == 32 {
				t.Logf("H.264 after keyframe request: prefix %x", frame.Data[:min(40, len(frame.Data))])
			}
		}
		time.Sleep(time.Second / 60)
	}
	if outputs == 0 {
		t.Fatal("hardware encoder produced no H.264 frames")
	}
	t.Logf("hardware encoder produced %d frames", outputs)
}

// Opt-in stress probe for the 1440p60 configuration used by the native studio.
func TestHardwareH264Encode1440p60Live(t *testing.T) {
	if os.Getenv("SIDECAST_NATIVE_LIVE") != "1" {
		t.Skip("set SIDECAST_NATIVE_LIVE=1")
	}
	duration := 3 * time.Second
	if raw := os.Getenv("SIDECAST_NATIVE_SOAK_SECONDS"); raw != "" {
		seconds, err := strconv.Atoi(raw)
		if err != nil || seconds < 3 || seconds > 180 {
			t.Fatal("SIDECAST_NATIVE_SOAK_SECONDS must be between 3 and 180")
		}
		duration = time.Duration(seconds) * time.Second
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	const width, height = 2560, 1440
	encoder, err := openHardwareH264(width, height, 60, media.MaxVideoBitrate)
	if err != nil {
		t.Fatal(err)
	}
	defer encoder.Close()
	patterns := [2][]byte{make([]byte, width*height*3/2), make([]byte, width*height*3/2)}
	for phase, frame := range patterns {
		seed := uint32(phase + 1)
		for i := 0; i < width*height; i++ {
			seed ^= seed << 13
			seed ^= seed >> 17
			seed ^= seed << 5
			frame[i] = byte(seed >> 24)
		}
		for i := width * height; i < len(frame); i++ {
			frame[i] = 128
		}
	}
	start := time.Now()
	ticker := time.NewTicker(time.Second / 60)
	defer ticker.Stop()
	var outputs, bytes int
	intervalStart := start
	var intervalOutputs, intervalBytes int
	for input := 0; time.Since(start) < duration; input++ {
		<-ticker.C
		frames, err := encoder.Poll(patterns[input%2], time.Now())
		if err != nil {
			t.Fatal(err)
		}
		for _, frame := range frames {
			outputs++
			bytes += len(frame.Data)
			intervalOutputs++
			intervalBytes += len(frame.Data)
		}
		if elapsed := time.Since(intervalStart).Seconds(); elapsed >= 30 {
			t.Logf("1440p60 after %s: %.1f FPS, %.1f Mbit/s encoded", time.Since(start).Round(time.Second), float64(intervalOutputs)/elapsed, float64(intervalBytes*8)/elapsed/1_000_000)
			intervalStart = time.Now()
			intervalOutputs, intervalBytes = 0, 0
		}
	}
	if outputs == 0 {
		t.Fatal("1440p60 hardware encoder produced no frames")
	}
	elapsed := time.Since(start).Seconds()
	t.Logf("1440p60 %s: %d frames in %.1f s, %.1f FPS, %.1f Mbit/s encoded", encoder.rateControl, outputs, elapsed, float64(outputs)/elapsed, float64(bytes*8)/elapsed/1_000_000)
}

func TestHardwareH265Encode1440p60Live(t *testing.T) {
	if os.Getenv("SIDECAST_HEVC_LIVE") != "1" {
		t.Skip("set SIDECAST_HEVC_LIVE=1")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	const width, height = 2560, 1440
	encoder, err := openHardwareH265(width, height, 60, media.MaxVideoBitrate)
	if err != nil {
		t.Fatal(err)
	}
	defer encoder.Close()
	patterns := [2][]byte{make([]byte, width*height*3/2), make([]byte, width*height*3/2)}
	for phase, frame := range patterns {
		seed := uint32(phase + 1)
		for i := 0; i < width*height; i++ {
			seed ^= seed << 13
			seed ^= seed >> 17
			seed ^= seed << 5
			frame[i] = byte(seed >> 24)
		}
		for i := width * height; i < len(frame); i++ {
			frame[i] = 128
		}
	}
	start := time.Now()
	ticker := time.NewTicker(time.Second / 60)
	defer ticker.Stop()
	var outputs, bytes int
	var payloader codecs.H265Payloader
	for input := 0; time.Since(start) < 3*time.Second; input++ {
		<-ticker.C
		frames, err := encoder.Poll(patterns[input%2], time.Now())
		if err != nil {
			t.Fatal(err)
		}
		for _, frame := range frames {
			outputs++
			bytes += len(frame.Data)
			if outputs == 1 {
				t.Logf("first H.265 output: %d bytes, prefix %x", len(frame.Data), frame.Data[:min(16, len(frame.Data))])
				if len(payloader.Payload(1200, frame.Data)) == 0 {
					t.Fatal("H.265 output cannot be packetized for WebRTC")
				}
			}
		}
	}
	if outputs == 0 {
		t.Fatal("1440p60 hardware encoder produced no H.265 frames")
	}
	elapsed := time.Since(start).Seconds()
	t.Logf("1440p60 H.265 %s: %d frames in %.1f s, %.1f FPS, %.1f Mbit/s encoded", encoder.rateControl, outputs, elapsed, float64(outputs)/elapsed, float64(bytes*8)/elapsed/1_000_000)
}

func TestWGCD3D11ZeroCopyLive(t *testing.T) {
	if os.Getenv("SIDECAST_NATIVE_LIVE") != "1" {
		t.Skip("set SIDECAST_NATIVE_LIVE=1")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	displays, err := screencapture.Displays(ctx)
	if err != nil || len(displays) == 0 {
		t.Fatalf("displays: %v", err)
	}
	width := displays[0].PixelWidth &^ 1
	height := displays[0].PixelHeight &^ 1
	pipeline, err := newD3D11VideoPipeline(width, height, 60)
	if err != nil {
		t.Fatalf("D3D11 pipeline: %v", err)
	}
	defer pipeline.Close()
	wgc, wgcErr := openWGCCapture("display", uintptr(displays[0].ID), pipeline)
	if wgc != nil {
		defer wgc.Close()
	} else {
		t.Logf("WGC unavailable in current process token (%v); testing D3D11 GPU zero-copy directly", wgcErr)
	}
	encoder, err := openHardwareVideoWithD3D(h265Codec, width, height, 60, media.DefaultVideoBitrate, pipeline.dxgiManager)
	if err != nil {
		encoder, err = openHardwareVideoWithD3D(h264Codec, width, height, 60, media.DefaultVideoBitrate, pipeline.dxgiManager)
	}
	if err != nil {
		t.Fatalf("hardware encoder with D3D11: %v", err)
	}
	defer encoder.Close()

	var syntheticTex *d3d11.ID3D11Texture2D
	if wgc == nil {
		desc := d3d11.D3D11_TEXTURE2D_DESC{
			Width:      uint32(width),
			Height:     uint32(height),
			MipLevels:  1,
			ArraySize:  1,
			Format:     dxgicommon.DXGI_FORMAT_B8G8R8A8_UNORM,
			SampleDesc: dxgicommon.DXGI_SAMPLE_DESC{Count: 1},
			Usage:      d3d11.D3D11_USAGE_DEFAULT,
			BindFlags:  uint32(d3d11.D3D11_BIND_RENDER_TARGET | d3d11.D3D11_BIND_SHADER_RESOURCE),
		}
		if err := pipeline.device.CreateTexture2D(&desc, nil, &syntheticTex); err != nil {
			t.Fatalf("CreateTexture2D: %v", err)
		}
		defer syntheticTex.Release()
	}

	deadline := time.Now().Add(3 * time.Second)
	var encodedCount int
	for time.Now().Before(deadline) && encodedCount < 5 {
		out, canWrite, prepErr := encoder.PrepareInput()
		if prepErr != nil {
			t.Fatal(prepErr)
		}
		if wgc != nil {
			waitCtx, waitCancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			frame, waitErr := wgc.WaitFrame(waitCtx)
			waitCancel()
			if frame != nil {
				if canWrite {
					st, dur := encoder.sampleTiming(frame.at)
					sample, convErr := pipeline.ConvertToNV12Sample(frame.texture, st, dur)
					frame.Release()
					if convErr != nil {
						t.Fatalf("ConvertToNV12Sample: %v", convErr)
					}
					more, subErr := encoder.SubmitSample(sample)
					sample.Release()
					if subErr != nil {
						t.Fatalf("SubmitSample: %v", subErr)
					}
					out = append(out, more...)
				} else {
					frame.Release()
				}
			} else if waitErr != nil && waitErr != errNoWGCFrame {
				t.Fatal(waitErr)
			}
		} else if canWrite {
			st, dur := encoder.sampleTiming(time.Now())
			sample, convErr := pipeline.ConvertToNV12Sample(syntheticTex, st, dur)
			if convErr != nil {
				t.Fatalf("ConvertToNV12Sample: %v", convErr)
			}
			more, subErr := encoder.SubmitSample(sample)
			sample.Release()
			if subErr != nil {
				t.Fatalf("SubmitSample: %v", subErr)
			}
			out = append(out, more...)
		} else {
			time.Sleep(5 * time.Millisecond)
		}
		encodedCount += len(out)
	}
	if encodedCount == 0 {
		t.Fatal("D3D11 zero-copy pipeline produced no encoded frames")
	}
	t.Logf("D3D11 zero-copy (%s, %s, d3dAware=%v, wgc=%v) encoded %d frames at %dx%d", encoder.codecName, encoder.rateControl, encoder.d3dAware, wgc != nil, encodedCount, width, height)
}
