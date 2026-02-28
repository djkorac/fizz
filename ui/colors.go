package ui

import "fizz/render"

// Base color values (RGB format, without alpha).
// Platform implementations should apply alpha as needed.
const (
	// ColorPopupBgDark is the darker background color.
	ColorPopupBgDark = 0x1E1E1E

	// ColorPopupBgMedium is the medium-dark background color.
	ColorPopupBgMedium = 0x2D2D2D

	// ColorPopupBgLight is the lighter background for hover states.
	ColorPopupBgLight = 0x3D3D3D

	// ColorTextWhite is the primary text color.
	ColorTextWhite = 0xFFFFFF

	// ColorTextGray is the secondary/muted text color.
	ColorTextGray = 0xCCCCCC

	// ColorGray is used for outlines and inactive elements.
	ColorGray = 0x666666

	// ColorStarYellow is the color for favorite indicators.
	ColorStarYellow = 0xFFD700
)

// Color bit-manipulation constants.
const (
	alphaShift = 24 // Bit offset for alpha channel in ARGB
)

// WithAlpha adds an alpha channel to an RGB color value.
// Returns an ARGB color in the format 0xAARRGGBB.
func WithAlpha(rgb uint32, alpha uint8) uint32 {
	return (uint32(alpha) << alphaShift) | (rgb & render.RGBMask)
}

// Opaque returns an ARGB color with full alpha (0xFF).
func Opaque(rgb uint32) uint32 {
	return WithAlpha(rgb, render.AlphaOpaque)
}
