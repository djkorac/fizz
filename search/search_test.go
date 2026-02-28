package search

import "testing"

// helper to build an Index from raw entries (no assets dependency).
func testIndex(entries []entry) *Index {
	return &Index{entries: entries}
}

func TestScoreEntry(t *testing.T) {
	tests := []struct {
		name  string
		entry entry
		query string
		want  int
	}{
		// Exact word match
		{
			name:  "exact word",
			entry: entry{name: "angry_face", words: []string{"angry", "face"}},
			query: "angry",
			want:  ScoreExactWord,
		},
		// Prefix word match
		{
			name:  "prefix word",
			entry: entry{name: "ringed_planet", words: []string{"ringed", "planet"}},
			query: "plane",
			want:  ScorePrefixWord,
		},
		// Substring match
		{
			name:  "substring in name",
			entry: entry{name: "airplane", words: []string{"airplane"}},
			query: "plane",
			want:  ScoreSubstring,
		},
		// Substring too short (2 chars) — use a name where "ai" is a substring
		// but NOT a word prefix, so only the length gate matters.
		{
			name:  "substring requires 3+ chars",
			entry: entry{name: "chair", words: []string{"chair"}},
			query: "ai",
			want:  -1,
		},
		// Exact tag match
		{
			name:  "exact tag",
			entry: entry{name: "fire", words: []string{"fire"}, tags: []string{"hot", "lit"}},
			query: "lit",
			want:  ScoreExactTag,
		},
		// Prefix tag match
		{
			name: "prefix tag",
			entry: entry{
				name:  "globe_showing_americas",
				words: []string{"globe", "showing", "americas"},
				tags:  []string{"world", "earth", "planet", "map"},
			},
			query: "plane",
			want:  ScorePrefixTag,
		},
		// No match
		{
			name:  "no match",
			entry: entry{name: "banana", words: []string{"banana"}},
			query: "plane",
			want:  -1,
		},
		// Best score wins: prefix word (100) beats substring (200)
		{
			name:  "prefix word beats substring",
			entry: entry{name: "ringed_planet", words: []string{"ringed", "planet"}},
			query: "plane",
			want:  ScorePrefixWord, // 100, not Substring 200
		},
		// Exact tag (300) doesn't override better substring (200)
		{
			name:  "substring beats exact tag",
			entry: entry{name: "airplane", words: []string{"airplane"}, tags: []string{"fly", "travel", "plane", "flight"}},
			query: "plane",
			want:  ScoreSubstring, // 200 beats ExactTag 300
		},
		// Space-underscore normalization
		{
			name:  "space treated as underscore",
			entry: entry{name: "hot_dog", words: []string{"hot", "dog"}},
			query: "hot dog",
			want:  ScoreSubstring,
		},
	}

	idx := testIndex(nil) // entries not used by scoreEntry
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			qNorm := tc.query
			// replicate the normalization Search does
			if idx != nil {
				qNorm = replaceSpaces(tc.query)
			}
			got := idx.scoreEntry(tc.entry, tc.query, qNorm)
			if got != tc.want {
				t.Errorf("scoreEntry(%q, %q) = %d, want %d", tc.entry.name, tc.query, got, tc.want)
			}
		})
	}
}

func replaceSpaces(s string) string {
	out := make([]byte, len(s))
	for i := range s {
		if s[i] == ' ' {
			out[i] = '_'
		} else {
			out[i] = s[i]
		}
	}
	return string(out)
}

