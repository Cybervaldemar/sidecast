//go:build windows && wails

package main

import (
	"fmt"
	"unsafe"

	"github.com/deploymenttheory/go-bindings-win32/bindings/runtime/win32"
	"github.com/deploymenttheory/go-bindings-win32/bindings/win32/foundation"
	d3d "github.com/deploymenttheory/go-bindings-win32/bindings/win32/graphics/direct3d"
	d3d11 "github.com/deploymenttheory/go-bindings-win32/bindings/win32/graphics/direct3d11"
	dxgi "github.com/deploymenttheory/go-bindings-win32/bindings/win32/graphics/dxgi"
	dxgicommon "github.com/deploymenttheory/go-bindings-win32/bindings/win32/graphics/dxgi/common"
	mf "github.com/deploymenttheory/go-bindings-win32/bindings/win32/media/mediafoundation"
	com "github.com/deploymenttheory/go-bindings-win32/bindings/win32/system/com"
)

const gpuNV12PoolSize = 4

// d3d11VideoPipeline owns the shared D3D11 device, MF DXGI device manager, and
// hardware VideoProcessor that converts captured BGRA GPU textures (including
// dynamically resized window textures) into BT.709 NV12 GPU samples without
// copying pixels through system RAM.
type d3d11VideoPipeline struct {
	device        *d3d11.ID3D11Device
	context       *d3d11.ID3D11DeviceContext
	multithread   *d3d11.ID3D11Multithread
	videoDevice   *d3d11.ID3D11VideoDevice
	videoContext  *d3d11.ID3D11VideoContext
	dxgiManager   *mf.IMFDXGIDeviceManager
	resetToken    uint32
	outW, outH    uint32
	fps           uint32
	inW, inH      uint32
	enumerator    *d3d11.ID3D11VideoProcessorEnumerator
	processor     *d3d11.ID3D11VideoProcessor
	inputCopyTex  *d3d11.ID3D11Texture2D
	inputCopyView *d3d11.ID3D11VideoProcessorInputView
	outputTex     [gpuNV12PoolSize]*d3d11.ID3D11Texture2D
	outputViews   [gpuNV12PoolSize]*d3d11.ID3D11VideoProcessorOutputView
	nextSlot      int
}

