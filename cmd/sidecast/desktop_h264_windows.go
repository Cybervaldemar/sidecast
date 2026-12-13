//go:build windows && wails

package main

import (
	"errors"
	"fmt"
	"log"
	"runtime"
	"time"
	"unsafe"

	"github.com/deploymenttheory/go-bindings-win32/bindings/runtime/win32"
	mf "github.com/deploymenttheory/go-bindings-win32/bindings/win32/media/mediafoundation"
	com "github.com/deploymenttheory/go-bindings-win32/bindings/win32/system/com"
	variant "github.com/deploymenttheory/go-bindings-win32/bindings/win32/system/variant"
)

var (
	codecMeanBitrate    = win32.GUID{Data1: 0xf7222374, Data2: 0x2144, Data3: 0x4815, Data4: [8]byte{0xb5, 0x50, 0xa3, 0x7f, 0x8e, 0x12, 0xee, 0x52}}
	codecRateControl    = win32.GUID{Data1: 0x1c0608e9, Data2: 0x370c, Data3: 0x4710, Data4: [8]byte{0x8a, 0x58, 0xcb, 0x61, 0x81, 0xc4, 0x24, 0x23}}
	codecQualityVsSpeed = win32.GUID{Data1: 0x98332df8, Data2: 0x03cd, Data3: 0x476b, Data4: [8]byte{0x89, 0xfa, 0x3f, 0x9e, 0x44, 0x2d, 0xec, 0x9f}}
	codecForceKeyframe  = win32.GUID{Data1: 0x398c1b98, Data2: 0x8353, Data3: 0x475a, Data4: [8]byte{0x9e, 0xf2, 0x8f, 0x26, 0x5d, 0x26, 0x03, 0x45}}
	codecLowLatencyMode = win32.GUID{Data1: 0x9c27891a, Data2: 0xed7a, Data3: 0x40e1, Data4: [8]byte{0x88, 0xe8, 0xb2, 0x27, 0x27, 0xa0, 0x24, 0xee}}
	codecBPictureCount  = win32.GUID{Data1: 0x8d390aac, Data2: 0xdc5c, Data3: 0x4200, Data4: [8]byte{0xb5, 0x7f, 0x81, 0x4d, 0x04, 0xba, 0xba, 0xb2}}
	mfVideoPrimariesKey = win32.GUID{Data1: 0xdbfbe4d7, Data2: 0x0740, Data3: 0x4ee0, Data4: [8]byte{0x81, 0x92, 0x85, 0x0a, 0xb0, 0xe2, 0x19, 0x35}}
	mfNominalRangeKey   = win32.GUID{Data1: 0xc21b8ee5, Data2: 0xb956, Data3: 0x4071, Data4: [8]byte{0x8d, 0xaf, 0x32, 0x5e, 0xdf, 0x5c, 0xab, 0x11}}
)

const (
	preferredH264QualityVsSpeed = 75
	cpuInputPoolSize            = 4
)

type hardwareCodecSpec struct {
	name           string
	subtype        *win32.GUID
	profileKey     *win32.GUID
	profiles       []uint32
	qualityVsSpeed uint32
}

var (
	h264Codec = hardwareCodecSpec{
		name:           "H.264",
		subtype:        &mf.MFVideoFormat_H264,
		profileKey:     &mf.MF_MT_MPEG2_PROFILE,
		profiles:       []uint32{uint32(mf.EAVEncH264VProfile_High), uint32(mf.EAVEncH264VProfile_Main), uint32(mf.EAVEncH264VProfile_Base)},
		qualityVsSpeed: preferredH264QualityVsSpeed,
	}
	h265Codec = hardwareCodecSpec{
		name:           "H.265",
		subtype:        &mf.MFVideoFormat_HEVC,
		profileKey:     &mf.MF_MT_VIDEO_PROFILE,
		profiles:       []uint32{uint32(mf.EAVEncH265VProfile_Main_420_8)},
		qualityVsSpeed: 65,
	}
)

