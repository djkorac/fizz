package render

import (
	"fizz/engine"
)

// TileSize is the dimension of each tile in pixels (128x128).
const TileSize = 128

// TiledRenderer manages screen-space tiling for parallel rendering.
// Particles are binned into non-overlapping tiles, each rendered independently.
type TiledRenderer struct {
	pool          *WorkerPool
	width, height int
	tilesX        int
	tilesY        int
	tileBuffers   [][]byte // Pre-allocated per-tile BGRA buffers
}

// TileBin holds particles assigned to a specific tile.
type TileBin struct {
	TileX, TileY int
	Particles    []*engine.Particle
}

// NewTiledRenderer creates a new tiled renderer with pre-allocated tile buffers.
func NewTiledRenderer(width, height int, pool *WorkerPool) *TiledRenderer {
	tilesX := (width + TileSize - 1) / TileSize
	tilesY := (height + TileSize - 1) / TileSize

	// Pre-allocate tile buffers
	tileBuffers := make([][]byte, tilesX*tilesY)
	for i := range tileBuffers {
		tileBuffers[i] = make([]byte, TileSize*TileSize*BytesPerPixel)
	}

	return &TiledRenderer{
		pool:        pool,
		width:       width,
		height:      height,
		tilesX:      tilesX,
		tilesY:      tilesY,
		tileBuffers: tileBuffers,
	}
}

// BinParticles assigns particles to tiles based on their bounding boxes.
// A particle may appear in multiple tiles if it spans tile boundaries.
// Returns a slice of non-empty tile bins.
func (r *TiledRenderer) BinParticles(particles []*engine.Particle) []TileBin {
	// Temporary storage: slice of particle lists per tile
	tileLists := make([][]*engine.Particle, r.tilesX*r.tilesY)

	for _, p := range particles {
		px, py, pw, ph := p.Bounds()

		// Calculate which tiles this particle overlaps
		startTileX := px / TileSize
		endTileX := (px + pw - 1) / TileSize
		startTileY := py / TileSize
		endTileY := (py + ph - 1) / TileSize

		// Clamp to valid tile range
		if startTileX < 0 {
			startTileX = 0
		}
		if startTileY < 0 {
			startTileY = 0
		}
		if endTileX >= r.tilesX {
			endTileX = r.tilesX - 1
		}
		if endTileY >= r.tilesY {
			endTileY = r.tilesY - 1
		}

		// Add particle to each overlapping tile
		for ty := startTileY; ty <= endTileY; ty++ {
			for tx := startTileX; tx <= endTileX; tx++ {
				idx := ty*r.tilesX + tx
				tileLists[idx] = append(tileLists[idx], p)
			}
		}
	}

	// Convert to TileBin slice, excluding empty tiles
	bins := make([]TileBin, 0, len(tileLists))
	for i, particles := range tileLists {
		if len(particles) > 0 {
			tx := i % r.tilesX
			ty := i / r.tilesX
			bins = append(bins, TileBin{
				TileX:     tx,
				TileY:     ty,
				Particles: particles,
			})
		}
	}

	return bins
}

// TileBuffer returns the pre-allocated buffer for the given tile index.
func (r *TiledRenderer) TileBuffer(tileX, tileY int) []byte {
	idx := tileY*r.tilesX + tileX
	return r.tileBuffers[idx]
}

// TileBounds returns the pixel bounds (x, y, width, height) for a tile.
// The width and height are clamped to screen boundaries for edge tiles.
func (r *TiledRenderer) TileBounds(tileX, tileY int) (x, y, w, h int) {
	x = tileX * TileSize
	y = tileY * TileSize
	w = TileSize
	h = TileSize

	// Clamp for edge tiles
	if x+w > r.width {
		w = r.width - x
	}
	if y+h > r.height {
		h = r.height - y
	}

	return x, y, w, h
}

// TilesX returns the number of horizontal tiles.
func (r *TiledRenderer) TilesX() int {
	return r.tilesX
}

// TilesY returns the number of vertical tiles.
func (r *TiledRenderer) TilesY() int {
	return r.tilesY
}

// Pool returns the worker pool used by this renderer.
func (r *TiledRenderer) Pool() *WorkerPool {
	return r.pool
}

// ClearTileBuffer zeroes the buffer for the given tile.
func (r *TiledRenderer) ClearTileBuffer(tileX, tileY int) {
	buf := r.TileBuffer(tileX, tileY)
	clear(buf)
}

// TotalTiles returns the total number of tiles (tilesX * tilesY).
func (r *TiledRenderer) TotalTiles() int {
	return r.tilesX * r.tilesY
}

// MarkBinsDirty sets dirty[idx] = true for each bin's tile index.
func (r *TiledRenderer) MarkBinsDirty(dirty []bool, bins []TileBin) {
	for i := range bins {
		idx := bins[i].TileY*r.tilesX + bins[i].TileX
		dirty[idx] = true
	}
}

// DirtyBounds returns the pixel bounding box (x, y, w, h) of all true entries in dirty.
// Returns (0, 0, 0, 0) if no tiles are dirty.
func (r *TiledRenderer) DirtyBounds(dirty []bool) (x, y, w, h int) {
	minTX, minTY := r.tilesX, r.tilesY
	maxTX, maxTY := -1, -1

	for i, d := range dirty {
		if !d {
			continue
		}
		tx := i % r.tilesX
		ty := i / r.tilesX
		if tx < minTX {
			minTX = tx
		}
		if ty < minTY {
			minTY = ty
		}
		if tx > maxTX {
			maxTX = tx
		}
		if ty > maxTY {
			maxTY = ty
		}
	}

	if maxTX < 0 {
		return 0, 0, 0, 0
	}

	x = minTX * TileSize
	y = minTY * TileSize
	// Right/bottom edge: use tile bounds to clamp to screen
	rightX := (maxTX + 1) * TileSize
	if rightX > r.width {
		rightX = r.width
	}
	bottomY := (maxTY + 1) * TileSize
	if bottomY > r.height {
		bottomY = r.height
	}
	return x, y, rightX - x, bottomY - y
}

// ClearDirtyRegion zeroes only the dirty tile regions of a full-screen BGRA buffer.
func (r *TiledRenderer) ClearDirtyRegion(buf []byte, bufWidth int, dirty []bool) {
	for i, d := range dirty {
		if !d {
			continue
		}
		tx := i % r.tilesX
		ty := i / r.tilesX
		_, _, tileW, tileH := r.TileBounds(tx, ty)
		tileOffX := tx * TileSize
		tileOffY := ty * TileSize

		for row := 0; row < tileH; row++ {
			off := ((tileOffY+row)*bufWidth + tileOffX) * BytesPerPixel
			clear(buf[off : off+tileW*BytesPerPixel])
		}
	}
}

// MergeDirty sets out[i] = a[i] || b[i].
func (r *TiledRenderer) MergeDirty(out, a, b []bool) {
	for i := range out {
		out[i] = a[i] || b[i]
	}
}