func newD3D11VideoPipeline(outWidth, outHeight, fps int) (*d3d11VideoPipeline, error) {
	if outWidth <= 0 || outHeight <= 0 || outWidth%2 != 0 || outHeight%2 != 0 {
		return nil, fmt.Errorf("invalid D3D11 output dimensions %dx%d", outWidth, outHeight)
	}
	flags := d3d11.D3D11_CREATE_DEVICE_BGRA_SUPPORT | d3d11.D3D11_CREATE_DEVICE_VIDEO_SUPPORT
	levels := []d3d.D3D_FEATURE_LEVEL{
		d3d.D3D_FEATURE_LEVEL_11_1,
		d3d.D3D_FEATURE_LEVEL_11_0,
		d3d.D3D_FEATURE_LEVEL_10_1,
		d3d.D3D_FEATURE_LEVEL_10_0,
	}
	var device *d3d11.ID3D11Device
	var context *d3d11.ID3D11DeviceContext
	var selected d3d.D3D_FEATURE_LEVEL
	if err := d3d11.D3D11CreateDevice(nil, d3d.D3D_DRIVER_TYPE_HARDWARE, 0, flags, levels, d3d11.D3D11_SDK_VERSION, &device, &selected, &context); err != nil {
		// Retry without VIDEO_SUPPORT flag on drivers that expose ID3D11VideoDevice by default.
		flags = d3d11.D3D11_CREATE_DEVICE_BGRA_SUPPORT
		if retryErr := d3d11.D3D11CreateDevice(nil, d3d.D3D_DRIVER_TYPE_HARDWARE, 0, flags, levels, d3d11.D3D11_SDK_VERSION, &device, &selected, &context); retryErr != nil {
			return nil, fmt.Errorf("D3D11CreateDevice: %w", err)
		}
	}

	p := &d3d11VideoPipeline{
		device:  device,
		context: context,
		outW:    uint32(outWidth),
		outH:    uint32(outHeight),
		fps:     uint32(max(1, fps)),
	}

	if mt, err := win32.QueryInterface[d3d11.ID3D11Multithread](device, &d3d11.IID_ID3D11Multithread); err == nil {
		mt.SetMultithreadProtected(true)
		p.multithread = mt
	}

	videoDevice, err := win32.QueryInterface[d3d11.ID3D11VideoDevice](device, &d3d11.IID_ID3D11VideoDevice)
	if err != nil {
		p.Close()
		return nil, fmt.Errorf("ID3D11VideoDevice: %w", err)
	}
	p.videoDevice = videoDevice

	videoContext, err := win32.QueryInterface[d3d11.ID3D11VideoContext](context, &d3d11.IID_ID3D11VideoContext)
	if err != nil {
		p.Close()
		return nil, fmt.Errorf("ID3D11VideoContext: %w", err)
	}
	p.videoContext = videoContext

	var token uint32
	var manager *mf.IMFDXGIDeviceManager
	if err := mf.MFCreateDXGIDeviceManager(&token, &manager); err != nil {
		p.Close()
		return nil, fmt.Errorf("MFCreateDXGIDeviceManager: %w", err)
	}
	p.dxgiManager = manager
	p.resetToken = token
	if err := manager.ResetDevice((*com.IUnknown)(unsafe.Pointer(device)), token); err != nil {
		p.Close()
		return nil, fmt.Errorf("IMFDXGIDeviceManager.ResetDevice: %w", err)
	}

	for i := range p.outputTex {
		desc := d3d11.D3D11_TEXTURE2D_DESC{
			Width:      p.outW,
			Height:     p.outH,
			MipLevels:  1,
			ArraySize:  1,
			Format:     dxgicommon.DXGI_FORMAT_NV12,
			SampleDesc: dxgicommon.DXGI_SAMPLE_DESC{Count: 1, Quality: 0},
			Usage:      d3d11.D3D11_USAGE_DEFAULT,
			BindFlags:  uint32(d3d11.D3D11_BIND_RENDER_TARGET | d3d11.D3D11_BIND_SHADER_RESOURCE),
		}
		var tex *d3d11.ID3D11Texture2D
		if err := device.CreateTexture2D(&desc, nil, &tex); err != nil {
			desc.BindFlags = uint32(d3d11.D3D11_BIND_RENDER_TARGET)
			if err = device.CreateTexture2D(&desc, nil, &tex); err != nil {
				p.Close()
				return nil, fmt.Errorf("create NV12 GPU surface: %w", err)
			}
		}
		p.outputTex[i] = tex
	}

	if err := p.ensureProcessor(p.outW, p.outH); err != nil {
		p.Close()
		return nil, err
	}
	return p, nil
}

func (p *d3d11VideoPipeline) dxgiDevice() (*dxgi.IDXGIDevice, error) {
	return win32.QueryInterface[dxgi.IDXGIDevice](p.device, &dxgi.IID_IDXGIDevice)
}

func (p *d3d11VideoPipeline) releaseProcessorViews() {
	for i, view := range p.outputViews {
		if view != nil {
			view.Release()
			p.outputViews[i] = nil
		}
	}
	if p.inputCopyView != nil {
		p.inputCopyView.Release()
		p.inputCopyView = nil
	}
	if p.inputCopyTex != nil {
		p.inputCopyTex.Release()
		p.inputCopyTex = nil
	}
	if p.processor != nil {
		p.processor.Release()
		p.processor = nil
	}
	if p.enumerator != nil {
		p.enumerator.Release()
		p.enumerator = nil
	}
}

