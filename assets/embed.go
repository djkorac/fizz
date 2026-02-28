package assets

import (
	_ "embed"
)

//go:embed star_filled.png
var StarFilledPNG []byte

//go:embed star_outline.png
var StarOutlinePNG []byte

//go:embed star_filled_32.png
var StarFilled32PNG []byte

//go:embed star_outline_32.png
var StarOutline32PNG []byte
