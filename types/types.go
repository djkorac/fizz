package types

// EmojiID represents a stable hash identifying an emoji (from emojis.json).
type EmojiID uint16

// SpawnCommand represents a request to spawn an emoji particle.
type SpawnCommand struct {
	EmojiID EmojiID
	X       int // X position to spawn at (0 = random)
	Y       int // Y position to spawn at (0 = default spawn height)
}
