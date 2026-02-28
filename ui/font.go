package ui

import (
	"image"
	"image/color"
	"image/draw"

	"golang.org/x/image/font"
	"golang.org/x/image/font/gofont/gomono"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

// FontMetrics holds computed metrics for the loaded font face.
type FontMetrics struct {
	CharWidth int // Width of a single character (monospace)
	Height    int // Total line height (ascent + descent)
	Ascent    int // Pixels above baseline
}

// TextRenderer renders text into BGRA pixel buffers using an embedded
// monospace TTF font (Go Mono).
type TextRenderer struct {
	face    font.Face
	metrics FontMetrics
	scratch *image.RGBA // reusable scratch buffer
}

// parsedFont is the parsed Go Mono font, shared across all renderers.
var parsedFont *opentype.Font

func init() {
	var err error
	parsedFont, err = opentype.Parse(gomono.TTF)
	if err != nil {
		panic("ui: failed to parse Go Mono TTF: " + err.Error())
	}
}

// NewTextRenderer creates a TextRenderer at the given pixel size.
func NewTextRenderer(sizePx int) *TextRenderer {
	face, err := opentype.NewFace(parsedFont, &opentype.FaceOptions{
		Size:    float64(sizePx),
		DPI:     72,
		Hinting: font.HintingFull,
	})
	if err != nil {
		panic("ui: failed to create font face: " + err.Error())
	}

	// Compute metrics from the face.
	fm := face.Metrics()
	ascent := fm.Ascent.Ceil()
	descent := fm.Descent.Ceil()
	height := ascent + descent

	// Measure a reference character for the monospace advance width.
	adv, ok := face.GlyphAdvance('M')
	charWidth := adv.Ceil()
	if !ok || charWidth <= 0 {
		charWidth = sizePx / 2 // fallback
	}

	return &TextRenderer{
		face: face,
		metrics: FontMetrics{
			CharWidth: charWidth,
			Height:    height,
			Ascent:    ascent,
		},
	}
}

// Metrics returns the font metrics for layout calculations.
func (tr *TextRenderer) Metrics() FontMetrics {
	return tr.metrics
}

// DrawText renders text into a BGRA pixel buffer.
//
// dst is the raw BGRA pixel data, stride is the byte width of one row
// (bufferWidth * 4). x, y is the top-left corner of the text line
// (not baseline). color is 0x00RRGGBB (the color's alpha channel is ignored;
// glyph alpha from the font rasterizer is used for anti-aliased blending).
func (tr *TextRenderer) DrawText(dst []byte, stride, x, y int, text string, color uint32) {
	if len(text) == 0 {
		return
	}

	// Compute dimensions of the rendered text.
	textW := len(text) * tr.metrics.CharWidth
	textH := tr.metrics.Height
	if textW <= 0 || textH <= 0 {
		return
	}

	// Grow or allocate the scratch buffer as needed.
	if tr.scratch == nil || tr.scratch.Bounds().Dx() < textW || tr.scratch.Bounds().Dy() < textH {
		tr.scratch = image.NewRGBA(image.Rect(0, 0, textW, textH))
	}
	// Clear the region we'll use.
	usedRect := image.Rect(0, 0, textW, textH)
	draw.Draw(tr.scratch, usedRect, image.Transparent, image.Point{}, draw.Src)

	// Draw with font.Drawer into the scratch RGBA buffer.
	d := &font.Drawer{
		Dst:  tr.scratch,
		Src:  rgbToColor(color),
		Face: tr.face,
		Dot:  fixed.P(0, tr.metrics.Ascent),
	}
	d.DrawString(text)

	// Composite scratch into dst with R/B swap (RGBA -> BGRA).
	cr := byte((color >> 16) & 0xFF)
	cg := byte((color >> 8) & 0xFF)
	cb := byte(color & 0xFF)

	for dy := 0; dy < textH; dy++ {
		dstY := y + dy
		if dstY < 0 {
			continue
		}
		dstRowOff := dstY * stride
		if dstRowOff+x*4 >= len(dst) {
			break
		}

		srcRowOff := dy * tr.scratch.Stride
		for dx := 0; dx < textW; dx++ {
			srcIdx := srcRowOff + dx*4
			a := tr.scratch.Pix[srcIdx+3]
			if a == 0 {
				continue
			}

			dstX := x + dx
			if dstX < 0 || dstX*4+3 >= stride {
				continue
			}
			dstIdx := dstRowOff + dstX*4
			if dstIdx+3 >= len(dst) {
				continue
			}

			if a == 0xFF {
				// Fully opaque: write text color directly (BGRA order).
				dst[dstIdx] = cb
				dst[dstIdx+1] = cg
				dst[dstIdx+2] = cr
				dst[dstIdx+3] = 0xFF
			} else {
				// Sub-pixel / anti-aliased: alpha blend text color
				// over existing background.
				alpha := uint32(a)
				inv := 255 - alpha
				dst[dstIdx] = uint8((uint32(cb)*alpha + uint32(dst[dstIdx])*inv + 127) / 255)
				dst[dstIdx+1] = uint8((uint32(cg)*alpha + uint32(dst[dstIdx+1])*inv + 127) / 255)
				dst[dstIdx+2] = uint8((uint32(cr)*alpha + uint32(dst[dstIdx+2])*inv + 127) / 255)
				dst[dstIdx+3] = 0xFF // stays opaque: compositing onto an opaque background
			}
		}
	}
}

// rgbToColor converts 0x00RRGGBB to an *image.Uniform source for font.Drawer.
func rgbToColor(c uint32) *image.Uniform {
	return image.NewUniform(color.RGBA{
		R: uint8((c >> 16) & 0xFF),
		G: uint8((c >> 8) & 0xFF),
		B: uint8(c & 0xFF),
		A: 0xFF,
	})
}