type hardwareH264Encoder struct {
	transform     *mf.IMFTransform
	events        *mf.IMFMediaEventGenerator
	outputInfo    mf.MFT_OUTPUT_STREAM_INFO
	width, height int
	inputRequests int
	inFlight      int
	base          time.Time
	previousInput time.Time
	frameDuration time.Duration
	codecAPI      *mf.ICodecAPI
	rateControl   string
	codecName     string
	d3dAware      bool
	cpuPool       [cpuInputPoolSize]*mf.IMFMediaBuffer
	cpuSlot       int
}

// The encoder must be created, driven and closed on the same locked OS thread.
func openHardwareH264(width, height, fps, bitrate int) (*hardwareH264Encoder, error) {
	return openHardwareVideoWithD3D(h264Codec, width, height, fps, bitrate, nil)
}

func openHardwareH265(width, height, fps, bitrate int) (*hardwareH264Encoder, error) {
	return openHardwareVideoWithD3D(h265Codec, width, height, fps, bitrate, nil)
}

func openHardwareVideoWithD3D(spec hardwareCodecSpec, width, height, fps, bitrate int, dxgiManager *mf.IMFDXGIDeviceManager) (_ *hardwareH264Encoder, err error) {
	if width%2 != 0 || height%2 != 0 {
		return nil, fmt.Errorf("%s requires even dimensions", spec.name)
	}
	if _, err = com.CoInitializeEx(0); err != nil {
		return nil, fmt.Errorf("COM: %w", err)
	}
	defer func() {
		if err != nil {
			com.CoUninitialize()
		}
	}()
	if err = mf.MFStartup(mf.MF_VERSION, 0); err != nil {
		return nil, fmt.Errorf("Media Foundation: %w", err)
	}
	defer func() {
		if err != nil {
			_ = mf.MFShutdown()
		}
	}()
	list, err := hardwareVideoActivations(spec)
	if err != nil {
		return nil, err
	}
	defer func() {
		for _, activation := range list {
			activation.Release()
		}
	}()
	if len(list) == 0 {
		return nil, fmt.Errorf("Аппаратный кодировщик %s не найден", spec.name)
	}
	var failures []error
	for _, activation := range list {
		unknown, activationErr := activation.ActivateObject(&mf.IID_IMFTransform)
		if activationErr != nil {
			failures = append(failures, activationErr)
			continue
		}
		transform := (*mf.IMFTransform)(unsafe.Pointer(unknown))
		encoder, configureErr := configureHardwareVideo(spec, transform, width, height, fps, bitrate, dxgiManager)
		if configureErr == nil {
			return encoder, nil
		}
		transform.Release()
		failures = append(failures, configureErr)
	}
	return nil, fmt.Errorf("Ни один аппаратный %s кодировщик не принял поток: %w", spec.name, errors.Join(failures...))
}

