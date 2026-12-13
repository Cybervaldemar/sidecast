//go:build windows && wails

package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/deploymenttheory/go-bindings-win32/bindings/runtime/win32"
	"github.com/deploymenttheory/go-bindings-win32/bindings/win32/foundation"
	win32audio "github.com/deploymenttheory/go-bindings-win32/bindings/win32/media/audio"
	com "github.com/deploymenttheory/go-bindings-win32/bindings/win32/system/com"
	structuredstorage "github.com/deploymenttheory/go-bindings-win32/bindings/win32/system/com/structuredstorage"
	"github.com/go-ole/go-ole"
	"github.com/moutend/go-wca/pkg/wca"
	"github.com/thesyncim/gopus"
	"golang.org/x/sys/windows"
)

var (
	user32GetWindowThreadProcessID = windows.NewLazySystemDLL("user32.dll").NewProc("GetWindowThreadProcessId")
	iidIAudioClientWin32           = win32.GUID{Data1: 0x1cb9ad4c, Data2: 0xdbfa, Data3: 0x4c32, Data4: [8]byte{0xb1, 0x78, 0xc2, 0xf5, 0x68, 0xa7, 0x03, 0xb2}}
)

type audioActivateVtbl struct {
	queryInterface    uintptr
	addRef            uintptr
	release           uintptr
	activateCompleted uintptr
}

type audioActivateComObj struct {
	vtbl *audioActivateVtbl
	mem  unsafe.Pointer
	refs int32
	id   uint64
}

var (
	audioActivateOnce   sync.Once
	audioGlobalVtbl     audioActivateVtbl
	audioNextActivateID atomic.Uint64
	audioActivations    sync.Map // uint64 -> chan struct{}
)

func initAudioActivateVtbl() {
	audioActivateOnce.Do(func() {
		audioGlobalVtbl = audioActivateVtbl{
			queryInterface: windows.NewCallback(func(obj *audioActivateComObj, riid *win32.GUID, ppv **audioActivateComObj) uintptr {
				if ppv == nil {
					return 0x80004003 // E_POINTER
				}
				if riid != nil && (*riid == iidIUnknown || *riid == iidIAgileObject || *riid == win32audio.IID_IActivateAudioInterfaceCompletionHandler) {
					atomic.AddInt32(&obj.refs, 1)
					*ppv = obj
					return 0
				}
				*ppv = nil
				return 0x80004002 // E_NOINTERFACE
			}),
			addRef: windows.NewCallback(func(obj *audioActivateComObj) uintptr {
				return uintptr(atomic.AddInt32(&obj.refs, 1))
			}),
			release: windows.NewCallback(func(obj *audioActivateComObj) uintptr {
				remaining := atomic.AddInt32(&obj.refs, -1)
				if remaining <= 0 {
					audioActivations.Delete(obj.id)
					com.CoTaskMemFree(obj.mem)
					return 0
				}
				return uintptr(remaining)
			}),
			activateCompleted: windows.NewCallback(func(obj *audioActivateComObj, _ uintptr) uintptr {
				if ch, ok := audioActivations.Load(obj.id); ok {
					select {
					case ch.(chan struct{}) <- struct{}{}:
					default:
					}
				}
				return 0
			}),
		}
	})
}

func windowProcessID(hwnd uintptr) uint32 {
	if hwnd == 0 {
		return 0
	}
	var pid uint32
	_, _, _ = user32GetWindowThreadProcessID.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	return pid
}

