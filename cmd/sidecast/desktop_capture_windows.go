//go:build windows && wails

package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	mf "github.com/deploymenttheory/go-bindings-win32/bindings/win32/media/mediafoundation"
	"github.com/go-mswin/screencapture"
	"github.com/pion/webrtc/v4"
	"github.com/thesyncim/govpx"
	"sidecast/internal/channels"
	"sidecast/internal/media"
)

type captureSource struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	Icon   string `json:"icon,omitempty"`
}

type captureStatus struct {
	SessionID     string  `json:"sessionId"`
	FPS           float64 `json:"fps"`
	Width         int     `json:"width"`
	Height        int     `json:"height"`
	Bitrate       int     `json:"bitrate"`
	TargetBitrate int     `json:"targetBitrate"`
	Audio         bool    `json:"audio"`
	AudioSource   string  `json:"audioSource,omitempty"`
	Codec         string  `json:"codec"`
	RateControl   string  `json:"rateControl"`
	Error         string  `json:"error"`
}

const desktopVideoFPS = 60

type captureEncoderReady struct {
	codec, rateControl string
	err                error
}

type captureTargetInfo struct {
	kind   string
	handle uintptr
	width  int
	height int
}

type captureSession struct {
	nick, id        string
	cancel          context.CancelFunc
	done            chan struct{}
	audioDone       chan struct{}
	target          captureTargetInfo
	publisher       *media.NativePublisher
	keyframe        atomic.Bool
	audioError      atomic.Value
	frames          atomic.Uint64
	bytes           atomic.Uint64
	targetBitrate   atomic.Int64
	statsMu         sync.Mutex
	statsAt         time.Time
	statsFrames     uint64
	statsBytes      uint64
	statsFPS        float64
	statsBitrate    int
	started         time.Time
	width, height   int
	audio           bool
	audioSource     string
	codec           string
	rateControl     string
	requestedCodec  string
	maxVideoBitrate int
}

type CaptureController struct {
	mu        sync.Mutex
	store     *channels.Store
	hub       *media.Hub
	active    *captureSession
	lastError string
}

func newCaptureController(store *channels.Store, hub *media.Hub) *CaptureController {
	return &CaptureController{store: store, hub: hub}
}

func (c *CaptureController) Sources() ([]captureSource, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	displays, err := screencapture.Displays(ctx)
	if err != nil {
		return nil, err
	}
	result := make([]captureSource, 0, len(displays))
	for i, display := range displays {
		result = append(result, captureSource{ID: "display:" + strconv.FormatUint(display.ID, 10), Name: fmt.Sprintf("Монитор %d · %dx%d", i+1, display.PixelWidth, display.PixelHeight), Width: display.PixelWidth, Height: display.PixelHeight})
	}
	windows, err := screencapture.Windows(ctx)
	if err != nil {
		return result, nil
	}
	icons := make(map[string]string)
	for _, window := range windows {
		if window.Title == "" || window.Minimized || window.Cloaked || window.Bounds.W <= 0 || window.Bounds.H <= 0 {
			continue
		}
		name := window.Title
		if window.AppName != "" {
			name += " · " + window.AppName
		}
		icon, ok := icons[window.ExePath]
		if !ok {
			icon = sourceIcon(window.ExePath)
			icons[window.ExePath] = icon
		}
		result = append(result, captureSource{ID: "window:" + strconv.FormatUint(window.ID, 10), Name: name, Width: window.Bounds.W, Height: window.Bounds.H, Icon: icon})
	}
	return result, nil
}

func resolveCaptureTarget(ctx context.Context, sourceID string) (captureTargetInfo, error) {
	kind, raw, ok := strings.Cut(sourceID, ":")
	if !ok {
		return captureTargetInfo{}, errors.New("Выберите монитор или окно")
	}
	id, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return captureTargetInfo{}, errors.New("Недопустимый источник")
	}
	switch kind {
	case "display":
		displays, err := screencapture.Displays(ctx)
		if err != nil {
			return captureTargetInfo{}, err
		}
		for _, d := range displays {
			if d.ID == id {
				return captureTargetInfo{kind: "display", handle: uintptr(d.ID), width: d.PixelWidth, height: d.PixelHeight}, nil
			}
		}
	case "window":
		windows, err := screencapture.Windows(ctx)
		if err != nil {
			return captureTargetInfo{}, err
		}
		for _, w := range windows {
			if w.ID == id {
				return captureTargetInfo{kind: "window", handle: uintptr(w.ID), width: w.Bounds.W, height: w.Bounds.H}, nil
			}
		}
	}
	return captureTargetInfo{}, screencapture.ErrNotFound
}