func configureHardwareVideo(spec hardwareCodecSpec, transform *mf.IMFTransform, width, height, fps, bitrate int, dxgiManager *mf.IMFDXGIDeviceManager) (*hardwareH264Encoder, error) {
	var attributes *mf.IMFAttributes
	if err := transform.GetAttributes(&attributes); err != nil {
		return nil, err
	}
	if err := attributes.SetUINT32(&mf.MF_TRANSFORM_ASYNC_UNLOCK, 1); err != nil {
		attributes.Release()
		return nil, err
	}
	var d3dAwareFlag uint32
	_ = attributes.GetUINT32(&mf.MF_SA_D3D11_AWARE, &d3dAwareFlag)
	attributes.Release()

	d3dEnabled := false
	if dxgiManager != nil && d3dAwareFlag != 0 {
		if transform.ProcessMessage(mf.MFT_MESSAGE_SET_D3D_MANAGER, uintptr(unsafe.Pointer(dxgiManager))) == nil {
			d3dEnabled = true
		}
	}

	codecAPI, _ := win32.QueryInterface[mf.ICodecAPI](transform, &mf.IID_ICodecAPI)
	keepCodecAPI := false
	defer func() {
		if codecAPI != nil && !keepCodecAPI {
			codecAPI.Release()
		}
	}()
	rateControl := "режим драйвера"
	if codecAPI != nil {
		// Enforce zero-B-frame low-latency encoding for real-time screen sharing.
		lowLatencyBool := codecBool(true)
		if codecAPI.SetValue(&codecLowLatencyMode, &lowLatencyBool) != nil {
			lowLatencyUI4 := codecUint32(1)
			_ = codecAPI.SetValue(&codecLowLatencyMode, &lowLatencyUI4)
		}
		zeroBFrames := codecUint32(0)
		_ = codecAPI.SetValue(&codecBPictureCount, &zeroBFrames)

		mode := codecUint32(uint32(mf.EAVEncCommonRateControlMode_CBR))
		if err := codecAPI.SetValue(&codecRateControl, &mode); err == nil {
			rateControl = "CBR"
		}
		// Favor compression quality while retaining a measurable 60 FPS budget.
		quality := codecUint32(spec.qualityVsSpeed)
		if err := codecAPI.SetValue(&codecQualityVsSpeed, &quality); err == nil {
			var selected variant.VARIANT
			if err := codecAPI.GetValue(&codecQualityVsSpeed, &selected); err == nil {
				if value, ok := codecUint32Value(&selected); ok {
					rateControl += fmt.Sprintf(" · качество %d/100", value)
				}
			}
		}
	}

	if err := setNegotiatedMediaTypes(spec, transform, width, height, fps, bitrate); err != nil {
		if d3dEnabled {
			_ = transform.ProcessMessage(mf.MFT_MESSAGE_SET_D3D_MANAGER, 0)
			d3dEnabled = false
			if retryErr := setNegotiatedMediaTypes(spec, transform, width, height, fps, bitrate); retryErr != nil {
				return nil, retryErr
			}
		} else {
			return nil, err
		}
	}

	if d3dEnabled {
		rateControl += " · GPU"
	}

	var info mf.MFT_OUTPUT_STREAM_INFO
	if err := transform.GetOutputStreamInfo(0, &info); err != nil {
		return nil, err
	}
	events, err := win32.QueryInterface[mf.IMFMediaEventGenerator](transform, &mf.IID_IMFMediaEventGenerator)
	if err != nil {
		return nil, fmt.Errorf("asynchronous events: %w", err)
	}
	if codecAPI == nil {
		codecAPI, _ = win32.QueryInterface[mf.ICodecAPI](transform, &mf.IID_ICodecAPI)
	}
	// Re-apply low-latency & zero B-frames after media type negotiation as some vendor MFTs reset them.
	if codecAPI != nil {
		lowLatencyBool := codecBool(true)
		if codecAPI.SetValue(&codecLowLatencyMode, &lowLatencyBool) != nil {
			lowLatencyUI4 := codecUint32(1)
			_ = codecAPI.SetValue(&codecLowLatencyMode, &lowLatencyUI4)
		}
		zeroBFrames := codecUint32(0)
		_ = codecAPI.SetValue(&codecBPictureCount, &zeroBFrames)
	}
	encoder := &hardwareH264Encoder{
		transform:     transform,
		events:        events,
		outputInfo:    info,
		width:         width,
		height:        height,
		frameDuration: time.Second / time.Duration(fps),
		codecAPI:      codecAPI,
		rateControl:   rateControl,
		codecName:     spec.name,
		d3dAware:      d3dEnabled,
	}
	if codecAPI != nil {
		if err := encoder.SetBitrate(bitrate); err != nil {
			log.Printf("%s encoder did not accept initial bitrate %d: %v", spec.name, bitrate, err)
		}
	}
	if err := transform.ProcessMessage(mf.MFT_MESSAGE_NOTIFY_BEGIN_STREAMING, 0); err != nil {
		events.Release()
		return nil, err
	}
	if err := transform.ProcessMessage(mf.MFT_MESSAGE_NOTIFY_START_OF_STREAM, 0); err != nil {
		events.Release()
		return nil, err
	}
	keepCodecAPI = true
	return encoder, nil
}

