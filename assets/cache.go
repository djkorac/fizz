package assets

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strings"

	"fizz/render"
	"fizz/types"
)

const (
	headerSize = 12 // Magic(4) + Version(2) + Dim(2) + Count(4)
	idSize     = 2  // uint16 EmojiID
)

var magic = [4]byte{'F', 'Z', 'E', 'M'}

const formatVersion uint16 = 1

// emojiSetVersion extracts the fizz-emojis module version from build metadata.
func emojiSetVersion() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	for _, dep := range info.Deps {
		if dep.Path == "github.com/djkorac/fizz-emojis" {
			return dep.Version
		}
	}
	return "unknown"
}

// CacheFilePath returns the cache file path for a given pixel size.
func CacheFilePath(cacheDir string, dim int) string {
	return filepath.Join(cacheDir, fmt.Sprintf("emojis_%dpx_v%s.bin", dim, emojiSetVersion()))
}

// ReadCachedImages reads cached scaled images from disk.
// Returns nil, nil on cache miss (file doesn't exist).
// Returns an error on corruption or format mismatch.
func ReadCachedImages(path string, expectedDim int) (map[types.EmojiID]*image.RGBA, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil // cache miss
		}
		return nil, err
	}
	defer f.Close()
	r := bufio.NewReader(f)

	// Read header (12 bytes)
	var header struct {
		Magic   [4]byte
		Version uint16
		Dim     uint16
		Count   uint32
	}
	if err := binary.Read(r, binary.LittleEndian, &header); err != nil {
		return nil, fmt.Errorf("cache header read: %w", err)
	}

	if header.Magic != magic {
		return nil, fmt.Errorf("cache bad magic: %x", header.Magic)
	}
	if header.Version != formatVersion {
		return nil, fmt.Errorf("cache version mismatch: got %d, want %d", header.Version, formatVersion)
	}
	if int(header.Dim) != expectedDim {
		return nil, fmt.Errorf("cache dimension mismatch: got %d, want %d", header.Dim, expectedDim)
	}

	pixelBytes := int(header.Dim) * int(header.Dim) * render.BytesPerPixel

	// Validate count against file size to catch corruption/truncation.
	entrySize := int64(idSize + pixelBytes)
	stat, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("cache stat: %w", err)
	}
	dataSize := stat.Size() - headerSize // subtract header
	if int64(header.Count) > dataSize/entrySize {
		return nil, fmt.Errorf("cache corrupt: count %d exceeds file capacity", header.Count)
	}

	images := make(map[types.EmojiID]*image.RGBA, header.Count)

	for i := uint32(0); i < header.Count; i++ {
		var id uint16
		if err := binary.Read(r, binary.LittleEndian, &id); err != nil {
			return nil, fmt.Errorf("cache read emoji ID %d: %w", i, err)
		}

		dim := int(header.Dim)
		rgba := image.NewRGBA(image.Rect(0, 0, dim, dim))
		if _, err := io.ReadFull(r, rgba.Pix[:pixelBytes]); err != nil {
			return nil, fmt.Errorf("cache read pixels for emoji %d: %w", id, err)
		}

		images[types.EmojiID(id)] = rgba
	}

	return images, nil
}

// WriteCachedImages writes scaled images to disk atomically (temp + rename).
func WriteCachedImages(path string, images map[types.EmojiID]*image.RGBA, dim int) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil { //nolint:mnd
		return err
	}

	tmpPath := path + ".tmp"
	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644) //nolint:mnd
	if err != nil {
		return err
	}
	// Clean up the temp file on any failure. After a successful rename the
	// path no longer exists, so the deferred remove is a harmless no-op.
	defer os.Remove(tmpPath)
	// closed tracks whether f has been explicitly closed on the success path.
	// The deferred Close is a safety net for error returns; on success we must
	// close before Rename (required on Windows, good practice on all platforms).
	closed := false
	defer func() {
		if !closed {
			f.Close()
		}
	}()

	// Sort by EmojiID for determinism
	ids := make([]types.EmojiID, 0, len(images))
	for id := range images {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	w := bufio.NewWriter(f)

	// Write header
	header := struct {
		Magic   [4]byte
		Version uint16
		Dim     uint16
		Count   uint32
	}{
		Magic:   magic,
		Version: formatVersion,
		Dim:     uint16(dim),
		Count:   uint32(len(ids)),
	}
	if err := binary.Write(w, binary.LittleEndian, &header); err != nil {
		return err
	}

	// Write per-emoji data
	pixelBytes := dim * dim * render.BytesPerPixel
	for _, id := range ids {
		rgba := images[id]
		if err := binary.Write(w, binary.LittleEndian, uint16(id)); err != nil {
			return err
		}
		if _, err := w.Write(rgba.Pix[:pixelBytes]); err != nil {
			return err
		}
	}

	if err := w.Flush(); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	closed = true
	if err := f.Close(); err != nil {
		return err
	}

	return os.Rename(tmpPath, path)
}

// CleanStaleCaches removes cache files whose embedded version doesn't match the
// current emoji set version. Files for the current version are always kept
// regardless of pixel size, so switching scale factors doesn't discard
// still-valid caches.
func CleanStaleCaches(cacheDir string) {
	currentVersion := emojiSetVersion()
	if currentVersion == "unknown" {
		return // can't determine version; leave caches alone
	}
	versionSuffix := "_v" + currentVersion + ".bin"
	matches, err := filepath.Glob(filepath.Join(cacheDir, "emojis_*px_v*.bin"))
	if err != nil {
		return
	}
	for _, path := range matches {
		base := filepath.Base(path)
		if !strings.HasSuffix(base, versionSuffix) {
			slog.Debug("removing stale cache", "file", base)
			os.Remove(path)
		}
	}
}
