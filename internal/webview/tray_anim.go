// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package webview

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/png"
	"math"
)

const (
	trayAnimHoldMS     = 1800
	trayAnimFadeStepMS = 65
	trayAnimFadeSteps  = 7
)

//go:embed tray-m-16.png
var trayFrameM16 []byte

//go:embed tray-d-16.png
var trayFrameD16 []byte

//go:embed tray-x-16.png
var trayFrameX16 []byte

//go:embed tray-m-32.png
var trayFrameM32 []byte

//go:embed tray-d-32.png
var trayFrameD32 []byte

//go:embed tray-x-32.png
var trayFrameX32 []byte

type trayAnimation struct {
	width    int
	height   int
	bgra     []byte
	delaysMS []uint32
}

func (a trayAnimation) frameCount() int {
	return len(a.delaysMS)
}

func (a trayAnimation) frameBytes() int {
	return a.width * a.height * 4
}

func (a trayAnimation) frameBGRA(index int) []byte {
	stride := a.frameBytes()
	start := index * stride
	return a.bgra[start : start+stride]
}

// buildTrayAnimationFrames decodes the embedded M/D/X keyframes for the host's
// small-icon size and expands them into a looping cosine-eased crossfade
// sequence in top-down BGRA format.
func buildTrayAnimationFrames(preferredSize int) (trayAnimation, error) {
	if preferredSize <= 16 {
		return buildTrayAnimationFromPNGs([][]byte{trayFrameM16, trayFrameD16, trayFrameX16})
	}
	return buildTrayAnimationFromPNGs([][]byte{trayFrameM32, trayFrameD32, trayFrameX32})
}

func buildTrayAnimationFromPNGs(sources [][]byte) (trayAnimation, error) {
	if len(sources) == 0 {
		return trayAnimation{}, errors.New("tray animation requires at least one keyframe")
	}
	keyframes := make([]*image.NRGBA, len(sources))
	var width, height int
	for i, raw := range sources {
		img, err := decodeTrayPNG(raw)
		if err != nil {
			return trayAnimation{}, fmt.Errorf("decode tray keyframe %d: %w", i, err)
		}
		b := img.Bounds()
		if b.Dx() <= 0 || b.Dy() <= 0 {
			return trayAnimation{}, fmt.Errorf("tray keyframe %d has empty bounds", i)
		}
		if i == 0 {
			width, height = b.Dx(), b.Dy()
		} else if b.Dx() != width || b.Dy() != height {
			return trayAnimation{}, fmt.Errorf("tray keyframe %d size %dx%d does not match %dx%d", i, b.Dx(), b.Dy(), width, height)
		}
		keyframes[i] = img
	}

	perGlyph := 1
	if len(keyframes) > 1 {
		perGlyph += trayAnimFadeSteps
	}
	totalFrames := len(keyframes) * perGlyph
	frameBytes := width * height * 4
	out := trayAnimation{
		width:    width,
		height:   height,
		bgra:     make([]byte, totalFrames*frameBytes),
		delaysMS: make([]uint32, 0, totalFrames),
	}

	frameIndex := 0
	for i, current := range keyframes {
		writeOffset := frameIndex * frameBytes
		blendNRGBAToBGRA(out.bgra[writeOffset:writeOffset+frameBytes], current, current, 0)
		out.delaysMS = append(out.delaysMS, trayAnimHoldMS)
		frameIndex++

		if len(keyframes) == 1 {
			continue
		}
		next := keyframes[(i+1)%len(keyframes)]
		for step := 1; step <= trayAnimFadeSteps; step++ {
			t := float64(step) / float64(trayAnimFadeSteps+1)
			weight := 0.5 * (1.0 - math.Cos(math.Pi*t))
			writeOffset = frameIndex * frameBytes
			blendNRGBAToBGRA(out.bgra[writeOffset:writeOffset+frameBytes], current, next, weight)
			out.delaysMS = append(out.delaysMS, trayAnimFadeStepMS)
			frameIndex++
		}
	}
	return out, nil
}

func decodeTrayPNG(raw []byte) (*image.NRGBA, error) {
	decoded, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	bounds := decoded.Bounds()
	if nrgba, ok := decoded.(*image.NRGBA); ok && bounds.Min.X == 0 && bounds.Min.Y == 0 {
		return nrgba, nil
	}
	dst := image.NewNRGBA(image.Rect(0, 0, bounds.Dx(), bounds.Dy()))
	draw.Draw(dst, dst.Bounds(), decoded, bounds.Min, draw.Src)
	return dst, nil
}

func blendNRGBAToBGRA(dst []byte, a, b *image.NRGBA, weight float64) {
	if weight < 0 {
		weight = 0
	} else if weight > 1 {
		weight = 1
	}
	inv := 1.0 - weight
	w := a.Bounds().Dx()
	h := a.Bounds().Dy()
	for y := 0; y < h; y++ {
		aRow := y * a.Stride
		bRow := y * b.Stride
		dRow := y * w * 4
		for x := 0; x < w; x++ {
			ao := aRow + x*4
			bo := bRow + x*4
			do := dRow + x*4
			if weight == 0 {
				dst[do+0] = a.Pix[ao+2]
				dst[do+1] = a.Pix[ao+1]
				dst[do+2] = a.Pix[ao+0]
				dst[do+3] = a.Pix[ao+3]
				continue
			}
			if weight == 1 {
				dst[do+0] = b.Pix[bo+2]
				dst[do+1] = b.Pix[bo+1]
				dst[do+2] = b.Pix[bo+0]
				dst[do+3] = b.Pix[bo+3]
				continue
			}
			af0 := float64(a.Pix[ao+3])
			af1 := float64(b.Pix[bo+3])
			outA := af0*inv + af1*weight
			if outA <= 0 {
				dst[do+0], dst[do+1], dst[do+2], dst[do+3] = 0, 0, 0, 0
				continue
			}
			outR := (float64(a.Pix[ao+0])*af0*inv + float64(b.Pix[bo+0])*af1*weight) / outA
			outG := (float64(a.Pix[ao+1])*af0*inv + float64(b.Pix[bo+1])*af1*weight) / outA
			outB := (float64(a.Pix[ao+2])*af0*inv + float64(b.Pix[bo+2])*af1*weight) / outA
			dst[do+0] = clampByte(outB)
			dst[do+1] = clampByte(outG)
			dst[do+2] = clampByte(outR)
			dst[do+3] = clampByte(outA)
		}
	}
}

func clampByte(v float64) byte {
	rounded := math.Round(v)
	if rounded <= 0 {
		return 0
	}
	if rounded >= 255 {
		return 255
	}
	return byte(rounded)
}