func setNegotiatedMediaTypes(spec hardwareCodecSpec, transform *mf.IMFTransform, width, height, fps, bitrate int) error {
	var outErr error
	for _, profile := range spec.profiles {
		for _, extendedColor := range []bool{true, false} {
			out, err := hardwareMediaType(spec, profile, width, height, fps, bitrate, true, extendedColor)
			if err != nil {
				outErr = err
				continue
			}
			err = transform.SetOutputType(0, out, 0)
			out.Release()
			if err == nil {
				outErr = nil
				break
			}
			outErr = err
		}
		if outErr == nil {
			break
		}
	}
	if outErr != nil {
		return fmt.Errorf("%s output type: %w", spec.name, outErr)
	}

	var inErr error
	for _, extendedColor := range []bool{true, false} {
		in, err := hardwareMediaType(spec, spec.profiles[0], width, height, fps, bitrate, false, extendedColor)
		if err != nil {
			inErr = err
			continue
		}
		err = transform.SetInputType(0, in, 0)
		in.Release()
		if err == nil {
			return nil
		}
		inErr = err
	}
	return fmt.Errorf("NV12 input type: %w", inErr)
}

func hardwareMediaType(spec hardwareCodecSpec, profile uint32, width, height, fps, bitrate int, encoded, extendedColor bool) (*mf.IMFMediaType, error) {
	var mediaType *mf.IMFMediaType
	if err := mf.MFCreateMediaType(&mediaType); err != nil {
		return nil, err
	}
	subtype := &mf.MFVideoFormat_NV12
	if encoded {
		subtype = spec.subtype
	}
	for _, item := range []struct{ key, value *win32.GUID }{{&mf.MF_MT_MAJOR_TYPE, &mf.MFMediaType_Video}, {&mf.MF_MT_SUBTYPE, subtype}} {
		if err := mediaType.SetGUID(item.key, item.value); err != nil {
			mediaType.Release()
			return nil, err
		}
	}
	for _, item := range []struct {
		key   *win32.GUID
		value uint64
	}{{&mf.MF_MT_FRAME_SIZE, uint64(width)<<32 | uint64(height)}, {&mf.MF_MT_FRAME_RATE, uint64(fps)<<32 | 1}, {&mf.MF_MT_PIXEL_ASPECT_RATIO, uint64(1)<<32 | 1}} {
		if err := mediaType.SetUINT64(item.key, item.value); err != nil {
			mediaType.Release()
			return nil, err
		}
	}
	if err := mediaType.SetUINT32(&mf.MF_MT_INTERLACE_MODE, uint32(mf.MFVideoInterlace_Progressive)); err != nil {
		mediaType.Release()
		return nil, err
	}
	if extendedColor {
		_ = mediaType.SetUINT32(&mf.MF_MT_YUV_MATRIX, uint32(mf.MFVideoTransferMatrix_BT709))
		_ = mediaType.SetUINT32(&mfVideoPrimariesKey, uint32(mf.MFVideoPrimaries_BT709))
		_ = mediaType.SetUINT32(&mfNominalRangeKey, uint32(mf.MFNominalRange_16_235))
	}
	if encoded {
		if err := mediaType.SetUINT32(&mf.MF_MT_AVG_BITRATE, uint32(bitrate)); err != nil {
			mediaType.Release()
			return nil, err
		}
		if err := mediaType.SetUINT32(spec.profileKey, profile); err != nil {
			mediaType.Release()
			return nil, err
		}
		if extendedColor || spec.name == "H.264" {
			if err := mediaType.SetUINT32(&mf.MF_MT_MAX_KEYFRAME_SPACING, uint32(max(1, fps))); err != nil && spec.name == "H.264" {
				mediaType.Release()
				return nil, err
			}
		}
	}
	return mediaType, nil
}

