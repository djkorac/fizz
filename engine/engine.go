package engine

import (
	"image"
	"log/slog"
	"math/rand"
	"sync"
	"time"

	"fizz/types"
)

// Overlay interface for rendering particles.
type Overlay interface {
	Draw(particles []*Particle, images map[types.EmojiID]*image.RGBA)
	Clear()
}

// Engine manages particles and the animation loop.
type Engine struct {
	particles     []*Particle
	images        map[types.EmojiID]*image.RGBA
	overlay       Overlay
	drawScratch   []*Particle   // Reusable slice for draw() to avoid per-frame allocation
	frameDuration time.Duration // Duration between frames

	screenWidth  int
	screenHeight int
	emojiSize    int
	maxParticles int

	mu       sync.Mutex
	wg       sync.WaitGroup
	quit     chan struct{}
	stopOnce sync.Once
}

// NewEngine creates a new animation engine.
func NewEngine(
	overlay Overlay,
	images map[types.EmojiID]*image.RGBA,
	screenWidth,
	screenHeight,
	emojiSize int,
) *Engine {
	return NewEngineWithFPS(overlay, images, screenWidth, screenHeight, emojiSize, DefaultFPS, DefaultMaxParticles)
}

// NewEngineWithFPS creates a new animation engine with a specific target FPS and particle limit.
func NewEngineWithFPS(
	overlay Overlay,
	images map[types.EmojiID]*image.RGBA,
	screenWidth,
	screenHeight,
	emojiSize,
	targetFPS,
	maxParticles int,
) *Engine {
	if emojiSize <= 0 {
		emojiSize = BaseEmojiSize
	}
	if targetFPS <= 0 {
		targetFPS = DefaultFPS
	}
	if maxParticles <= 0 {
		maxParticles = DefaultMaxParticles
	}
	return &Engine{
		particles:     make([]*Particle, 0),
		images:        images,
		overlay:       overlay,
		screenWidth:   screenWidth,
		screenHeight:  screenHeight,
		emojiSize:     emojiSize,
		maxParticles:  maxParticles,
		frameDuration: FrameDurationForFPS(targetFPS),
		quit:          make(chan struct{}),
	}
}

// Run starts the animation loop with a smart idle/active state.
// spawnChan receives spawn commands for new particles.
func (e *Engine) Run(spawnChan <-chan types.SpawnCommand) {
	e.wg.Add(1)
	defer e.wg.Done()

	ticker := time.NewTicker(e.frameDuration)
	ticker.Stop()

	// Two-phase loop: when no particles are alive, block on spawnChan (zero CPU).
	// Once a particle exists, switch to a ticker-driven loop until all expire.
	for {
		e.mu.Lock()
		particleCount := len(e.particles)
		e.mu.Unlock()

		if particleCount == 0 {
			// Idle state: block until a new spawn command or quit.
			// Safe: any spawn arriving after unlock is caught by this select.
			select {
			case cmd := <-spawnChan:
				e.spawn(cmd)
				ticker.Reset(e.frameDuration)
				continue
			case <-e.quit:
				return
			}
		}

		// Active state: drain pending spawns, then update/draw on ticker.
		// Batching spawns prevents burst traffic from starving the ticker
		// (Go's select is pseudo-random when multiple channels are ready).
		const maxSpawnsPerFrame = 10
	drainSpawns:
		for i := 0; i < maxSpawnsPerFrame; i++ {
			select {
			case cmd := <-spawnChan:
				e.mu.Lock()
				canSpawn := len(e.particles) < e.maxParticles
				e.mu.Unlock()
				if canSpawn {
					e.spawn(cmd)
				} else {
					slog.Debug("particle limit reached, dropping spawn")
				}
			case <-e.quit:
				ticker.Stop()
				return
			default:
				break drainSpawns
			}
		}

		// Wait for next frame tick
		select {
		case <-ticker.C:
			e.update()
			e.draw()

			e.mu.Lock()
			idle := len(e.particles) == 0
			e.mu.Unlock()

			if idle {
				ticker.Stop()
				e.overlay.Clear()
			}
		case <-e.quit:
			ticker.Stop()
			return
		}
	}
}

// Stop signals the engine to stop and waits for Run() to exit.
func (e *Engine) Stop() {
	e.stopOnce.Do(func() { close(e.quit) })
	e.wg.Wait()
}

// spawn creates a new particle.
func (e *Engine) spawn(cmd types.SpawnCommand) {
	e.mu.Lock()
	defer e.mu.Unlock()

	const edgeBufferPx = 10 // Safe zone to prevent edge clipping

	// Determine spawn position
	x := float64(cmd.X)
	if x == 0 {
		// Random X position with margin to prevent clipping at edges
		// Margin = half emoji size (for centering) + buffer
		margin := e.emojiSize/2 + edgeBufferPx
		if margin < e.emojiSize {
			margin = e.emojiSize
		}
		spawnWidth := e.screenWidth - 2*margin
		if spawnWidth < margin {
			// Screen too narrow, spawn in center
			x = float64(e.screenWidth / 2)
		} else {
			x = float64(margin + rand.Intn(spawnWidth))
		}
	}

	y := float64(cmd.Y)
	if y == 0 {
		// Spawn at 80% down from top (1/5 from bottom)
		y = float64(e.screenHeight) * SpawnYFraction
	}

	particle := NewParticle(cmd.EmojiID, x, y, e.screenHeight, e.emojiSize)
	e.particles = append(e.particles, particle)
}

// update updates all particles and removes expired ones.
func (e *Engine) update() {
	e.mu.Lock()
	defer e.mu.Unlock()

	now := time.Now()

	// Filter in place to avoid allocation
	n := 0
	for _, p := range e.particles {
		if p.Update(now) {
			e.particles[n] = p
			n++
		}
	}
	// Clear trailing pointers to allow GC of dead particles
	for i := n; i < len(e.particles); i++ {
		e.particles[i] = nil
	}
	e.particles = e.particles[:n]
}

// draw renders all particles to the overlay.
func (e *Engine) draw() {
	e.mu.Lock()
	n := len(e.particles)
	// Grow scratch slice if needed (never shrinks, avoids repeated allocations)
	if cap(e.drawScratch) < n {
		e.drawScratch = make([]*Particle, n)
	}
	e.drawScratch = e.drawScratch[:n]
	copy(e.drawScratch, e.particles)
	// Nil stale pointers beyond the active slice so dead particles can be GC'd.
	clear(e.drawScratch[n:cap(e.drawScratch)])
	e.mu.Unlock()

	if n > 0 {
		e.overlay.Draw(e.drawScratch, e.images)
	}
}

// SetMaxParticles updates the particle limit. Existing particles above the new
// limit are not removed; they expire naturally.
func (e *Engine) SetMaxParticles(max int) {
	if max <= 0 {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.maxParticles = max
}

// ParticleCount returns the current number of active particles.
func (e *Engine) ParticleCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.particles)
}