func TestFuzzyScore(t *testing.T) {
	idx := testIndex(nil)

	tests := []struct {
		name    string
		entry   entry
		query   string
		maxDist int
		want    int
	}{
		// Distance 1 name match
		{
			name:    "name distance 1",
			entry:   entry{name: "potted_plant", words: []string{"potted", "plant"}},
			query:   "plane",
			maxDist: 2,
			want:    ScoreFuzzyName1,
		},
		// Distance 2 name match ("happy" vs "hippo": a→i, y→o)
		{
			name:    "name distance 2",
			entry:   entry{name: "hippo", words: []string{"hippo"}},
			query:   "happy",
			maxDist: 2,
			want:    ScoreFuzzyName2,
		},
		// Sentinel not treated as distance 2 when maxDist=1
		{
			name:    "sentinel not misinterpreted as distance 2",
			entry:   entry{name: "red_heart", words: []string{"red", "heart"}},
			query:   "plane",
			maxDist: 1,
			want:    -1,
		},
		// True distance 2 rejected when maxDist=1
		{
			name:    "distance 2 rejected when maxDist 1",
			entry:   entry{name: "hippo", words: []string{"hippo"}},
			query:   "happy",
			maxDist: 1,
			want:    -1,
		},
		// Short words (len <= 2) skipped
		{
			name:    "short words skipped",
			entry:   entry{name: "a_ok", words: []string{"a", "ok"}},
			query:   "ox",
			maxDist: 2,
			want:    -1,
		},
		// Tag fuzzy distance 1
		{
			name:    "tag distance 1",
			entry:   entry{name: "cactus", words: []string{"cactus"}, tags: []string{"desert", "plant", "prickly"}},
			query:   "plane",
			maxDist: 2,
			want:    ScoreFuzzyTag1,
		},
		// Tag fuzzy distance 2 not matched (tags only allow distance 1)
		{
			name:    "tag distance 2 rejected",
			entry:   entry{name: "something", words: []string{"something"}, tags: []string{"abcde"}},
			query:   "axcye",
			maxDist: 2,
			want:    -1,
		},
		// No match at all
		{
			name:    "no fuzzy match",
			entry:   entry{name: "banana", words: []string{"banana"}},
			query:   "plane",
			maxDist: 2,
			want:    -1,
		},
		// Name distance 1 beats tag distance 1
		{
			name:    "name dist 1 returned before checking tags",
			entry:   entry{name: "potted_plant", words: []string{"potted", "plant"}, tags: []string{"plant"}},
			query:   "plane",
			maxDist: 2,
			want:    ScoreFuzzyName1, // 500, not FuzzyTag1 700
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := idx.fuzzyScore(tc.entry, tc.query, tc.maxDist)
			if got != tc.want {
				t.Errorf("fuzzyScore(%q, %q, %d) = %d, want %d",
					tc.entry.name, tc.query, tc.maxDist, got, tc.want)
			}
		})
	}
}

func TestSearchRanking(t *testing.T) {
	// Build a minimal index with entries that exercise all score tiers.
	entries := []entry{
		{name: "airplane", words: []string{"airplane"}, tags: []string{"fly", "travel", "plane", "flight"}},
		{name: "small_airplane", words: []string{"small", "airplane"}},
		{name: "ringed_planet", words: []string{"ringed", "planet"}},
		{
			name:  "globe_showing_americas",
			words: []string{"globe", "showing", "americas"},
			tags:  []string{"world", "earth", "planet", "map"},
		},
		{name: "1st_place_medal", words: []string{"1st", "place", "medal"}, tags: []string{"winner", "award", "achievement"}},
		{name: "potted_plant", words: []string{"potted", "plant"}, tags: []string{"plant"}},
		{name: "banana", words: []string{"banana"}},
	}
	idx := testIndex(entries)

	results := idx.Search("plane")

	// Collect result names in order
	names := make([]string, len(results))
	scores := make([]int, len(results))
	for i, r := range results {
		names[i] = entries[r.EmojiIndex].name
		scores[i] = r.Score
	}

	// banana should not appear at all
	for _, n := range names {
		if n == "banana" {
			t.Errorf("banana should not match 'plane', got results: %v", names)
		}
	}

	// Verify scores are non-decreasing (sorted)
	for i := 1; i < len(scores); i++ {
		if scores[i] < scores[i-1] {
			t.Errorf("results not sorted: score[%d]=%d < score[%d]=%d\norder: %v\nscores: %v",
				i, scores[i], i-1, scores[i-1], names, scores)
			break
		}
	}

	// Verify specific ranking: airplanes before medals, medals before plants
	posOf := map[string]int{}
	for i, n := range names {
		posOf[n] = i
	}

	assertBefore := func(a, b string) {
		t.Helper()
		pa, oka := posOf[a]
		pb, okb := posOf[b]
		if !oka {
			t.Errorf("%q not found in results: %v", a, names)
			return
		}
		if !okb {
			t.Errorf("%q not found in results: %v", b, names)
			return
		}
		if pa >= pb {
			t.Errorf("expected %q (pos %d, score %d) before %q (pos %d, score %d)\norder: %v",
				a, pa, scores[pa], b, pb, scores[pb], names)
		}
	}

	assertBefore("airplane", "1st_place_medal")
	assertBefore("airplane", "potted_plant")
	assertBefore("small_airplane", "1st_place_medal")
	assertBefore("globe_showing_americas", "1st_place_medal")
	assertBefore("1st_place_medal", "potted_plant") // FuzzyName1 (500) < FuzzyTag1 (700)
}

func TestSearchEmpty(t *testing.T) {
	idx := testIndex([]entry{
		{name: "banana", words: []string{"banana"}},
	})

	if results := idx.Search(""); results != nil {
		t.Errorf("Search(\"\") = %v, want nil", results)
	}
	if results := idx.Search("   "); results != nil {
		t.Errorf("Search(\"   \") = %v, want nil", results)
	}
}