func (e *hardwareH264Encoder) Close() {
	if e == nil {
		return
	}
	_ = e.transform.ProcessMessage(mf.MFT_MESSAGE_NOTIFY_END_OF_STREAM, 0)
	_ = e.transform.ProcessMessage(mf.MFT_MESSAGE_COMMAND_FLUSH, 0)
	_ = e.transform.ProcessMessage(mf.MFT_MESSAGE_NOTIFY_END_STREAMING, 0)
	if e.d3dAware {
		_ = e.transform.ProcessMessage(mf.MFT_MESSAGE_SET_D3D_MANAGER, 0)
	}
	for i, buf := range e.cpuPool {
		if buf != nil {
			buf.Release()
			e.cpuPool[i] = nil
		}
	}
	if shutdown, err := win32.QueryInterface[mf.IMFShutdown](e.transform, &mf.IID_IMFShutdown); err == nil {
		if err := shutdown.Shutdown(); err != nil {
			log.Printf("%s encoder shutdown: %v", e.codecName, err)
		}
		shutdown.Release()
	}
	e.events.Release()
	if e.codecAPI != nil {
		e.codecAPI.Release()
	}
	e.transform.Release()
	_ = mf.MFShutdown()
	com.CoUninitialize()
}

type encodedH264Frame struct {
	Data []byte
	At   time.Time
}

func codecUint32(value uint32) variant.VARIANT {
	var result variant.VARIANT
	*(*uint16)(unsafe.Pointer(&result)) = uint16(variant.VT_UI4)
	*(*uint32)(unsafe.Add(unsafe.Pointer(&result), 8)) = value
	return result
}

func codecBool(value bool) variant.VARIANT {
	var result variant.VARIANT
	*(*uint16)(unsafe.Pointer(&result)) = uint16(variant.VT_BOOL)
	if value {
		*(*int16)(unsafe.Add(unsafe.Pointer(&result), 8)) = -1
	}
	return result
}

func codecUint32Value(value *variant.VARIANT) (uint32, bool) {
	if *(*uint16)(unsafe.Pointer(value)) != uint16(variant.VT_UI4) {
		return 0, false
	}
	return *(*uint32)(unsafe.Add(unsafe.Pointer(value), 8)), true
}

func (e *hardwareH264Encoder) SetBitrate(bitrate int) error {
	if e.codecAPI == nil {
		return fmt.Errorf("%s bitrate control unavailable", e.codecName)
	}
	value := codecUint32(uint32(bitrate))
	return e.codecAPI.SetValue(&codecMeanBitrate, &value)
}

func (e *hardwareH264Encoder) ForceKeyframe() error {
	if e.codecAPI == nil {
		return fmt.Errorf("%s keyframe control unavailable", e.codecName)
	}
	value := codecUint32(1)
	return e.codecAPI.SetValue(&codecForceKeyframe, &value)
}

func (e *hardwareH264Encoder) sampleTiming(at time.Time) (int64, int64) {
	if e.base.IsZero() {
		e.base = at
	}
	duration := e.frameDuration
	if !e.previousInput.IsZero() && at.After(e.previousInput) {
		duration = at.Sub(e.previousInput)
	}
	e.previousInput = at
	return at.Sub(e.base).Nanoseconds() / 100, int64(duration) / 100
}

