//go:build windows && wails

package main

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/deploymenttheory/go-bindings-win32/bindings/runtime/win32"
	d3d11 "github.com/deploymenttheory/go-bindings-win32/bindings/win32/graphics/direct3d11"
	com "github.com/deploymenttheory/go-bindings-win32/bindings/win32/system/com"
	winrt "github.com/deploymenttheory/go-bindings-win32/bindings/win32/system/winrt"
	winrtd3d11 "github.com/deploymenttheory/go-bindings-win32/bindings/win32/system/winrt/direct3d11"
	"golang.org/x/sys/windows"
)

const directXPixelFormatB8G8R8A8UIntNormalized = 87

var (
	iidIUnknown                            = win32.GUID{Data1: 0x00000000, Data2: 0x0000, Data3: 0x0000, Data4: [8]byte{0xc0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x46}}
	iidIAgileObject                        = win32.GUID{Data1: 0x94ea2b94, Data2: 0xe9cc, Data3: 0x49e0, Data4: [8]byte{0xc0, 0xff, 0xee, 0x64, 0xca, 0x8f, 0x5b, 0x90}}
	iidIClosable                           = win32.GUID{Data1: 0x30d5a829, Data2: 0x7fa4, Data3: 0x4026, Data4: [8]byte{0x83, 0xbb, 0xd7, 0x5b, 0xae, 0x4e, 0xa9, 0x9e}}
	iidIGraphicsCaptureItemInterop         = win32.GUID{Data1: 0x3628e81b, Data2: 0x3cac, Data3: 0x4c60, Data4: [8]byte{0xb7, 0xf4, 0x23, 0xce, 0x0e, 0x0c, 0x33, 0x56}}
	iidIGraphicsCaptureItem                = win32.GUID{Data1: 0x79c3f95b, Data2: 0x31f7, Data3: 0x4ec2, Data4: [8]byte{0xa4, 0x64, 0x63, 0x2e, 0xf5, 0xd3, 0x07, 0x60}}
	iidIDirect3D11CaptureFramePoolStatics2 = win32.GUID{Data1: 0x589b103f, Data2: 0x6bbc, Data3: 0x5df5, Data4: [8]byte{0xa9, 0x91, 0x02, 0xe2, 0x8b, 0x3b, 0x66, 0xd5}}
	iidIDirect3D11CaptureFramePool         = win32.GUID{Data1: 0x24eb6d22, Data2: 0x1975, Data3: 0x422e, Data4: [8]byte{0x82, 0xe7, 0x78, 0x0d, 0xbd, 0x8d, 0xdf, 0x24}}
	iidIDirect3D11CaptureFrame             = win32.GUID{Data1: 0xfa50c623, Data2: 0x38da, Data3: 0x4b32, Data4: [8]byte{0xac, 0xf3, 0xfa, 0x97, 0x34, 0xad, 0x80, 0x0e}}
	iidIGraphicsCaptureSession             = win32.GUID{Data1: 0x814e42a9, Data2: 0xf70f, Data3: 0x4ad7, Data4: [8]byte{0x93, 0x9b, 0xfd, 0xdc, 0xc6, 0xeb, 0x88, 0x0d}}
	iidIGraphicsCaptureSession2            = win32.GUID{Data1: 0x2c39ae40, Data2: 0x7d2e, Data3: 0x5044, Data4: [8]byte{0x80, 0x4e, 0x8b, 0x67, 0x99, 0xd4, 0xcf, 0x9e}}
	iidIGraphicsCaptureSession3            = win32.GUID{Data1: 0xf2cdd966, Data2: 0x22ae, Data3: 0x5ea1, Data4: [8]byte{0x95, 0x96, 0x3a, 0x28, 0x93, 0x44, 0xc3, 0xbe}}
	iidIDirect3DDxgiInterfaceAccess        = win32.GUID{Data1: 0xa9b3d012, Data2: 0x3df2, Data3: 0x4ee3, Data4: [8]byte{0xb8, 0xd1, 0x86, 0x95, 0xf4, 0x57, 0xd3, 0xc1}}
	iidFrameArrivedHandler                 = win32.GUID{Data1: 0x51a947f7, Data2: 0x79cf, Data3: 0x5a3e, Data4: [8]byte{0xa3, 0xa5, 0x12, 0x89, 0xcf, 0xa6, 0xdf, 0xe8}}
)

