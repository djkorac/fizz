package render

import (
	"image"
	"image/draw"
	"sync"

	"fizz/types"
)

// ScaleImage scales an image to the target size using high-quality area averaging.
// This is ideal for downscaling as it properly averages all source pixels that
// contribute to each destination pixel, avoiding aliasing artifacts.
func ScaleImage(src *image.RGBA, targetSize int) *image.RGBA {
	srcBounds := src.Bounds()
	srcW := srcBounds.Dx()
	srcH := srcBounds.Dy()

	if srcW == targetSize && srcH == targetSize {
		// No scaling needed, return a copy
		dst := image.NewRGBA(image.Rect(0, 0, targetSize, targetSize))
		draw.Draw(dst, dst.Bounds(), src, srcBounds.Min, draw.Src)
		return dst
	}

	dst := image.NewRGBA(image.Rect(0, 0, targetSize, targetSize))

	// Use area averaging (box filter) for high-quality downscaling
	// This properly handles the case where multiple source pixels map to one dest pixel
	scaleX := float64(srcW) / float64(targetSize)
	scaleY := float64(srcH) / float64(targetSize)

	for dy := 0; dy < targetSize; dy++ {
		// Source Y range for this destination row
		srcY0 := float64(dy) * scaleY
		srcY1 := float64(dy+1) * scaleY

		for dx := 0; dx < targetSize; dx++ {
			// Source X range for this destination column
			srcX0 := float64(dx) * scaleX
			srcX1 := float64(dx+1) * scaleX

			// Accumulate color from all contributing source pixels
			var rSum, gSum, bSum, aSum float64
			var weightSum float64

			// Iterate over source pixels that contribute to this dest pixel
			for sy := int(srcY0); sy < int(srcY1)+1 && sy < srcH; sy++ {
				// Calculate vertical weight (how much of this row contributes)
				wy := 1.0
				if float64(sy) < srcY0 {
					wy = 1.0 - (srcY0 - float64(sy))
				}
				if float64(sy+1) > srcY1 {
					wy -= float64(sy+1) - srcY1
				}
				if wy <= 0 {
					continue
				}

				for sx := int(srcX0); sx < int(srcX1)+1 && sx < srcW; sx++ {
					// Calculate horizontal weight
					wx := 1.0
					if float64(sx) < srcX0 {
						wx = 1.0 - (srcX0 - float64(sx))
					}
					if float64(sx+1) > srcX1 {
						wx -= float64(sx+1) - srcX1
					}
					if wx <= 0 {
						continue
					}

					weight := wx * wy
					idx := (sy-srcBounds.Min.Y)*src.Stride + (sx-srcBounds.Min.X)*BytesPerPixel

					r := float64(src.Pix[idx])
					g := float64(src.Pix[idx+1])
					b := float64(src.Pix[idx+2])
					a := float64(src.Pix[idx+3])

					// Weight by area overlap (box filter)
					rSum += r * weight
					gSum += g * weight
					bSum += b * weight
					aSum += a * weight
					weightSum += weight
				}
			}

			// Write destination pixel
			dstIdx := dy*dst.Stride + dx*BytesPerPixel
			//nolint:mnd // standard RGBA channel offsets and +0.5 rounding
			if weightSum > 0 {
				dst.Pix[dstIdx] = uint8(rSum/weightSum + 0.5)
				dst.Pix[dstIdx+1] = uint8(gSum/weightSum + 0.5)
				dst.Pix[dstIdx+2] = uint8(bSum/weightSum + 0.5)
				dst.Pix[dstIdx+3] = uint8(aSum/weightSum + 0.5)
			}
		}
	}

	return dst
}

// PreScaleImages scales all images to the target size.
// Returns a new map of scaled images keyed by EmojiID.
func PreScaleImages(images map[types.EmojiID]*image.RGBA, targetSize int) map[types.EmojiID]*image.RGBA {
	scaled := make(map[types.EmojiID]*image.RGBA, len(images))
	var mu sync.Mutex

	pool := NewWorkerPool()
	pool.Start()
	for id, img := range images {
		pool.Submit(func() {
			result := ScaleImage(img, targetSize)
			mu.Lock()
			scaled[id] = result
			mu.Unlock()
		})
	}
	pool.Wait()
	pool.Stop()

	return scaled
}
