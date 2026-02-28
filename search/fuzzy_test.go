package search

import "testing"

func TestLevenshtein(t *testing.T) {
	tests := []struct {
		name    string
		a, b    string
		maxDist int
		want    int
	}{
		// Base cases
		{"both empty", "", "", 2, 0},
		{"a empty", "", "abc", 5, 3},
		{"b empty", "abc", "", 5, 3},
		{"identical", "hello", "hello", 2, 0},

		// Single operations
		{"one substitution", "cat", "bat", 2, 1},
		{"one insertion", "cat", "cats", 2, 1},
		{"one deletion", "cats", "cat", 2, 1},

		// Classic example: kitten -> sitting (distance 3)
		{"kitten sitting", "kitten", "sitting", 5, 3},

		// Transpositions are NOT free (standard Levenshtein, not Damerau)
		{"transposition ab ba", "ab", "ba", 2, 2},
		{"transposition abc bac", "abc", "bac", 2, 2},

		// Bounded: actual distance exceeds maxDist
		{"exceeds bound by 1", "kitten", "sitting", 2, 3}, // actual=3, bound=2 → 3
		{"exceeds bound by 2", "kitten", "sitting", 1, 2}, // actual=3, bound=1 → 2

		// Length-diff early exit
		{"length diff exceeds bound", "abc", "abcdef", 2, 3}, // diff=3 > maxDist=2 → 3

		// Distance exactly at bound
		{"distance equals bound", "abc", "axc", 1, 1},

		// Longer strings
		{"saturday sunday", "saturday", "sunday", 5, 3},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := levenshtein(tc.a, tc.b, tc.maxDist)
			if got != tc.want {
				t.Errorf("levenshtein(%q, %q, %d) = %d, want %d",
					tc.a, tc.b, tc.maxDist, got, tc.want)
			}
		})
	}
}

// TestLevenshteinSymmetry verifies that d(a,b) == d(b,a) for a sample of pairs.
func TestLevenshteinSymmetry(t *testing.T) {
	pairs := [][2]string{
		{"kitten", "sitting"},
		{"abc", "ab"},
		{"", "hello"},
		{"saturday", "sunday"},
		{"ab", "ba"},
	}
	for _, p := range pairs {
		a, b := p[0], p[1]
		d1 := levenshtein(a, b, 10)
		d2 := levenshtein(b, a, 10)
		if d1 != d2 {
			t.Errorf("levenshtein(%q, %q) = %d but levenshtein(%q, %q) = %d (not symmetric)",
				a, b, d1, b, a, d2)
		}
	}
}

// TestLevenshteinPoolReuse exercises the sync.Pool path by calling levenshtein
// many times with varying string lengths to ensure buffer reuse doesn't corrupt results.
func TestLevenshteinPoolReuse(t *testing.T) {
	cases := [][2]string{
		{"abc", "abc"},
		{"", "x"},
		{"abcdef", "abcxef"},
		{"short", "shorter"},
		{"kitten", "sitting"},
	}
	want := []int{0, 1, 1, 2, 3}
	for rep := 0; rep < 20; rep++ {
		for i, c := range cases {
			got := levenshtein(c[0], c[1], 10)
			if got != want[i] {
				t.Errorf("rep %d: levenshtein(%q, %q) = %d, want %d",
					rep, c[0], c[1], got, want[i])
			}
		}
	}
}
