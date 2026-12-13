//go:build windows && wails

package main

import (
	"bytes"
	"testing"
	"time"

	"github.com/go-mswin/screencapture"
	"github.com/thesyncim/govpx"
)

func TestNativeFrameConvertsAndEncodes(t *testing.T) {
	width, height, stride := 16, 16, 16*4+8
	pixels := make([]byte, height*stride)
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			i := y*stride + x*4
			pixels[i], pixels[i+1], pixels[i+2] = byte(x*10), byte(y*10), 180
		}
	}
	frame := screencapture.Frame{Pix: pixels, Width: width, Height: height, Stride: stride, At: time.Now()}
	converted := newI420(width, height)
	bgraToI420(frame, &converted)
	if converted.Y[0] == converted.Y[width*height-1] {
		t.Fatal("conversion ignored pixel rows")
	}
	encoder, err := govpx.NewVP8Encoder(govpx.EncoderOptions{Width: width, Height: height, FPS: 60, TargetBitrateKbps: 1000, Deadline: govpx.DeadlineRealtime})
	if err != nil {
		t.Fatal(err)
	}
	defer encoder.Close()
	encoded, err := encoder.EncodeInto(make([]byte, 64*1024), converted, 0, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded.Data) == 0 || !encoded.KeyFrame {
		t.Fatal("first native frame did not encode as a keyframe")
	}
}

func TestBGRAtoNV12ColorsAndStride(t *testing.T) {
	const width, height, stride = 4, 2, 20
	pixels := make([]byte, height*stride)
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			i := y*stride + x*4
			if x < 2 {
				pixels[i+2] = 255 // red
			} else {
				pixels[i] = 255 // blue
			}
		}
	}
	frame := screencapture.Frame{Pix: pixels, Width: width, Height: height, Stride: stride}
	dst := make([]byte, width*height*3/2)
	bgraToNV12(frame, dst, width, height)
	// Expected BT.709 studio-range NV12 values for pure red (x<2) and pure blue (x>=2).
	want := []byte{63, 63, 32, 32, 63, 63, 32, 32, 102, 240, 240, 118}
	if !bytes.Equal(dst, want) {
		t.Fatalf("NV12 BT.709 colors or stride: got %v, want %v", dst, want)
	}
}

func BenchmarkBGRAtoNV121440p(b *testing.B) {
	const width, height = 2560, 1440
	frame := screencapture.Frame{Pix: make([]byte, width*height*4), Width: width, Height: height, Stride: width * 4}
	dst := make([]byte, width*height*3/2)
	b.SetBytes(int64(len(frame.Pix)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		bgraToNV12(frame, dst, width, height)
	}
}