func openFallbackCapture(ctx context.Context, target captureTargetInfo) (*screencapture.Stream, error) {
	opt := screencapture.Options{FPS: desktopVideoFPS, QueueDepth: 3}
	switch target.kind {
	case "display":
		displays, err := screencapture.Displays(ctx)
		if err != nil {
			return nil, err
		}
		for _, d := range displays {
			if uintptr(d.ID) == target.handle {
				return screencapture.CaptureDisplay(ctx, d, opt)
			}
		}
	case "window":
		opt.ShowsCursor = true
		windows, err := screencapture.Windows(ctx)
		if err != nil {
			return nil, err
		}
		for _, w := range windows {
			if uintptr(w.ID) == target.handle {
				return screencapture.CaptureWindow(ctx, w, opt)
			}
		}
	}
	return nil, screencapture.ErrNotFound
}

func (c *CaptureController) Start(nick, token, sourceID string, audio bool, audioSource string, codec string, bitrate int) (string, error) {
	if codec == "" {
		codec = "h265"
	}
	if codec != "h264" && codec != "h265" {
		return "", errors.New("Неподдерживаемый видеокодек")
	}
	if audioSource == "" {
		audioSource = "system"
	}
	if audioSource != "window" && audioSource != "system" {
		return "", errors.New("Неподдерживаемый источник звука")
	}
	if !media.ValidVideoBitrate(bitrate) {
		return "", errors.New("Выберите битрейт от 10 до 30 Мбит/с с шагом 5")
	}
	if !c.store.Owns(nick, token) {
		return "", errors.New("Нет доступа к каналу")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active != nil {
		return "", media.ErrBusy
	}
	probeCtx, cancelProbe := context.WithTimeout(context.Background(), 3*time.Second)
	target, err := resolveCaptureTarget(probeCtx, sourceID)
	cancelProbe()
	if err != nil {
		return "", err
	}
	if target.kind != "window" {
		audioSource = "system"
	}
	width := target.width &^ 1
	height := target.height &^ 1
	if width < 2 || height < 2 {
		return "", errors.New("Источник не возвращает кадры")
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &captureSession{
		nick:            nick,
		id:              channels.Token(),
		cancel:          cancel,
		done:            make(chan struct{}),
		audioDone:       make(chan struct{}),
		target:          target,
		started:         time.Now(),
		width:           width,
		height:          height,
		audio:           audio,
		audioSource:     audioSource,
		requestedCodec:  codec,
		maxVideoBitrate: bitrate,
	}
	s.targetBitrate.Store(int64(bitrate))
	s.statsAt = s.started
	ready := make(chan captureEncoderReady, 1)
	proceed := make(chan struct{})
	go c.runVideo(ctx, s, ready, proceed)
	encoder := <-ready
	if encoder.err != nil {
		cancel()
		<-s.done
		return "", encoder.err
	}
	s.codec = encoder.codec
	s.rateControl = encoder.rateControl
	publisher, err := c.hub.PublishNative(nick, s.id, audio, func() { s.keyframe.Store(true) }, bitrate, encoder.codec)
	if err != nil {
		cancel()
		<-s.done
		return "", err
	}
	s.publisher = publisher
	c.active = s
	c.lastError = ""
	if audio {
		audioReady := make(chan error, 1)
		var hwnd uintptr
		if target.kind == "window" {
			hwnd = target.handle
		}
		go func() {
			defer close(s.audioDone)
			err := runAudioCapture(ctx, s.audioSource, hwnd, audioReady, publisher.WriteAudioAt)
			if err != nil && ctx.Err() == nil {
				log.Printf("audio stream stopped: %v", err)
				s.audioError.Store(fmt.Sprintf("Звук: %v", err))
			}
		}()
		if err := <-audioReady; err != nil {
			c.active = nil
			cancel()
			<-s.audioDone
			<-s.done
			publisher.Close()
			return "", fmt.Errorf("Звук ПК: %w", err)
		}
	} else {
		close(s.audioDone)
	}
	close(proceed)
	return s.id, nil
}

func (c *CaptureController) runVideo(ctx context.Context, s *captureSession, ready chan<- captureEncoderReady, proceed <-chan struct{}) {
	defer close(s.done)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	// Try opening the end-to-end GPU pipeline (WGC + D3D11 VideoProcessor + DXGI MFT).
	var gpuPipeline *d3d11VideoPipeline
	var wgc *wgcStream
	var fallbackStream *screencapture.Stream

	if pipeline, err := newD3D11VideoPipeline(s.width, s.height, desktopVideoFPS); err == nil {
		if stream, wgcErr := openWGCCapture(s.target.kind, s.target.handle, pipeline); wgcErr == nil {
			gpuPipeline = pipeline
			wgc = stream
		} else {
			log.Printf("WGC capture unavailable for %s (%v); falling back to DXGI/GDI", s.target.kind, wgcErr)
			pipeline.Close()
		}
	} else {
		log.Printf("D3D11 video pipeline unavailable (%v); falling back to CPU conversion", err)
	}

	if wgc == nil {
		stream, err := openFallbackCapture(ctx, s.target)
		if err != nil {
			ready <- captureEncoderReady{err: err}
			return
		}
		fallbackStream = stream
	}
	defer func() {
		if wgc != nil {
			wgc.Close()
		}
		if fallbackStream != nil {
			_ = fallbackStream.Close()
		}
		if gpuPipeline != nil {
			gpuPipeline.Close()
		}
	}()

	var dxgiMgr *mf.IMFDXGIDeviceManager
	if gpuPipeline != nil {
		dxgiMgr = gpuPipeline.dxgiManager
	}

	var hardware *hardwareH264Encoder
	var hardwareErr error
	codec := webrtc.MimeTypeH265
	if s.requestedCodec == "h265" {
		hardware, hardwareErr = openHardwareVideoWithD3D(h265Codec, s.width, s.height, desktopVideoFPS, s.maxVideoBitrate, dxgiMgr)
		if hardwareErr != nil {
			log.Printf("hardware H.265 unavailable (%v); automatically falling back to H.264", hardwareErr)
			codec = webrtc.MimeTypeH264
			hardware, hardwareErr = openHardwareVideoWithD3D(h264Codec, s.width, s.height, desktopVideoFPS, s.maxVideoBitrate, dxgiMgr)
		}
	} else {
		codec = webrtc.MimeTypeH264
		hardware, hardwareErr = openHardwareVideoWithD3D(h264Codec, s.width, s.height, desktopVideoFPS, s.maxVideoBitrate, dxgiMgr)
	}

	rateControl := "CBR"
	if hardwareErr != nil {
		codec = webrtc.MimeTypeVP8
		// Software VP8 needs CPU frames: switch to fallback capture if WGC was opened.
		if fallbackStream == nil {
			stream, err := openFallbackCapture(ctx, s.target)
			if err != nil {
				ready <- captureEncoderReady{err: err}
				return
			}
			fallbackStream = stream
			if wgc != nil {
				wgc.Close()
				wgc = nil
			}
		}
	} else {
		defer hardware.Close()
		rateControl = hardware.rateControl
		// If the vendor MFT rejected D3D11 surfaces, fall back to CPU capture frames.
		if wgc != nil && !hardware.d3dAware {
			if stream, err := openFallbackCapture(ctx, s.target); err == nil {
				fallbackStream = stream
				wgc.Close()
				wgc = nil
			}
		}
	}

	ready <- captureEncoderReady{codec: codec, rateControl: rateControl}
	select {
	case <-proceed:
	case <-ctx.Done():
		return
	}
	if s.publisher == nil {
		return
	}
	defer s.publisher.Close()
	var failed error
	defer func() {
		c.mu.Lock()
		if c.active == s {
			c.active = nil
			if failed != nil {
				c.lastError = failed.Error()
			} else if audioErr := s.audioError.Load(); audioErr != nil {
				c.lastError = audioErr.(string)
			}
		}
		c.mu.Unlock()
	}()
	if hardware != nil && wgc != nil && gpuPipeline != nil && hardware.d3dAware {
		failed = c.runGPUHardwareVideo(ctx, s, wgc, gpuPipeline, hardware)
	} else if hardware != nil {
		failed = c.runCPUHardwareVideo(ctx, s, fallbackStream, hardware)
	} else {
		failed = c.runSoftwareVideo(ctx, s, fallbackStream)
	}
	s.cancel()
}

func (c *CaptureController) shouldEncodeFrame(s *captureSession, wasSubscribed *bool, lastIdleEncode *time.Time) bool {
	subscribed := c.hub.HasSubscribers(s.nick, s.id)
	if subscribed {
		if !*wasSubscribed {
			*wasSubscribed = true
			s.keyframe.Store(true)
		}
		return true
	}
	*wasSubscribed = false
	if time.Since(*lastIdleEncode) >= 2*time.Second {
		*lastIdleEncode = time.Now()
		return true
	}
	return false
}

func (c *CaptureController) runGPUHardwareVideo(ctx context.Context, s *captureSession, wgc *wgcStream, pipeline *d3d11VideoPipeline, encoder *hardwareH264Encoder) error {
	currentTarget := s.maxVideoBitrate
	var lastTarget time.Time
	wasSubscribed := true
	lastIdleEncode := time.Now()

	for ctx.Err() == nil && s.publisher.Active() {
		waitTimeout := 25 * time.Millisecond
		if encoder.inFlight > 0 {
			waitTimeout = 2 * time.Millisecond
		}
		waitCtx, cancel := context.WithTimeout(ctx, waitTimeout)
		captured, err := wgc.WaitFrame(waitCtx)
		cancel()
		if err != nil && !errors.Is(err, errNoWGCFrame) {
			if ctx.Err() == nil {
				return err
			}
			break
		}

		if time.Since(lastTarget) >= 2*time.Second {
			if target, err := c.hub.TargetBitrate(s.nick, s.id); err == nil && target != currentTarget {
				if encoder.SetBitrate(target) == nil {
					currentTarget = target
					s.targetBitrate.Store(int64(target))
				}
			}
			lastTarget = time.Now()
		}

		output, canWrite, prepErr := encoder.PrepareInput()
		if prepErr != nil {
			if captured != nil {
				captured.Release()
			}
			return fmt.Errorf("Кодирование %s: %w", encoder.codecName, prepErr)
		}

		if captured != nil {
			if canWrite && c.shouldEncodeFrame(s, &wasSubscribed, &lastIdleEncode) {
				if s.keyframe.Swap(false) {
					_ = encoder.ForceKeyframe()
				}
				sampleTime, sampleDuration := encoder.sampleTiming(captured.at)
				sample, convErr := pipeline.ConvertToNV12Sample(captured.texture, sampleTime, sampleDuration)
				captured.Release()
				if convErr != nil {
					return fmt.Errorf("GPU конверсия кадра: %w", convErr)
				}
				more, subErr := encoder.SubmitSample(sample)
				sample.Release()
				if subErr != nil {
					return fmt.Errorf("Кодирование %s: %w", encoder.codecName, subErr)
				}
				output = append(output, more...)
			} else {
				captured.Release()
			}
		}

		for _, encoded := range output {
			if err := s.publisher.WriteVideo(encoded.Data, encoded.At); err != nil {
				return err
			}
			s.frames.Add(1)
			s.bytes.Add(uint64(len(encoded.Data)))
		}
	}
	return nil
}

func (c *CaptureController) runCPUHardwareVideo(ctx context.Context, s *captureSession, stream *screencapture.Stream, encoder *hardwareH264Encoder) error {
	nv12 := make([]byte, s.width*s.height*3/2)
	currentTarget := s.maxVideoBitrate
	var lastTarget time.Time
	wasSubscribed := true
	lastIdleEncode := time.Now()

	for ctx.Err() == nil && s.publisher.Active() {
		waitTimeout := 25 * time.Millisecond
		if encoder.inFlight > 0 {
			waitTimeout = 2 * time.Millisecond
		}
		waitCtx, cancel := context.WithTimeout(ctx, waitTimeout)
		frame, err := stream.WaitFrame(waitCtx)
		cancel()
		if err != nil && !errors.Is(err, screencapture.ErrNoFrame) {
			if ctx.Err() == nil {
				return err
			}
			break
		}
		var input []byte
		var at time.Time
		if err == nil && frame.Valid() && c.shouldEncodeFrame(s, &wasSubscribed, &lastIdleEncode) {
			if frame.Width < s.width || frame.Height < s.height {
				return errors.New("Размер кадра стал меньше выбранного источника. Запустите эфир снова")
			}
			bgraToNV12(frame, nv12, s.width, s.height)
			input, at = nv12, frame.At
			if s.keyframe.Swap(false) {
				_ = encoder.ForceKeyframe()
			}
		}
		if time.Since(lastTarget) >= 2*time.Second {
			if target, err := c.hub.TargetBitrate(s.nick, s.id); err == nil && target != currentTarget {
				if encoder.SetBitrate(target) == nil {
					currentTarget = target
					s.targetBitrate.Store(int64(target))
				}
			}
			lastTarget = time.Now()
		}
		output, err := encoder.Poll(input, at)
		if err != nil {
			return fmt.Errorf("Кодирование %s: %w", encoder.codecName, err)
		}
		for _, encoded := range output {
			if err := s.publisher.WriteVideo(encoded.Data, encoded.At); err != nil {
				return err
			}
			s.frames.Add(1)
			s.bytes.Add(uint64(len(encoded.Data)))
		}
	}
	return nil
}

func (c *CaptureController) runSoftwareVideo(ctx context.Context, s *captureSession, stream *screencapture.Stream) error {
	threads := min(8, max(2, runtime.NumCPU()/2))
	encoder, err := govpx.NewVP8Encoder(govpx.EncoderOptions{
		Width:             s.width,
		Height:            s.height,
		FPS:               desktopVideoFPS,
		TimebaseNum:       1,
		TimebaseDen:       1_000_000,
		Threads:           threads,
		RateControlMode:   govpx.RateControlCBR,
		TargetBitrateKbps: s.maxVideoBitrate / 1000,
		MaxBitrateKbps:    s.maxVideoBitrate / 1000,
		Deadline:          govpx.DeadlineRealtime,
		CpuUsed:           8,
		KeyFrameInterval:  desktopVideoFPS,
		ErrorResilient:    true,
		ScreenContentMode: 1,
	})
	if err != nil {
		return fmt.Errorf("Кодировщик VP8: %w", err)
	}
	defer encoder.Close()
	yuv := newI420(s.width, s.height)
	encoded := make([]byte, max(4*1024*1024, s.width*s.height*2))
	var first, previous time.Time
	var lastTarget time.Time
	currentTarget := s.maxVideoBitrate
	wasSubscribed := true
	lastIdleEncode := time.Now()

	for ctx.Err() == nil && s.publisher.Active() {
		waitCtx, cancel := context.WithTimeout(ctx, time.Second)
		frame, err := stream.WaitFrame(waitCtx)
		cancel()
		if errors.Is(err, screencapture.ErrNoFrame) {
			continue
		}
		if err != nil {
			if ctx.Err() == nil {
				return err
			}
			break
		}
		if !frame.Valid() || !c.shouldEncodeFrame(s, &wasSubscribed, &lastIdleEncode) {
			continue
		}
		if frame.Width < s.width || frame.Height < s.height {
			return errors.New("Размер кадра стал меньше выбранного источника. Запустите эфир снова")
		}
		if first.IsZero() {
			first = frame.At
			previous = first
		}
		if time.Since(lastTarget) >= 2*time.Second {
			if target, err := c.hub.TargetBitrate(s.nick, s.id); err == nil && target != currentTarget {
				if err := encoder.SetBitrateKbps(target / 1000); err == nil {
					currentTarget = target
					s.targetBitrate.Store(int64(target))
				}
			}
			lastTarget = time.Now()
		}
		bgraToI420(frame, &yuv)
		pts := uint64(frame.At.Sub(first).Microseconds())
		duration := uint64(max(1, frame.At.Sub(previous).Microseconds()))
		if frame.At.Equal(first) {
			duration = 1_000_000 / desktopVideoFPS
		}
		previous = frame.At
		var flags govpx.EncodeFlags
		if s.keyframe.Swap(false) {
			flags = govpx.EncodeForceKeyFrame
		}
		result, err := encoder.EncodeInto(encoded, yuv, pts, duration, flags)
		if err != nil {
			return fmt.Errorf("Кодирование видео: %w", err)
		}
		if result.Dropped || len(result.Data) == 0 {
			continue
		}
		if err := s.publisher.WriteVideo(result.Data, frame.At); err != nil {
			return err
		}
		s.frames.Add(1)
		s.bytes.Add(uint64(len(result.Data)))
	}
	return nil
}

func (c *CaptureController) Stop() {
	c.mu.Lock()
	s := c.active
	if s != nil {
		c.active = nil
		s.cancel()
	}
	c.mu.Unlock()
	if s != nil {
		<-s.done
		<-s.audioDone
		s.publisher.Close()
	}
}

func (c *CaptureController) Status() captureStatus {
	c.mu.Lock()
	s := c.active
	lastError := c.lastError
	c.mu.Unlock()
	if s == nil {
		return captureStatus{Error: lastError}
	}
	s.statsMu.Lock()
	now := time.Now()
	if elapsed := now.Sub(s.statsAt).Seconds(); elapsed >= 0.5 {
		frames := s.frames.Load()
		bytes := s.bytes.Load()
		s.statsFPS = float64(frames-s.statsFrames) / elapsed
		s.statsBitrate = int(float64(bytes-s.statsBytes) * 8 / elapsed)
		s.statsFrames = frames
		s.statsBytes = bytes
		s.statsAt = now
	}
	fps, bitrate := s.statsFPS, s.statsBitrate
	s.statsMu.Unlock()
	return captureStatus{
		SessionID:     s.id,
		FPS:           fps,
		Width:         s.width,
		Height:        s.height,
		Bitrate:       bitrate,
		TargetBitrate: int(s.targetBitrate.Load()),
		Audio:         s.audio,
		AudioSource:   s.audioSource,
		Codec:         s.codec,
		RateControl:   s.rateControl,
	}
}
