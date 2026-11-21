//go:build windows && wails

package main

import (
	"github.com/go-mswin/screencapture"
	"github.com/thesyncim/govpx"
)

func newI420(width, height int) govpx.Image {
	uvWidth, uvHeight := (width+1)/2, (height+1)/2
	return govpx.Image{Width: width, Height: height, Y: make([]byte, width*height), U: make([]byte, uvWidth*uvHeight), V: make([]byte, uvWidth*uvHeight), YStride: width, UStride: uvWidth, VStride: uvWidth}
}

// Windows delivers BGRA; VP8 expects 4:2:0. Keep the buffers allocated for
// the entire stream and honor the DXGI row pitch on every frame.
func bgraToI420(frame screencapture.Frame, dst *govpx.Image) {
	w, h := dst.Width, dst.Height
	for y := 0; y < h; y += 2 {
		for x := 0; x < w; x += 2 {
			var r, g, b, count int
			for dy := 0; dy < 2 && y+dy < h; dy++ {
				for dx := 0; dx < 2 && x+dx < w; dx++ {
					offset := (y+dy)*frame.Stride + (x+dx)*4
					blue, green, red := int(frame.Pix[offset]), int(frame.Pix[offset+1]), int(frame.Pix[offset+2])
					dst.Y[(y+dy)*dst.YStride+x+dx] = byte((66*red+129*green+25*blue+128)/256 + 16)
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
			dst.U[uv] = byte(clampColor((-38*r-74*g+112*b+128)/256 + 128))
			dst.V[uv] = byte(clampColor((112*r-94*g-18*b+128)/256 + 128))
		}
	}
}

// bgraToNV12 converts the captured pixels to the format accepted by Windows
// hardware H.264 encoders. Y is followed by interleaved U/V chroma samples.
func bgraToNV12(frame screencapture.Frame, dst []byte, width, height int) {
	for y := 0; y < height; y += 2 {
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
			yTop[x] = byte(clampColor((66*r0+129*g0+25*b0+128)/256 + 16))
			yTop[x+1] = byte(clampColor((66*r1+129*g1+25*b1+128)/256 + 16))
			yBottom[x] = byte(clampColor((66*r2+129*g2+25*b2+128)/256 + 16))
			yBottom[x+1] = byte(clampColor((66*r3+129*g3+25*b3+128)/256 + 16))
			red := (r0 + r1 + r2 + r3) / 4
			green := (g0 + g1 + g2 + g3) / 4
			blue := (b0 + b1 + b2 + b3) / 4
			uv[x] = byte(clampColor((-38*red-74*green+112*blue+128)/256 + 128))
			uv[x+1] = byte(clampColor((112*red-94*green-18*blue+128)/256 + 128))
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
