// Package ui provides shared layout constants and theme definitions
// for consistent UI across platforms.
package ui

import (
	"fizz/assets"
	"fizz/config"
	"fizz/search"
)

// Shared layout dimensions used by both Linux and Windows implementations.
const (
	// PopupHeight is the height of the emoji picker popup.
	// gridTop (PopupPadding + SearchBarHeight + PopupPadding) + 4 rows * (EmojiSize + EmojiSpacing) + PopupPadding.
	PopupHeight = 276

	// SearchBarHeight is the height of the search input bar.
	SearchBarHeight = 28

	// EmojiSize is the display size of each emoji in pixels.
	EmojiSize = config.EmojiSizeMedium

	// EmojiSpacing is the gap between emoji cells.
	EmojiSpacing = 8

	// StarSize is the size of the favorite star indicator.
	StarSize = 16

	// PopupPadding is the padding around the popup content.
	PopupPadding = 8

	// PopupWidth is the total width of the popup, including space for the scrollbar.
	PopupWidth = 416

	// EmojiCols is the number of emoji columns.
	EmojiCols = 7

	// ScrollbarWidth is the width of the scrollbar.
	ScrollbarWidth = 6

	// SearchTextPadX is the horizontal inset for text inside the search bar.
	SearchTextPadX = 4

	// MaxSearchLen is the maximum search text length in characters.
	MaxSearchLen = 32

	// PopupEdgeMargin is the distance in pixels from the monitor edge.
	PopupEdgeMargin = 10
)


// FilterEmojis returns emoji indices filtered by search text, with favorites first.
func FilterEmojis(
	allEmojis []assets.Emoji,
	searchIndex *search.Index,
	favorites map[string]bool,
	searchText string,
) []int {
	var filtered []int

	if searchText == "" {
		var nonFavs []int
		for i, e := range allEmojis {
			if favorites[e.Name] {
				filtered = append(filtered, i)
			} else {
				nonFavs = append(nonFavs, i)
			}
		}
		filtered = append(filtered, nonFavs...)
	} else {
		results := searchIndex.Search(searchText)
		var favs, nonFavs []int
		for _, r := range results {
			if favorites[allEmojis[r.EmojiIndex].Name] {
				favs = append(favs, r.EmojiIndex)
			} else {
				nonFavs = append(nonFavs, r.EmojiIndex)
			}
		}
		filtered = append(favs, nonFavs...)
	}

	return filtered
}

// ClampScrollScaled clamps a scroll offset using physical (scaled) layout dimensions.
func ClampScrollScaled(
	scrollOffset,
	filteredCount,
	popupHeight,
	popupPadding,
	searchBarHeight,
	emojiSize,
	emojiSpacing int,
) int {
	gridTop := popupPadding + searchBarHeight + popupPadding
	gridHeight := popupHeight - gridTop - popupPadding
	cellSize := emojiSize + emojiSpacing
	visibleRows := gridHeight / cellSize
	totalRows := (filteredCount + EmojiCols - 1) / EmojiCols // EmojiCols is scale-independent
	maxScroll := totalRows - visibleRows
	if maxScroll < 0 {
		maxScroll = 0
	}
	if scrollOffset < 0 {
		return 0
	}
	if scrollOffset > maxScroll {
		return maxScroll
	}
	return scrollOffset
}