func (p *d3d11VideoPipeline) ensureProcessor(inW, inH uint32) error {
	if inW == 0 || inH == 0 {
		return fmt.Errorf("empty input texture %dx%d", inW, inH)
	}
	if p.processor != nil && p.inW == inW && p.inH == inH {
		return nil
	}
	p.releaseProcessorViews()

	content := d3d11.D3D11_VIDEO_PROCESSOR_CONTENT_DESC{
		InputFrameFormat: d3d11.D3D11_VIDEO_FRAME_FORMAT_PROGRESSIVE,
		InputFrameRate:   dxgicommon.DXGI_RATIONAL{Numerator: p.fps, Denominator: 1},
		InputWidth:       inW,
		InputHeight:      inH,
		OutputFrameRate:  dxgicommon.DXGI_RATIONAL{Numerator: p.fps, Denominator: 1},
		OutputWidth:      p.outW,
		OutputHeight:     p.outH,
		Usage:            d3d11.D3D11_VIDEO_USAGE_OPTIMAL_SPEED,
	}
	var enum *d3d11.ID3D11VideoProcessorEnumerator
	if err := p.videoDevice.CreateVideoProcessorEnumerator(&content, &enum); err != nil {
		return fmt.Errorf("CreateVideoProcessorEnumerator: %w", err)
	}
	p.enumerator = enum

	var proc *d3d11.ID3D11VideoProcessor
	if err := p.videoDevice.CreateVideoProcessor(enum, 0, &proc); err != nil {
		return fmt.Errorf("CreateVideoProcessor: %w", err)
	}
	p.processor = proc

	for i, tex := range p.outputTex {
		outDesc := d3d11.D3D11_VIDEO_PROCESSOR_OUTPUT_VIEW_DESC{
			ViewDimension: d3d11.D3D11_VPOV_DIMENSION_TEXTURE2D,
		}
		var outView *d3d11.ID3D11VideoProcessorOutputView
		if err := p.videoDevice.CreateVideoProcessorOutputView((*d3d11.ID3D11Resource)(unsafe.Pointer(tex)), enum, &outDesc, &outView); err != nil {
			return fmt.Errorf("CreateVideoProcessorOutputView: %w", err)
		}
		p.outputViews[i] = outView
	}

	inTexDesc := d3d11.D3D11_TEXTURE2D_DESC{
		Width:      inW,
		Height:     inH,
		MipLevels:  1,
		ArraySize:  1,
		Format:     dxgicommon.DXGI_FORMAT_B8G8R8A8_UNORM,
		SampleDesc: dxgicommon.DXGI_SAMPLE_DESC{Count: 1, Quality: 0},
		Usage:      d3d11.D3D11_USAGE_DEFAULT,
		BindFlags:  uint32(d3d11.D3D11_BIND_RENDER_TARGET | d3d11.D3D11_BIND_SHADER_RESOURCE),
	}
	var copyTex *d3d11.ID3D11Texture2D
	if err := p.device.CreateTexture2D(&inTexDesc, nil, &copyTex); err != nil {
		return fmt.Errorf("create BGRA input GPU surface: %w", err)
	}
	p.inputCopyTex = copyTex

	inViewDesc := d3d11.D3D11_VIDEO_PROCESSOR_INPUT_VIEW_DESC{
		ViewDimension: d3d11.D3D11_VPIV_DIMENSION_TEXTURE2D,
	}
	var inView *d3d11.ID3D11VideoProcessorInputView
	if err := p.videoDevice.CreateVideoProcessorInputView((*d3d11.ID3D11Resource)(unsafe.Pointer(copyTex)), enum, &inViewDesc, &inView); err != nil {
		return fmt.Errorf("CreateVideoProcessorInputView: %w", err)
	}
	p.inputCopyView = inView

	// Configure BT.709 color conversion: full-range sRGB/BGRA input -> studio-range BT.709 NV12 output.
	// Bitfield layout: Usage(bit 0)=0, RGB_Range(bit 1)=0 (Full), YCbCr_Matrix(bit 2)=1 (BT.709), Nominal_Range(bits 4..5).
	inCS := d3d11.D3D11_VIDEO_PROCESSOR_COLOR_SPACE{Bitfield: (1 << 2) | (2 << 4)}
	outCS := d3d11.D3D11_VIDEO_PROCESSOR_COLOR_SPACE{Bitfield: (1 << 2) | (1 << 4)}
	p.videoContext.VideoProcessorSetStreamColorSpace(proc, 0, &inCS)
	p.videoContext.VideoProcessorSetOutputColorSpace(proc, &outCS)
	p.videoContext.VideoProcessorSetStreamAutoProcessingMode(proc, 0, false)

	targetRect := foundation.RECT{Left: 0, Top: 0, Right: int32(p.outW), Bottom: int32(p.outH)}
	p.videoContext.VideoProcessorSetOutputTargetRect(proc, true, &targetRect)
	srcRect := foundation.RECT{Left: 0, Top: 0, Right: int32(inW), Bottom: int32(inH)}
	p.videoContext.VideoProcessorSetStreamSourceRect(proc, 0, true, &srcRect)
	dstRect := fitAspectRect(int(inW), int(inH), int(p.outW), int(p.outH))
	p.videoContext.VideoProcessorSetStreamDestRect(proc, 0, true, &dstRect)

	p.inW, p.inH = inW, inH
	return nil
}