func (e *hardwareH264Encoder) drainEvents() ([]encodedH264Frame, error) {
	var output []encodedH264Frame
	for i := 0; i < 64; i++ {
		var event *mf.IMFMediaEvent
		err := e.events.GetEvent(mf.MF_EVENT_FLAG_NO_WAIT, &event)
		if errors.Is(err, win32.HRESULT(mf.MF_E_NO_EVENTS_AVAILABLE)) {
			break
		}
		if err != nil {
			return output, fmt.Errorf("%s event: %w", e.codecName, err)
		}
		var kind uint32
		err = event.GetType(&kind)
		event.Release()
		if err != nil {
			return output, err
		}
		switch kind {
		case uint32(mf.METransformNeedInput):
			e.inputRequests++
		case uint32(mf.METransformHaveOutput):
			if e.inFlight > 0 {
				e.inFlight--
			}
			frame, err := e.readOutput()
			if err != nil {
				return output, err
			}
			if len(frame.Data) > 0 {
				output = append(output, frame)
			}
		}
	}
	return output, nil
}

// PrepareInput drains asynchronous MFT events and reports whether the encoder
// has an open input slot ready for a new GPU or CPU sample right now.
func (e *hardwareH264Encoder) PrepareInput() ([]encodedH264Frame, bool, error) {
	out, err := e.drainEvents()
	return out, e.inputRequests > 0, err
}

func (e *hardwareH264Encoder) SubmitSample(sample *mf.IMFSample) ([]encodedH264Frame, error) {
	if e.inputRequests <= 0 {
		return nil, nil
	}
	if err := e.transform.ProcessInput(0, sample, 0); err != nil {
		return nil, err
	}
	e.inputRequests--
	e.inFlight++
	return e.drainEvents()
}

// Poll drains asynchronous MFT events, submits the newest CPU NV12 capture when
// the encoder asks for input, and returns any completed access units.
func (e *hardwareH264Encoder) Poll(nv12 []byte, at time.Time) ([]encodedH264Frame, error) {
	output, canWrite, err := e.PrepareInput()
	if err != nil || nv12 == nil || !canWrite {
		return output, err
	}
	sample, err := e.cpuSample(nv12, at)
	if err != nil {
		return output, err
	}
	defer sample.Release()
	more, err := e.SubmitSample(sample)
	output = append(output, more...)
	return output, err
}

func (e *hardwareH264Encoder) cpuSample(nv12 []byte, at time.Time) (*mf.IMFSample, error) {
	want := e.width * e.height * 3 / 2
	if len(nv12) != want {
		return nil, fmt.Errorf("NV12 input has %d bytes, expected %d", len(nv12), want)
	}
	slot := e.cpuSlot
	e.cpuSlot = (e.cpuSlot + 1) % len(e.cpuPool)
	buffer := e.cpuPool[slot]
	if buffer == nil {
		if err := mf.MFCreateMemoryBuffer(uint32(want), &buffer); err != nil {
			return nil, err
		}
		e.cpuPool[slot] = buffer
	}
	var data *byte
	if err := buffer.Lock(&data, nil, nil); err != nil {
		return nil, err
	}
	copy(unsafe.Slice(data, want), nv12)
	if err := buffer.Unlock(); err != nil {
		return nil, err
	}
	if err := buffer.SetCurrentLength(uint32(want)); err != nil {
		return nil, err
	}
	var sample *mf.IMFSample
	if err := mf.MFCreateSample(&sample); err != nil {
		return nil, err
	}
	if err := sample.AddBuffer(buffer); err != nil {
		sample.Release()
		return nil, err
	}
	sampleTime, sampleDuration := e.sampleTiming(at)
	if err := sample.SetSampleTime(sampleTime); err != nil {
		sample.Release()
		return nil, err
	}
	if err := sample.SetSampleDuration(sampleDuration); err != nil {
		sample.Release()
		return nil, err
	}
	return sample, nil
}

