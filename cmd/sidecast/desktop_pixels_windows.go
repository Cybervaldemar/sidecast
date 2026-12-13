//go:build windows && wails

package main

import (
	"runtime"
	"sync"

	"github.com/go-mswin/screencapture"
	"github.com/thesyncim/govpx"
)

func newI420(width, height int) govpx.Image {
	uvWidth, uvHeight := (width+1)/2, (height+1)/2
	return govpx.Image{Width: width, Height: height, Y: make([]byte, width*height), U: make([]byte, uvWidth*uvHeight), V: make([]byte, uvWidth*uvHeight), YStride: width, UStride: uvWidth, VStride: uvWidth}
}

// Windows delivers BGRA; VP8 expects 4:2:0. Uses ITU-R BT.709 studio-range
// coefficients matching modern HD/QHD/4K browser playback.
func bgraToI420(frame screencapture.Frame, dst *govpx.Image) {
	w, h := dst.Width, dst.Height
	for y := 0; y < h; y += 2 {
		for x := 0; x < w; x += 2 {
			var r, g, b, count int
			for dy := 0; dy < 2 && y+dy < h; dy++ {
				for dx := 0; dx < 2 && x+dx < w; dx++ {
					offset := (y+dy)*frame.Stride + (x+dx)*4
					blue, green, red := int(frame.Pix[offset]), int(frame.Pix[offset+1]), int(frame.Pix[offset+2])
					dst.Y[(y+dy)*dst.YStride+x+dx] = byte(clampColor(((47*red+157*green+16*blue+128)>>8) + 16))
					r += red
					g += green
					b += blue
					count++
				}
			}
			r /= count
			g /= count
			b /= count
			uv := (y/2)*dst.UStride + x/2
			dst.U[uv] = byte(clampColor(((-26*r-87*g+112*b+128)>>8) + 128))
			dst.V[uv] = byte(clampColor(((112*r-102*g-10*b+128)>>8) + 128))
		}
	}
}

// bgraToNV12 converts captured BGRA pixels to ITU-R BT.709 NV12 for fallback
// CPU paths when GPU zero-copy is unavailable. Frames >= 720p are split across
// worker goroutines by even row bands.
func bgraToNV12(frame screencapture.Frame, dst []byte, width, height int) {
	workers := 1
	if width*height >= 1280*720 {
		workers = min(8, max(1, runtime.GOMAXPROCS(0)))
	}
	pairs := height / 2
	if workers <= 1 || pairs < workers*4 {
		bgraToNV12Band(frame, dst, width, height, 0, height)
		return
	}
	var wg sync.WaitGroup
	chunkPairs := (pairs + workers - 1) / workers
	for w := 0; w < workers; w++ {
		startY := w * chunkPairs * 2
		if startY >= height {
			break
		}
		endY := min(height, (w+1)*chunkPairs*2)
		wg.Add(1)
		go func(y0, y1 int) {
			defer wg.Done()
			bgraToNV12Band(frame, dst, width, height, y0, y1)
		}(startY, endY)
	}
	wg.Wait()
}

func bgraToNV12Band(frame screencapture.Frame, dst []byte, width, height, startY, endY int) {
	for y := startY; y < endY; y += 2 {
		top := frame.Pix[y*frame.Stride : y*frame.Stride+width*4]
		bottom := frame.Pix[(y+1)*frame.Stride : (y+1)*frame.Stride+width*4]
		yTop := dst[y*width : (y+1)*width]
		yBottom := dst[(y+1)*width : (y+2)*width]
		uv := dst[width*height+(y/2)*width : width*height+(y/2+1)*width]
		for x := 0; x < width; x += 2 {
			i := x * 4
			b0, g0, r0 := int(top[i]), int(top[i+1]), int(top[i+2])
			b1, g1, r1 := int(top[i+4]), int(top[i+5]), int(top[i+6])
			b2, g2, r2 := int(bottom[i]), int(bottom[i+1]), int(bottom[i+2])
			b3, g3, r3 := int(bottom[i+4]), int(bottom[i+5]), int(bottom[i+6])
			yTop[x] = byte(clampColor(((47*r0 + 157*g0 + 16*b0 + 128) >> 8) + 16))
			yTop[x+1] = byte(clampColor(((47*r1 + 157*g1 + 16*b1 + 128) >> 8) + 16))
			yBottom[x] = byte(clampColor(((47*r2 + 157*g2 + 16*b2 + 128) >> 8) + 16))
			yBottom[x+1] = byte(clampColor(((47*r3 + 157*g3 + 16*b3 + 128) >> 8) + 16))
			red := (r0 + r1 + r2 + r3) >> 2
			green := (g0 + g1 + g2 + g3) >> 2
			blue := (b0 + b1 + b2 + b3) >> 2
			uv[x] = byte(clampColor(((-26*red - 87*green + 112*blue + 128) >> 8) + 128))
			uv[x+1] = byte(clampColor(((112*red - 102*green - 10*blue + 128) >> 8) + 128))
		}
	}
}

func clampColor(value int) int {
	if value < 0 {
		return 0
	}
	if value > 255 {
		return 255
	}
	return value
}
