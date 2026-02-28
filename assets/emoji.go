package assets

import (
	"errors"
	"image"
	"image/draw"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"sync"

	emoji "github.com/djkorac/fizz-emojis"
)

// Emoji represents a loaded emoji with its name, hash, and image.
type Emoji struct {
	Name  string // e.g., "angry_face"
	Hash  uint16 // stable hash from emojis.json
	Image *image.RGBA
}

// LoadEmojiMetadata returns emoji names and hashes without decoding any PNGs.
// Use this when all scaled images are loaded from cache.
func LoadEmojiMetadata() []Emoji {
	hashMap := emoji.All()
	emojis := make([]Emoji, 0, len(hashMap))
	for name, hash := range hashMap {
		emojis = append(emojis, Emoji{Name: name, Hash: hash})
	}
	sort.Slice(emojis, func(i, j int) bool { return emojis[i].Name < emojis[j].Name })
	return emojis
}

// LoadFluentEmojis loads fluent emojis that have both a JSON entry and a PNG file.
// It uses the shared emoji registry for name→ID mappings, then loads matching
// *_3d.png files from dir. Returns them sorted alphabetically by name.
func LoadFluentEmojis(dir string) ([]Emoji, error) {
	hashMap := emoji.All()

	type entry struct {
		name string
		hash uint16
	}

	// Collect entries into a stable slice so we can index into results safely
	entries := make([]entry, 0, len(hashMap))
	for name, hash := range hashMap {
		entries = append(entries, entry{name, hash})
	}

	type result struct {
		emoji Emoji
		err   error
	}

	results := make([]result, len(entries))

	// Limit concurrency: PNG decode is CPU-bound (DEFLATE), so cap at GOMAXPROCS
	workers := runtime.GOMAXPROCS(0)
	sem := make(chan struct{}, workers)

	var wg sync.WaitGroup
	for i, e := range entries {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()

			pngPath := filepath.Join(dir, e.name+"_3d.png")
			f, err := os.Open(pngPath)
			if errors.Is(err, os.ErrNotExist) {
				return // PNG doesn't exist for this JSON entry, skip
			}
			if err != nil {
				results[i] = result{err: err}
				return
			}

			defer f.Close()
			img, err := png.Decode(f)
			if err != nil {
				results[i] = result{err: err}
				return
			}

			// Convert to RGBA if needed
			var rgba *image.RGBA
			if r, ok := img.(*image.RGBA); ok {
				rgba = r
			} else {
				bounds := img.Bounds()
				rgba = image.NewRGBA(bounds)
				draw.Draw(rgba, bounds, img, bounds.Min, draw.Src)
			}

			results[i] = result{emoji: Emoji{Name: e.name, Hash: e.hash, Image: rgba}}
		}()
	}
	wg.Wait()

	emojis := make([]Emoji, 0, len(entries))
	for _, r := range results {
		if r.err != nil {
			return nil, r.err
		}
		if r.emoji.Image != nil {
			emojis = append(emojis, r.emoji)
		}
	}

	// Sort alphabetically by name
	sort.Slice(emojis, func(i, j int) bool {
		return emojis[i].Name < emojis[j].Name
	})

	return emojis, nil
}