func (e *hardwareH264Encoder) readOutput() (encodedH264Frame, error) {
	var supplied *mf.IMFSample
	if e.outputInfo.DwFlags&uint32(mf.MFT_OUTPUT_STREAM_PROVIDES_SAMPLES|mf.MFT_OUTPUT_STREAM_CAN_PROVIDE_SAMPLES) == 0 {
		var buffer *mf.IMFMediaBuffer
		capacity := max(e.outputInfo.CbSize, uint32(e.width*e.height*2))
		if err := mf.MFCreateMemoryBuffer(capacity, &buffer); err != nil {
			return encodedH264Frame{}, err
		}
		if err := mf.MFCreateSample(&supplied); err != nil {
			buffer.Release()
			return encodedH264Frame{}, err
		}
		if err := supplied.AddBuffer(buffer); err != nil {
			buffer.Release()
			supplied.Release()
			return encodedH264Frame{}, err
		}
		buffer.Release()
	}
	output := []mf.MFT_OUTPUT_DATA_BUFFER{{DwStreamID: 0, PSample: supplied}}
	var status uint32
	err := e.transform.ProcessOutput(0, output, &status)
	if output[0].PEvents != nil {
		output[0].PEvents.Release()
	}
	if err != nil {
		if supplied != nil {
			supplied.Release()
		}
		return encodedH264Frame{}, fmt.Errorf("%s output: %w", e.codecName, err)
	}
	sample := output[0].PSample
	if sample == nil {
		if supplied != nil {
			supplied.Release()
		}
		return encodedH264Frame{}, fmt.Errorf("%s returned no output sample", e.codecName)
	}
	defer sample.Release()
	var buffer *mf.IMFMediaBuffer
	if err := sample.ConvertToContiguousBuffer(&buffer); err != nil {
		return encodedH264Frame{}, err
	}
	defer buffer.Release()
	var data *byte
	var length uint32
	if err := buffer.Lock(&data, nil, &length); err != nil {
		return encodedH264Frame{}, err
	}
	encoded := append([]byte(nil), unsafe.Slice(data, int(length))...)
	if err := buffer.Unlock(); err != nil {
		return encodedH264Frame{}, err
	}
	var sampleTime int64
	if err := sample.GetSampleTime(&sampleTime); err != nil {
		sampleTime = 0
	}
	return encodedH264Frame{Data: encoded, At: e.base.Add(time.Duration(sampleTime) * 100 * time.Nanosecond)}, nil
}

// hardwareH264Activations returns only genuine hardware encoder MFTs. Windows
// registers these separately from its software H.264 encoder.
func hardwareH264Activations() ([]*mf.IMFActivate, error) {
	return hardwareVideoActivations(h264Codec)
}

func hardwareVideoActivations(spec hardwareCodecSpec) ([]*mf.IMFActivate, error) {
	output := mf.MFT_REGISTER_TYPE_INFO{GuidMajorType: mf.MFMediaType_Video, GuidSubtype: *spec.subtype}
	var list **mf.IMFActivate
	var count uint32
	flags := uint32(mf.MFT_ENUM_FLAG_HARDWARE | mf.MFT_ENUM_FLAG_SORTANDFILTER)
	if err := mf.MFTEnumEx(mf.MFT_CATEGORY_VIDEO_ENCODER, flags, nil, &output, &list, &count); err != nil {
		return nil, err
	}
	if list == nil {
		return nil, nil
	}
	activations := append([]*mf.IMFActivate(nil), unsafe.Slice(list, int(count))...)
	com.CoTaskMemFree(unsafe.Pointer(list))
	return activations, nil
}

func countHardwareH264() (int, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if _, err := com.CoInitializeEx(0); err != nil {
		return 0, fmt.Errorf("COM: %w", err)
	}
	defer com.CoUninitialize()
	if err := mf.MFStartup(mf.MF_VERSION, 0); err != nil {
		return 0, fmt.Errorf("Media Foundation: %w", err)
	}
	defer mf.MFShutdown()
	list, err := hardwareH264Activations()
	if err != nil {
		return 0, err
	}
	for _, activation := range list {
		activation.Release()
	}
	return len(list), nil
}
