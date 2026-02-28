package engine

import (
	"math"
	"time"

	"fizz/config"
	"fizz/types"
)

// Animation parameters.
const (
	TotalDuration  = 4.5                    // Total animation time in seconds
	FadeInDuration = 1.5                    // Time to fade in (seconds)
	FadeOutStart   = 3.5                    // When fade-out begins (seconds)
	BaseEmojiSize  = config.EmojiSizeMedium // Base display size in pixels
	DefaultFPS     = 60                     // Default target frames per second

	// Spawn/travel positions (as fraction of screen height).
	SpawnYFraction = 0.8 // Spawn at 80% down (1/5 from bottom)
	StopYFraction  = 0.2 // Stop at 20% down (1/5 from top)

	// Engine limits.
	DefaultMaxParticles = config.MaxEmojis500 // Default max concurrent particles to prevent runaway memory/CPU usage

	// maxDeltaTime caps the per-frame dt to avoid physics jumps after sleep.
	// At 0.1s a particle moves at most ~10% of its per-second velocity,
	// producing a smooth catch-up rather than a visible teleport.
	maxDeltaTime = 0.1
)

// FrameDurationForFPS returns the frame duration for a given FPS.
func FrameDurationForFPS(fps int) time.Duration {
	if fps <= 0 {
		fps = DefaultFPS
	}
	return time.Second / time.Duration(fps)
}

// Particle represents a single floating emoji.
type Particle struct {
	EmojiID    types.EmojiID
	X          float64   // Current X position
	Y          float64   // Current Y position
	Age        float64   // Accumulated lifetime in seconds (survives system sleep)
	LastUpdate time.Time // When the particle was last updated (for delta time)
	Opacity    float64   // Current opacity (0-1)
	Velocity   float64   // Upward velocity (calculated based on screen height)
	baseSize   int       // Base emoji size in pixels
}

// NewParticle creates a new particle at the given position with calculated velocity.
func NewParticle(emojiID types.EmojiID, x, y float64, screenHeight, baseSize int) *Particle {
	// Calculate velocity to travel from spawn to stop position in TotalDuration
	travelDistance := float64(screenHeight) * (SpawnYFraction - StopYFraction)
	velocity := travelDistance / TotalDuration

	return &Particle{
		EmojiID:    emojiID,
		X:          x,
		Y:          y,
		Age:        0,
		LastUpdate: time.Now(),
		Opacity:    0,
		Velocity:   velocity,
		baseSize:   baseSize,
	}
}

// Update updates the particle's position and opacity based on elapsed time
// Returns false if the particle should be removed.
func (p *Particle) Update(now time.Time) bool {
	// Calculate delta time since last update for frame-rate independent movement
	dt := now.Sub(p.LastUpdate).Seconds()
	p.LastUpdate = now

	// Clamp delta time to avoid huge jumps if app was suspended/system slept
	// and to prevent backward movement from NTP clock adjustments
	if dt < 0 {
		dt = 0
	} else if dt > maxDeltaTime {
		dt = maxDeltaTime
	}

	// Accumulate age using clamped dt (survives system sleep)
	p.Age += dt

	// Check if particle has expired
	if p.Age >= TotalDuration {
		return false
	}

	// Update Y position (moving upward) using clamped delta time
	p.Y -= p.Velocity * dt

	// Calculate opacity based on fade-in/fade-out
	p.Opacity = p.calculateOpacity(p.Age)

	return true
}

// calculateOpacity determines opacity based on elapsed time.
func (p *Particle) calculateOpacity(elapsed float64) float64 {
	if elapsed < FadeInDuration {
		// Fade in: 0% -> 100% over FadeInDuration
		return elapsed / FadeInDuration
	} else if elapsed >= FadeOutStart {
		// Fade out: 100% -> 0% from FadeOutStart to TotalDuration
		fadeOutDuration := TotalDuration - FadeOutStart
		fadeOutElapsed := elapsed - FadeOutStart
		return 1.0 - (fadeOutElapsed / fadeOutDuration)
	}
	// Fully visible
	return 1.0
}

// Bounds returns the bounding box for the particle
// Uses rounding instead of truncation for smoother animation.
func (p *Particle) Bounds() (x, y, width, height int) {
	size := p.baseSize
	x = int(math.Round(p.X)) - size/2
	y = int(math.Round(p.Y)) - size/2
	return x, y, size, size
}

// CurrentSize returns the display size of the emoji.
func (p *Particle) CurrentSize() int {
	return p.baseSize
}