func activateProcessLoopbackClient(ctx context.Context, pid uint32) (*wca.IAudioClient, error) {
	if pid == 0 {
		return nil, errors.New("window process ID unavailable")
	}
	initAudioActivateVtbl()

	paramsSize := unsafe.Sizeof(win32audio.AUDIOCLIENT_ACTIVATION_PARAMS{})
	paramsMem := com.CoTaskMemAlloc(paramsSize)
	if paramsMem == nil {
		return nil, errors.New("CoTaskMemAlloc failed")
	}
	defer com.CoTaskMemFree(paramsMem)

	params := (*win32audio.AUDIOCLIENT_ACTIVATION_PARAMS)(paramsMem)
	params.ActivationType = win32audio.AUDIOCLIENT_ACTIVATION_TYPE_PROCESS_LOOPBACK
	loopback := (*win32audio.AUDIOCLIENT_PROCESS_LOOPBACK_PARAMS)(unsafe.Pointer(&params.Anonymous))
	loopback.TargetProcessId = pid
	loopback.ProcessLoopbackMode = win32audio.PROCESS_LOOPBACK_MODE_INCLUDE_TARGET_PROCESS_TREE

	const vtBlob uint16 = 65
	var prop structuredstorage.PROPVARIANT
	*(*uint16)(unsafe.Pointer(&prop)) = vtBlob
	*(*uint32)(unsafe.Add(unsafe.Pointer(&prop), 8)) = uint32(paramsSize)
	*(*uintptr)(unsafe.Add(unsafe.Pointer(&prop), 16)) = uintptr(paramsMem)

	handlerMem := com.CoTaskMemAlloc(unsafe.Sizeof(audioActivateComObj{}))
	if handlerMem == nil {
		return nil, errors.New("CoTaskMemAlloc handler failed")
	}
	done := make(chan struct{}, 1)
	id := audioNextActivateID.Add(1)
	audioActivations.Store(id, done)
	handler := (*audioActivateComObj)(handlerMem)
	*handler = audioActivateComObj{
		vtbl: &audioGlobalVtbl,
		mem:  handlerMem,
		refs: 1,
		id:   id,
	}
	defer syscall.SyscallN(handler.vtbl.release, uintptr(unsafe.Pointer(handler)))

	var operation *win32audio.IActivateAudioInterfaceAsyncOperation
	err := win32audio.ActivateAudioInterfaceAsync(
		win32audio.VIRTUAL_AUDIO_DEVICE_PROCESS_LOOPBACK,
		&iidIAudioClientWin32,
		&prop,
		(*win32audio.IActivateAudioInterfaceCompletionHandler)(unsafe.Pointer(handler)),
		&operation,
	)
	if err != nil {
		return nil, fmt.Errorf("ActivateAudioInterfaceAsync: %w", err)
	}
	defer operation.Release()

	select {
	case <-done:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(3 * time.Second):
		return nil, errors.New("process loopback activation timed out")
	}

	var activateHR foundation.HRESULT
	var activated *com.IUnknown
	if err := operation.GetActivateResult(&activateHR, &activated); err != nil {
		return nil, fmt.Errorf("GetActivateResult: %w", err)
	}
	if err := win32.ErrIfFailed(int32(activateHR)); err != nil || activated == nil {
		if activated != nil {
			activated.Release()
		}
		return nil, fmt.Errorf("process loopback result: %w", err)
	}
	return (*wca.IAudioClient)(unsafe.Pointer(activated)), nil
}

func openDefaultLoopbackClient() (*wca.IAudioClient, error) {
	var enumerator *wca.IMMDeviceEnumerator
	if err := wca.CoCreateInstance(wca.CLSID_MMDeviceEnumerator, 0, wca.CLSCTX_ALL, wca.IID_IMMDeviceEnumerator, &enumerator); err != nil {
		return nil, err
	}
	defer enumerator.Release()
	var device *wca.IMMDevice
	if err := enumerator.GetDefaultAudioEndpoint(wca.ERender, wca.EConsole, &device); err != nil {
		return nil, err
	}
	defer device.Release()
	var client *wca.IAudioClient
	if err := device.Activate(wca.IID_IAudioClient, wca.CLSCTX_ALL, nil, &client); err != nil {
		return nil, err
	}
	return client, nil
}

type activeLoopbackCapture struct {
	client  *wca.IAudioClient
	capture *wca.IAudioCaptureClient
}

func (a *activeLoopbackCapture) Close() {
	if a == nil {
		return
	}
	if a.client != nil {
		_ = a.client.Stop()
	}
	if a.capture != nil {
		a.capture.Release()
		a.capture = nil
	}
	if a.client != nil {
		a.client.Release()
		a.client = nil
	}
}

func openConfiguredCapture(ctx context.Context, audioSource string, windowHandle uintptr) (*activeLoopbackCapture, error) {
	var client *wca.IAudioClient
	var err error
	if audioSource == "window" && windowHandle != 0 {
		if pid := windowProcessID(windowHandle); pid != 0 {
			client, err = activateProcessLoopbackClient(ctx, pid)
			if err != nil {
				log.Printf("process audio loopback unavailable for PID %d (%v); falling back to system mix", pid, err)
			}
		}
	}
	if client == nil {
		client, err = openDefaultLoopbackClient()
		if err != nil {
			return nil, err
		}
	}

	format := &wca.WAVEFORMATEX{
		WFormatTag:      wca.WAVE_FORMAT_PCM,
		NChannels:       2,
		NSamplesPerSec:  48000,
		NAvgBytesPerSec: 48000 * 4,
		NBlockAlign:     4,
		WBitsPerSample:  16,
	}
	flags := uint32(wca.AUDCLNT_STREAMFLAGS_LOOPBACK | wca.AUDCLNT_STREAMFLAGS_AUTOCONVERTPCM | wca.AUDCLNT_STREAMFLAGS_SRC_DEFAULT_QUALITY)
	if err := client.Initialize(wca.AUDCLNT_SHAREMODE_SHARED, flags, 400_000, 0, format, nil); err != nil {
		// Process loopback on some Windows 10 builds prefers a zero buffer duration.
		if retryErr := client.Initialize(wca.AUDCLNT_SHAREMODE_SHARED, flags, 0, 0, format, nil); retryErr != nil {
			client.Release()
			return nil, err
		}
	}
	var capture *wca.IAudioCaptureClient
	if err := client.GetService(wca.IID_IAudioCaptureClient, &capture); err != nil {
		client.Release()
		return nil, err
	}
	if err := client.Start(); err != nil {
		capture.Release()
		client.Release()
		return nil, err
	}
	return &activeLoopbackCapture{client: client, capture: capture}, nil
}