var errNoWGCFrame = errors.New("wgc: no frame available")

type wgcSizeInt32 struct {
	Width, Height int32
}

func packSizeInt32(w, h int32) uintptr {
	return uintptr(uint32(w)) | (uintptr(uint32(h)) << 32)
}

type wgcEventVtbl struct {
	queryInterface uintptr
	addRef         uintptr
	release        uintptr
	invoke         uintptr
}

// wgcEventComObj is allocated via CoTaskMemAlloc so it never moves and stores
// no Go pointers in unmanaged memory.
type wgcEventComObj struct {
	vtbl *wgcEventVtbl
	mem  unsafe.Pointer
	refs int32
	id   uint64
}

var (
	wgcEventOnce     sync.Once
	wgcGlobalVtbl    wgcEventVtbl
	wgcNextHandlerID atomic.Uint64
	wgcHandlers      sync.Map // uint64 -> chan struct{}
)

func initWGCEventVtbl() {
	wgcEventOnce.Do(func() {
		wgcGlobalVtbl = wgcEventVtbl{
			queryInterface: windows.NewCallback(func(obj *wgcEventComObj, riid *win32.GUID, ppv **wgcEventComObj) uintptr {
				if ppv == nil {
					return 0x80004003 // E_POINTER
				}
				if riid != nil && (*riid == iidIUnknown || *riid == iidIAgileObject || *riid == iidFrameArrivedHandler) {
					atomic.AddInt32(&obj.refs, 1)
					*ppv = obj
					return 0
				}
				*ppv = nil
				return 0x80004002 // E_NOINTERFACE
			}),
			addRef: windows.NewCallback(func(obj *wgcEventComObj) uintptr {
				return uintptr(atomic.AddInt32(&obj.refs, 1))
			}),
			release: windows.NewCallback(func(obj *wgcEventComObj) uintptr {
				remaining := atomic.AddInt32(&obj.refs, -1)
				if remaining <= 0 {
					wgcHandlers.Delete(obj.id)
					com.CoTaskMemFree(obj.mem)
					return 0
				}
				return uintptr(remaining)
			}),
			invoke: windows.NewCallback(func(obj *wgcEventComObj, _, _ uintptr) uintptr {
				if ch, ok := wgcHandlers.Load(obj.id); ok {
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

func newWGCFrameArrivedHandler(signal chan struct{}) (*wgcEventComObj, error) {
	initWGCEventVtbl()
	mem := com.CoTaskMemAlloc(unsafe.Sizeof(wgcEventComObj{}))
	if mem == nil {
		return nil, errors.New("CoTaskMemAlloc failed")
	}
	id := wgcNextHandlerID.Add(1)
	wgcHandlers.Store(id, signal)
	obj := (*wgcEventComObj)(mem)
	*obj = wgcEventComObj{
		vtbl: &wgcGlobalVtbl,
		mem:  mem,
		refs: 1,
		id:   id,
	}
	return obj, nil
}

func releaseWGCFrameArrivedHandler(obj *wgcEventComObj) {
	if obj != nil {
		syscall.SyscallN(obj.vtbl.release, uintptr(unsafe.Pointer(obj)))
	}
}

func closeWinRTObject(unk *com.IUnknown) {
	if unk == nil {
		return
	}
	if closable, err := win32.QueryInterface[com.IUnknown](unk, &iidIClosable); err == nil && closable != nil {
		// IClosable::Close is slot 6 (after IInspectable slots 0..5).
		_, _, _ = syscall.SyscallN(closable.LpVtbl[6], uintptr(unsafe.Pointer(closable)))
		closable.Release()
	}
}

func newHString(value string) (winrt.HSTRING, error) {
	var hs winrt.HSTRING
	utf16Len := uint32(len(windows.StringToUTF16(value)) - 1)
	if err := winrt.WindowsCreateString(&value, utf16Len, &hs); err != nil {
		return 0, err
	}
	return hs, nil
}

// wgcStream captures a Windows monitor (HMONITOR) or window (HWND) directly into
// D3D11 GPU textures via Windows.Graphics.Capture, including the hardware cursor
// and seamless handling of live window resizes.
type wgcStream struct {
	pipeline     *d3d11VideoPipeline
	winrtDevice  *winrt.IInspectable
	item         *com.IUnknown
	framePool    *com.IUnknown
	session      *com.IUnknown
	handler      *wgcEventComObj
	eventToken   int64
	hasToken     bool
	signal       chan struct{}
	poolW, poolH int32
	startWall    time.Time
	firstQPC100  int64
	closed       bool
}

type wgcCapturedFrame struct {
	frame   *com.IUnknown
	surface *com.IUnknown
	texture *d3d11.ID3D11Texture2D
	at      time.Time
}

func (f *wgcCapturedFrame) Release() {
	if f.texture != nil {
		f.texture.Release()
		f.texture = nil
	}
	if f.surface != nil {
		closeWinRTObject(f.surface)
		f.surface.Release()
		f.surface = nil
	}
	if f.frame != nil {
		closeWinRTObject(f.frame)
		f.frame.Release()
		f.frame = nil
	}
}

func openWGCCapture(kind string, handle uintptr, pipeline *d3d11VideoPipeline) (*wgcStream, error) {
	if pipeline == nil {
		return nil, errors.New("D3D11 pipeline is nil")
	}
	// RPC_E_CHANGED_MODE (0x80010106) is fine if COM is already initialized on this thread.
	if err := winrt.RoInitialize(winrt.RO_INIT_MULTITHREADED); err != nil && !errors.Is(err, win32.HRESULT(-2147417850)) {
		return nil, fmt.Errorf("RoInitialize: %w", err)
	}

	dxgiDev, err := pipeline.dxgiDevice()
	if err != nil {
		return nil, fmt.Errorf("QueryInterface IDXGIDevice: %w", err)
	}
	defer dxgiDev.Release()

	var winrtDev *winrt.IInspectable
	if err := winrtd3d11.CreateDirect3D11DeviceFromDXGIDevice(dxgiDev, &winrtDev); err != nil {
		return nil, fmt.Errorf("CreateDirect3D11DeviceFromDXGIDevice: %w", err)
	}

	itemClass, err := newHString("Windows.Graphics.Capture.GraphicsCaptureItem")
	if err != nil {
		winrtDev.Release()
		return nil, err
	}
	var interopRaw *win32.IUnknown
	err = winrt.RoGetActivationFactory(itemClass, &iidIGraphicsCaptureItemInterop, &interopRaw)
	_ = winrt.WindowsDeleteString(itemClass)
	if err != nil {
		winrtDev.Release()
		return nil, fmt.Errorf("GraphicsCaptureItem factory: %w", err)
	}
	interop := (*com.IUnknown)(unsafe.Pointer(interopRaw))
	defer interop.Release()

	var item *com.IUnknown
	switch kind {
	case "window":
		// IGraphicsCaptureItemInterop::CreateForWindow is slot 3.
		r1, _, _ := syscall.SyscallN(interop.LpVtbl[3], uintptr(unsafe.Pointer(interop)), handle, uintptr(unsafe.Pointer(&iidIGraphicsCaptureItem)), uintptr(unsafe.Pointer(&item)))
		err = win32.ErrIfFailed(int32(r1))
	case "display":
		// IGraphicsCaptureItemInterop::CreateForMonitor is slot 4.
		r1, _, _ := syscall.SyscallN(interop.LpVtbl[4], uintptr(unsafe.Pointer(interop)), handle, uintptr(unsafe.Pointer(&iidIGraphicsCaptureItem)), uintptr(unsafe.Pointer(&item)))
		err = win32.ErrIfFailed(int32(r1))
	default:
		err = fmt.Errorf("unsupported WGC target %q", kind)
	}
	if err != nil || item == nil {
		winrtDev.Release()
		return nil, fmt.Errorf("CreateGraphicsCaptureItem(%s): %w", kind, err)
	}

	// IGraphicsCaptureItem::get_Size is slot 7.
	var itemSize wgcSizeInt32
	r1, _, _ := syscall.SyscallN(item.LpVtbl[7], uintptr(unsafe.Pointer(item)), uintptr(unsafe.Pointer(&itemSize)))
	if err := win32.ErrIfFailed(int32(r1)); err != nil || itemSize.Width < 2 || itemSize.Height < 2 {
		item.Release()
		winrtDev.Release()
		return nil, fmt.Errorf("GraphicsCaptureItem invalid size %dx%d: %w", itemSize.Width, itemSize.Height, err)
	}

	poolClass, err := newHString("Windows.Graphics.Capture.Direct3D11CaptureFramePool")
	if err != nil {
		item.Release()
		winrtDev.Release()
		return nil, err
	}
	var poolStaticsRaw *win32.IUnknown
	err = winrt.RoGetActivationFactory(poolClass, &iidIDirect3D11CaptureFramePoolStatics2, &poolStaticsRaw)
	_ = winrt.WindowsDeleteString(poolClass)
	if err != nil {
		item.Release()
		winrtDev.Release()
		return nil, fmt.Errorf("Direct3D11CaptureFramePoolStatics2: %w", err)
	}
	poolStatics := (*com.IUnknown)(unsafe.Pointer(poolStaticsRaw))
	defer poolStatics.Release()

	// IDirect3D11CaptureFramePoolStatics2::CreateFreeThreaded is slot 6.
	var framePool *com.IUnknown
	r1, _, _ = syscall.SyscallN(
		poolStatics.LpVtbl[6],
		uintptr(unsafe.Pointer(poolStatics)),
		uintptr(unsafe.Pointer(winrtDev)),
		uintptr(directXPixelFormatB8G8R8A8UIntNormalized),
		2,
		packSizeInt32(itemSize.Width, itemSize.Height),
		uintptr(unsafe.Pointer(&framePool)),
	)
	if err := win32.ErrIfFailed(int32(r1)); err != nil || framePool == nil {
		item.Release()
		winrtDev.Release()
		return nil, fmt.Errorf("CreateFreeThreaded: %w", err)
	}

	// IDirect3D11CaptureFramePool::CreateCaptureSession is slot 10.
	var session *com.IUnknown
	r1, _, _ = syscall.SyscallN(
		framePool.LpVtbl[10],
		uintptr(unsafe.Pointer(framePool)),
		uintptr(unsafe.Pointer(item)),
		uintptr(unsafe.Pointer(&session)),
	)
	if err := win32.ErrIfFailed(int32(r1)); err != nil || session == nil {
		closeWinRTObject(framePool)
		framePool.Release()
		item.Release()
		winrtDev.Release()
		return nil, fmt.Errorf("CreateCaptureSession: %w", err)
	}

	// Enable hardware mouse cursor capture (IGraphicsCaptureSession2::put_IsCursorCaptureEnabled, slot 7).
	if session2, err := win32.QueryInterface[com.IUnknown](session, &iidIGraphicsCaptureSession2); err == nil && session2 != nil {
		_, _, _ = syscall.SyscallN(session2.LpVtbl[7], uintptr(unsafe.Pointer(session2)), 1)
		session2.Release()
	}
	// Best-effort border suppression on Windows 11+ (IGraphicsCaptureSession3::put_IsBorderRequired, slot 7).
	if session3, err := win32.QueryInterface[com.IUnknown](session, &iidIGraphicsCaptureSession3); err == nil && session3 != nil {
		_, _, _ = syscall.SyscallN(session3.LpVtbl[7], uintptr(unsafe.Pointer(session3)), 0)
		session3.Release()
	}

	signal := make(chan struct{}, 1)
	handler, err := newWGCFrameArrivedHandler(signal)
	if err != nil {
		closeWinRTObject(session)
		session.Release()
		closeWinRTObject(framePool)
		framePool.Release()
		item.Release()
		winrtDev.Release()
		return nil, err
	}

	var token int64
	// IDirect3D11CaptureFramePool::add_FrameArrived is slot 8.
	r1, _, _ = syscall.SyscallN(
		framePool.LpVtbl[8],
		uintptr(unsafe.Pointer(framePool)),
		uintptr(unsafe.Pointer(handler)),
		uintptr(unsafe.Pointer(&token)),
	)
	hasToken := int32(r1) >= 0

	// IGraphicsCaptureSession::StartCapture is slot 6.
	r1, _, _ = syscall.SyscallN(session.LpVtbl[6], uintptr(unsafe.Pointer(session)))
	if err := win32.ErrIfFailed(int32(r1)); err != nil {
		if hasToken {
			_, _, _ = syscall.SyscallN(framePool.LpVtbl[9], uintptr(unsafe.Pointer(framePool)), uintptr(token))
		}
		releaseWGCFrameArrivedHandler(handler)
		closeWinRTObject(session)
		session.Release()
		closeWinRTObject(framePool)
		framePool.Release()
		item.Release()
		winrtDev.Release()
		return nil, fmt.Errorf("StartCapture: %w", err)
	}

	return &wgcStream{
		pipeline:    pipeline,
		winrtDevice: winrtDev,
		item:        item,
		framePool:   framePool,
		session:     session,
		handler:     handler,
		eventToken:  token,
		hasToken:    hasToken,
		signal:      signal,
		poolW:       itemSize.Width,
		poolH:       itemSize.Height,
		startWall:   time.Now(),
	}, nil
}

func (s *wgcStream) tryNextFrame() (*wgcCapturedFrame, error) {
	if s.closed {
		return nil, errors.New("wgc stream closed")
	}
	var latest *com.IUnknown
	for range 3 {
		var frame *com.IUnknown
		// IDirect3D11CaptureFramePool::TryGetNextFrame is slot 7.
		r1, _, _ := syscall.SyscallN(s.framePool.LpVtbl[7], uintptr(unsafe.Pointer(s.framePool)), uintptr(unsafe.Pointer(&frame)))
		if err := win32.ErrIfFailed(int32(r1)); err != nil {
			if latest != nil {
				closeWinRTObject(latest)
				latest.Release()
			}
			return nil, err
		}
		if frame == nil {
			break
		}
		if latest != nil {
			closeWinRTObject(latest)
			latest.Release()
		}
		latest = frame
	}
	if latest == nil {
		return nil, errNoWGCFrame
	}

	// IDirect3D11CaptureFrame::get_ContentSize is slot 8.
	var contentSize wgcSizeInt32
	r1, _, _ := syscall.SyscallN(latest.LpVtbl[8], uintptr(unsafe.Pointer(latest)), uintptr(unsafe.Pointer(&contentSize)))
	if int32(r1) >= 0 && contentSize.Width >= 2 && contentSize.Height >= 2 &&
		(contentSize.Width != s.poolW || contentSize.Height != s.poolH) {
		s.poolW, s.poolH = contentSize.Width, contentSize.Height
		// IDirect3D11CaptureFramePool::Recreate is slot 6.
		_, _, _ = syscall.SyscallN(
			s.framePool.LpVtbl[6],
			uintptr(unsafe.Pointer(s.framePool)),
			uintptr(unsafe.Pointer(s.winrtDevice)),
			uintptr(directXPixelFormatB8G8R8A8UIntNormalized),
			2,
			packSizeInt32(s.poolW, s.poolH),
		)
	}

	// IDirect3D11CaptureFrame::get_SystemRelativeTime is slot 7 (TimeSpan in 100-ns units).
	var qpc100 int64
	r1, _, _ = syscall.SyscallN(latest.LpVtbl[7], uintptr(unsafe.Pointer(latest)), uintptr(unsafe.Pointer(&qpc100)))
	at := time.Now()
	if int32(r1) >= 0 && qpc100 > 0 {
		if s.firstQPC100 == 0 {
			s.firstQPC100 = qpc100
			s.startWall = at
		} else if qpc100 >= s.firstQPC100 {
			at = s.startWall.Add(time.Duration(qpc100-s.firstQPC100) * 100 * time.Nanosecond)
		}
	}

	// IDirect3D11CaptureFrame::get_Surface is slot 6.
	var surface *com.IUnknown
	r1, _, _ = syscall.SyscallN(latest.LpVtbl[6], uintptr(unsafe.Pointer(latest)), uintptr(unsafe.Pointer(&surface)))
	if err := win32.ErrIfFailed(int32(r1)); err != nil || surface == nil {
		closeWinRTObject(latest)
		latest.Release()
		return nil, fmt.Errorf("get_Surface: %w", err)
	}

	access, err := win32.QueryInterface[com.IUnknown](surface, &iidIDirect3DDxgiInterfaceAccess)
	if err != nil || access == nil {
		closeWinRTObject(surface)
		surface.Release()
		closeWinRTObject(latest)
		latest.Release()
		return nil, fmt.Errorf("IDirect3DDxgiInterfaceAccess: %w", err)
	}
	var texture *d3d11.ID3D11Texture2D
	// IDirect3DDxgiInterfaceAccess::GetInterface is slot 3.
	r1, _, _ = syscall.SyscallN(access.LpVtbl[3], uintptr(unsafe.Pointer(access)), uintptr(unsafe.Pointer(&d3d11.IID_ID3D11Texture2D)), uintptr(unsafe.Pointer(&texture)))
	access.Release()
	if err := win32.ErrIfFailed(int32(r1)); err != nil || texture == nil {
		closeWinRTObject(surface)
		surface.Release()
		closeWinRTObject(latest)
		latest.Release()
		return nil, fmt.Errorf("GetInterface ID3D11Texture2D: %w", err)
	}

	return &wgcCapturedFrame{
		frame:   latest,
		surface: surface,
		texture: texture,
		at:      at,
	}, nil
}

func (s *wgcStream) WaitFrame(ctx context.Context) (*wgcCapturedFrame, error) {
	for {
		frame, err := s.tryNextFrame()
		if !errors.Is(err, errNoWGCFrame) {
			return frame, err
		}
		select {
		case <-ctx.Done():
			return nil, errNoWGCFrame
		case <-s.signal:
		}
	}
}

func (s *wgcStream) Close() {
	if s == nil || s.closed {
		return
	}
	s.closed = true
	if s.framePool != nil && s.hasToken {
		// IDirect3D11CaptureFramePool::remove_FrameArrived is slot 9.
		_, _, _ = syscall.SyscallN(s.framePool.LpVtbl[9], uintptr(unsafe.Pointer(s.framePool)), uintptr(s.eventToken))
		s.hasToken = false
	}
	if s.session != nil {
		closeWinRTObject(s.session)
		s.session.Release()
		s.session = nil
	}
	if s.framePool != nil {
		closeWinRTObject(s.framePool)
		s.framePool.Release()
		s.framePool = nil
	}
	if s.handler != nil {
		releaseWGCFrameArrivedHandler(s.handler)
		s.handler = nil
	}
	if s.item != nil {
		s.item.Release()
		s.item = nil
	}
	if s.winrtDevice != nil {
		s.winrtDevice.Release()
		s.winrtDevice = nil
	}
}
