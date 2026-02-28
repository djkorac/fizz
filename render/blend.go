package render

import (
	"image"

	"fizz/types"
)

// Pixel and alpha-blending constants.
const (
	BytesPerPixel = 4        // Bytes per BGRA/RGBA pixel
	AlphaOpaque   = 255      // Fully opaque alpha value
	RGBMask       = 0xFFFFFF // Mask for 24-bit RGB

	AlphaRound = 127 // Rounding bias for alpha blending (AlphaOpaque / 2)
)

// BlendOverlay composites the overlay pixel at position (dx, dy) relative to
// the overlay origin (ovX, ovY) onto the given r, g, b, a values.
func BlendOverlay(r, g, b, a uint32, overlay *image.RGBA, dx, dy, ovX, ovY int) (uint32, uint32, uint32, uint32) {
	if overlay == nil {
		return r, g, b, a
	}
	odx := dx - ovX
	ody := dy - ovY
	if odx < 0 || ody < 0 {
		return r, g, b, a
	}
	obounds := overlay.Bounds()
	if odx >= obounds.Dx() || ody >= obounds.Dy() {
		return r, g, b, a
	}
	oIdx := (obounds.Min.Y+ody)*overlay.Stride + (obounds.Min.X+odx)*BytesPerPixel
	alpha := uint32(overlay.Pix[oIdx+3])
	if alpha == 0 {
		return r, g, b, a
	}
	// Porter-Duff "over" for premultiplied-alpha source:
	//   out = src_premul + dst * (1 - src_alpha) / 255
	invAlpha := AlphaOpaque - alpha
	r = uint32(overlay.Pix[oIdx]) + (r*invAlpha+AlphaRound)/AlphaOpaque
	g = uint32(overlay.Pix[oIdx+1]) + (g*invAlpha+AlphaRound)/AlphaOpaque
	b = uint32(overlay.Pix[oIdx+2]) + (b*invAlpha+AlphaRound)/AlphaOpaque
	a = alpha + (a*invAlpha+AlphaRound)/AlphaOpaque
	if a > AlphaOpaque {
		a = AlphaOpaque
	}
	return r, g, b, a
}

// BlendSprite composites a sprite onto a BGRA buffer with alpha blending at 1:1 scale.
// The sprite is placed at screen position (spriteX, spriteY), clipped to dstW×dstH.
func BlendSprite(dst []byte, dstW, dstH int, src *image.RGBA, spriteX, spriteY int, opacity float64) {
	BlendSpriteToTile(dst, dstW, dstH, 0, 0, src, spriteX, spriteY, opacity)
}

// BlendSpriteToTile draws a sprite to a tile buffer with tile-local coordinates at 1:1 scale.
func BlendSpriteToTile(
	dst []byte,
	dstW,
	dstH,
	tileOffX,
	tileOffY int,
	src *image.RGBA,
	spriteX,
	spriteY int,
	opacity float64,
) {
	srcBounds := src.Bounds()
	imgW := srcBounds.Dx()
	imgH := srcBounds.Dy()

	opacityInt := uint32(opacity * AlphaOpaque)

	startDY := max(0, tileOffY-spriteY)
	endDY := min(imgH, tileOffY+dstH-spriteY)
	startDX := max(0, tileOffX-spriteX)
	endDX := min(imgW, tileOffX+dstW-spriteX)

	for dy := startDY; dy < endDY; dy++ {
		tileY := spriteY + dy - tileOffY
		dstRowOff := tileY * dstW * BytesPerPixel
		srcRowOff := (srcBounds.Min.Y + dy) * src.Stride

		for dx := startDX; dx < endDX; dx++ {
			tileX := spriteX + dx - tileOffX

			srcIdx := srcRowOff + (srcBounds.Min.X+dx)*BytesPerPixel
			dstIdx := dstRowOff + tileX*BytesPerPixel

			// Source pixels are premultiplied. Scale all channels by opacity.
			sa := uint32(src.Pix[srcIdx+3])
			sa = (sa*opacityInt + AlphaRound) / AlphaOpaque
			if sa == 0 {
				continue
			}

			sr := (uint32(src.Pix[srcIdx])*opacityInt + AlphaRound) / AlphaOpaque
			sg := (uint32(src.Pix[srcIdx+1])*opacityInt + AlphaRound) / AlphaOpaque
			sb := (uint32(src.Pix[srcIdx+2])*opacityInt + AlphaRound) / AlphaOpaque

			// Fast path: empty destination or fully opaque source
			// Channel order is BGRA (B=0, G=1, R=2, A=3) for Win32 DIB / X11 ZPixmap. — just store.
			if dst[dstIdx+3] == 0 || sa == AlphaOpaque {
				dst[dstIdx] = uint8(sb)
				dst[dstIdx+1] = uint8(sg)
				dst[dstIdx+2] = uint8(sr)
				dst[dstIdx+3] = uint8(sa)
				continue
			}

			// Porter-Duff "over": out = src_premul + dst * (1 - src_alpha) / 255
			invA := AlphaOpaque - sa
			dstB := uint32(dst[dstIdx])
			dstG := uint32(dst[dstIdx+1])
			dstR := uint32(dst[dstIdx+2])
			dstA := uint32(dst[dstIdx+3])

			dst[dstIdx] = uint8(sb + (dstB*invA+AlphaRound)/AlphaOpaque)
			dst[dstIdx+1] = uint8(sg + (dstG*invA+AlphaRound)/AlphaOpaque)
			dst[dstIdx+2] = uint8(sr + (dstR*invA+AlphaRound)/AlphaOpaque)
			dst[dstIdx+3] = uint8(sa + (dstA*invA+AlphaRound)/AlphaOpaque)
		}
	}
}

// RenderTile renders all particles in a tile bin to the tile's buffer.
func RenderTile(renderer *TiledRenderer, bin *TileBin, images map[types.EmojiID]*image.RGBA) {
	tileBuf := renderer.TileBuffer(bin.TileX, bin.TileY)
	tileX, tileY, _, _ := renderer.TileBounds(bin.TileX, bin.TileY)

	// Clear tile buffer
	clear(tileBuf)

	// Render particles to tile buffer
	for _, p := range bin.Particles {
		img := images[p.EmojiID]
		if img == nil {
			continue
		}

		px, py, _, _ := p.Bounds()
		opacity := p.Opacity

		BlendSpriteToTile(tileBuf, TileSize, TileSize, tileX, tileY, img, px, py, opacity)
	}
}

// CopyTileToMain copies a tile buffer to the main framebuffer.
func CopyTileToMain(renderer *TiledRenderer, dst []byte, dstWidth, tileX, tileY int) {
	tileBuf := renderer.TileBuffer(tileX, tileY)
	tileOffX, tileOffY, tileW, tileH := renderer.TileBounds(tileX, tileY)

	for y := 0; y < tileH; y++ {
		screenY := tileOffY + y

		srcOff := y * TileSize * BytesPerPixel
		dstOff := (screenY*dstWidth + tileOffX) * BytesPerPixel
		copyLen := tileW * BytesPerPixel

		copy(dst[dstOff:dstOff+copyLen], tileBuf[srcOff:srcOff+copyLen])
	}
}