// runLoopback preserves the default system loopback entry point for smoke tests.
func runLoopback(ctx context.Context, ready chan<- error, send func([]byte) error) error {
	return runAudioCapture(ctx, "system", 0, ready, func(encoded []byte, _ time.Time) error {
		return send(encoded)
	})
}

// runAudioCapture captures either an isolated application process tree ("window")
// or the default Windows output mix ("system") with WASAPI, encodes 20 ms stereo
// Opus frames with in-band FEC, and transparently reconnects on endpoint switches.
func runAudioCapture(ctx context.Context, audioSource string, windowHandle uintptr, ready chan<- error, send func([]byte, time.Time) error) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	initErr := ole.CoInitializeEx(0, ole.COINIT_MULTITHREADED)
	// S_FALSE (1) means COM is already initialized on this thread.
	if initErr != nil {
		var oleErr *ole.OleError
		if !errors.As(initErr, &oleErr) || (oleErr.Code() != 0 && oleErr.Code() != 1) {
			ready <- initErr
			return initErr
		}
	}
	defer ole.CoUninitialize()

	encoder, err := gopus.NewEncoder(gopus.EncoderConfig{SampleRate: 48000, Channels: 2, Application: gopus.ApplicationAudio})
	if err != nil {
		ready <- err
		return err
	}
	if err := encoder.SetBitrate(256000); err != nil {
		ready <- err
		return err
	}
	_ = encoder.SetSignal(gopus.SignalMusic)
	_ = encoder.SetInBandFEC(gopus.InBandFECEnabled)
	_ = encoder.SetPacketLoss(5)

	active, err := openConfiguredCapture(ctx, audioSource, windowHandle)
	if err != nil {
		ready <- err
		return err
	}
	defer func() {
		if active != nil {
			active.Close()
		}
	}()
	ready <- nil

	pcm := make([]int16, 960*2)
	packet := make([]byte, 4000)
	filled := 0
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()

	reopen := func(cause error) bool {
		log.Printf("WASAPI audio capture interrupted (%v); reopening endpoint", cause)
		if active != nil {
			active.Close()
			active = nil
		}
		filled = 0
		for range 15 {
			select {
			case <-ctx.Done():
				return false
			case <-time.After(300 * time.Millisecond):
			}
			next, openErr := openConfiguredCapture(ctx, audioSource, windowHandle)
			if openErr == nil {
				active = next
				return true
			}
		}
		return false
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
		for active != nil {
			var count uint32
			if err := active.capture.GetNextPacketSize(&count); err != nil {
				if reopen(err) {
					break
				}
				return fmt.Errorf("WASAPI GetNextPacketSize: %w", err)
			}
			if count == 0 {
				break
			}
			var data *byte
			var frames, flags uint32
			if err := active.capture.GetBuffer(&data, &frames, &flags, nil, nil); err != nil {
				if reopen(err) {
					break
				}
				return fmt.Errorf("WASAPI GetBuffer: %w", err)
			}
			var bytes []byte
			if flags&wca.AUDCLNT_BUFFERFLAGS_SILENT == 0 && data != nil {
				bytes = unsafe.Slice(data, int(frames)*4)
			}
			now := time.Now()
			for i := uint32(0); i < frames; i++ {
				if len(bytes) > 0 {
					base := i * 4
					pcm[filled] = int16(binary.LittleEndian.Uint16(bytes[base:]))
					pcm[filled+1] = int16(binary.LittleEndian.Uint16(bytes[base+2:]))
				} else {
					pcm[filled], pcm[filled+1] = 0, 0
				}
				filled += 2
				if filled == len(pcm) {
					n, encErr := encoder.EncodeInt16(pcm, packet)
					if encErr != nil {
						_ = active.capture.ReleaseBuffer(frames)
						return fmt.Errorf("Opus: %w", encErr)
					}
					if sendErr := send(packet[:n], now); sendErr != nil {
						_ = active.capture.ReleaseBuffer(frames)
						return sendErr
					}
					now = now.Add(20 * time.Millisecond)
					filled = 0
				}
			}
			if err := active.capture.ReleaseBuffer(frames); err != nil {
				if reopen(err) {
					break
				}
				return fmt.Errorf("WASAPI ReleaseBuffer: %w", err)
			}
		}
	}
}
