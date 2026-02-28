package search

import (
	"sort"
	"strings"

	"fizz/assets"
)

// Score tiers for match ranking (lower = better).
const (
	ScoreExactWord  = 0
	ScorePrefixWord = 100
	ScoreSubstring  = 200
	ScoreExactTag   = 300
	ScorePrefixTag  = 400
	ScoreFuzzyName1 = 500
	ScoreFuzzyName2 = 600
	ScoreFuzzyTag1  = 700
)

// Search tuning heuristics.
const (
	minQueryLenForSubstring = 3  // require 3+ chars to avoid noise
	minQueryLenForFuzzy     = 4  // short queries produce spurious dist-1 matches
	minQueryLenForDist2     = 6  // allow distance 2 only for longer queries
	minWordLenForFuzzy      = 3  // words shorter than 3 chars are too short for meaningful fuzzy matching
	maxResultsForFuzzy      = 10 // only run fuzzy if we got fewer than this many non-fuzzy matches
)

// Result represents a search match with its index and score.
type Result struct {
	EmojiIndex int
	Score      int
}

// entry holds pre-processed data for a single emoji.
type entry struct {
	name  string   // lowercased full name (e.g. "angry_face")
	words []string // split on "_" (e.g. ["angry", "face"])
	tags  []string // lowercased tags
}

// Index is a pre-built search index over a set of emojis.
type Index struct {
	entries []entry
}

// NewIndex builds a search index from the given emoji list.
func NewIndex(emojis []assets.Emoji) *Index {
	idx := &Index{
		entries: make([]entry, len(emojis)),
	}
	for i, e := range emojis {
		name := strings.ToLower(e.Name)
		words := strings.Split(name, "_")
		var tags []string
		if t, ok := emojiTags[e.Name]; ok {
			tags = make([]string, len(t))
			for j, tag := range t {
				tags[j] = strings.ToLower(tag)
			}
		}
		idx.entries[i] = entry{
			name:  name,
			words: words,
			tags:  tags,
		}
	}
	return idx
}

// Search returns matching emoji indices ranked by relevance.
// Empty query returns nil (caller handles the empty/favorites case).
func (idx *Index) Search(query string) []Result {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return nil
	}

	// Also treat spaces as underscores for matching
	qNorm := strings.ReplaceAll(q, " ", "_")

	var results []Result
	for i, e := range idx.entries {
		score := idx.scoreEntry(e, q, qNorm)
		if score >= 0 {
			results = append(results, Result{EmojiIndex: i, Score: score})
		}
	}

	// Only run fuzzy matching if we got fewer than 10 non-fuzzy results
	// and query is long enough for fuzzy to be meaningful (short queries
	// produce too many spurious distance-1 matches against common short words)
	if len(results) < maxResultsForFuzzy && len(q) >= minQueryLenForFuzzy {
		// Build a set of already-matched indices for quick lookup
		matched := make(map[int]bool, len(results))
		for _, r := range results {
			matched[r.EmojiIndex] = true
		}

		maxDist := 1
		if len(q) >= minQueryLenForDist2 {
			maxDist = 2
		}

		for i, e := range idx.entries {
			if matched[i] {
				continue
			}
			score := idx.fuzzyScore(e, q, maxDist)
			if score >= 0 {
				results = append(results, Result{EmojiIndex: i, Score: score})
			}
		}
	}

	// Sort by score, then by name alphabetically for ties
	sort.Slice(results, func(a, b int) bool {
		if results[a].Score != results[b].Score {
			return results[a].Score < results[b].Score
		}
		return idx.entries[results[a].EmojiIndex].name < idx.entries[results[b].EmojiIndex].name
	})

	return results
}

// scoreEntry returns a non-fuzzy match score, or -1 if no match.
func (idx *Index) scoreEntry(e entry, q, qNorm string) int {
	best := -1

	// Check words for exact and prefix matches
	for _, w := range e.words {
		if w == q {
			return ScoreExactWord // can't do better
		}
		if strings.HasPrefix(w, q) && (best < 0 || ScorePrefixWord < best) {
			best = ScorePrefixWord
		}
	}

	// Substring match on full name (require 3+ chars to avoid noise)
	if len(q) >= minQueryLenForSubstring && (strings.Contains(e.name, q) || strings.Contains(e.name, qNorm)) {
		if best < 0 || ScoreSubstring < best {
			best = ScoreSubstring
		}
	}

	// Tag matches
	for _, tag := range e.tags {
		if tag == q {
			if best < 0 || ScoreExactTag < best {
				best = ScoreExactTag
			}
		} else if strings.HasPrefix(tag, q) {
			if best < 0 || ScorePrefixTag < best {
				best = ScorePrefixTag
			}
		}
	}

	return best
}

// fuzzyScore returns a fuzzy match score, or -1 if no match.
func (idx *Index) fuzzyScore(e entry, q string, maxDist int) int {
	best := -1

	// Fuzzy match on name words
	for _, w := range e.words {
		if len(w) < minWordLenForFuzzy {
			continue // too short for meaningful fuzzy matching
		}
		d := levenshtein(q, w, maxDist)
		if d == 1 {
			return ScoreFuzzyName1 // good enough
		}
		if d == 2 && maxDist >= 2 && (best < 0 || ScoreFuzzyName2 < best) {
			best = ScoreFuzzyName2
		}
	}

	// Fuzzy match on tags
	for _, tag := range e.tags {
		d := levenshtein(q, tag, 1) // only distance 1 for tags
		if d == 1 {
			if best < 0 || ScoreFuzzyTag1 < best {
				best = ScoreFuzzyTag1
			}
		}
	}

	return best
}