func fitAspectRect(srcW, srcH, dstW, dstH int) foundation.RECT {
	if srcW <= 0 || srcH <= 0 || (srcW == dstW && srcH == dstH) {
		return foundation.RECT{Left: 0, Top: 0, Right: int32(dstW), Bottom: int32(dstH)}
	}
	w := dstW
	h := srcH * dstW / srcW
	if h > dstH {
		h = dstH
		w = srcW * dstH / srcH
	}
	w = max(2, w&^1)
	h = max(2, h&^1)
	left := ((dstW - w) / 2) &^ 1
	top := ((dstH - h) / 2) &^ 1
	return foundation.RECT{
		Left:   int32(left),
		Top:    int32(top),
		Right:  int32(left + w),
		Bottom: int32(top + h),
	}
}

// ConvertToNV12Sample converts a GPU BGRA texture into an NV12 IMFSample backed
// directly by a DXGI surface buffer, keeping the frame in VRAM end-to-end.
func (p *d3d11VideoPipeline) ConvertToNV12Sample(src *d3d11.ID3D11Texture2D, sampleTime100ns, duration100ns int64) (*mf.IMFSample, error) {
	if p.multithread != nil {
		p.multithread.Enter()
		defer p.multithread.Leave()
	}
	var desc d3d11.D3D11_TEXTURE2D_DESC
	src.GetDesc(&desc)
	if desc.Format != dxgicommon.DXGI_FORMAT_B8G8R8A8_UNORM {
		return nil, fmt.Errorf("unexpected capture texture format %d", desc.Format)
	}
	if err := p.ensureProcessor(desc.Width, desc.Height); err != nil {
		return nil, err
	}

	p.context.CopyResource(
		(*d3d11.ID3D11Resource)(unsafe.Pointer(p.inputCopyTex)),
		(*d3d11.ID3D11Resource)(unsafe.Pointer(src)),
	)

	slot := p.nextSlot
	p.nextSlot = (p.nextSlot + 1) % len(p.outputTex)

	stream := []d3d11.D3D11_VIDEO_PROCESSOR_STREAM{{
		Enable:        1,
		PInputSurface: p.inputCopyView,
	}}
	if err := p.videoContext.VideoProcessorBlt(p.processor, p.outputViews[slot], 0, stream); err != nil {
		return nil, fmt.Errorf("VideoProcessorBlt: %w", err)
	}

	var mediaBuffer *mf.IMFMediaBuffer
	if err := mf.MFCreateDXGISurfaceBuffer(&d3d11.IID_ID3D11Texture2D, (*com.IUnknown)(unsafe.Pointer(p.outputTex[slot])), 0, false, &mediaBuffer); err != nil {
		return nil, fmt.Errorf("MFCreateDXGISurfaceBuffer: %w", err)
	}
	defer mediaBuffer.Release()

	if twoD, err := win32.QueryInterface[mf.IMF2DBuffer](mediaBuffer, &mf.IID_IMF2DBuffer); err == nil {
		var length uint32
		if twoD.GetContiguousLength(&length) == nil && length > 0 {
			_ = mediaBuffer.SetCurrentLength(length)
		}
		twoD.Release()
	}

	var sample *mf.IMFSample
	if err := mf.MFCreateSample(&sample); err != nil {
		return nil, err
	}
	if err := sample.AddBuffer(mediaBuffer); err != nil {
		sample.Release()
		return nil, err
	}
	if err := sample.SetSampleTime(sampleTime100ns); err != nil {
		sample.Release()
		return nil, err
	}
	if err := sample.SetSampleDuration(duration100ns); err != nil {
		sample.Release()
		return nil, err
	}
	return sample, nil
}

func (p *d3d11VideoPipeline) Close() {
	if p == nil {
		return
	}
	p.releaseProcessorViews()
	for i, tex := range p.outputTex {
		if tex != nil {
			tex.Release()
			p.outputTex[i] = nil
		}
	}
	if p.dxgiManager != nil {
		p.dxgiManager.Release()
		p.dxgiManager = nil
	}
	if p.videoContext != nil {
		p.videoContext.Release()
		p.videoContext = nil
	}
	if p.videoDevice != nil {
		p.videoDevice.Release()
		p.videoDevice = nil
	}
	if p.multithread != nil {
		p.multithread.Release()
		p.multithread = nil
	}
	if p.context != nil {
		p.context.Release()
		p.context = nil
	}
	if p.device != nil {
		p.device.Release()
		p.device = nil
	}
}
