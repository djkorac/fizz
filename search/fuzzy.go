package search

import "sync"

// levenPool stores *[]int (not []int) to avoid an allocation for the
// interface boxing on each Get/Put.
var levenPool = sync.Pool{
	New: func() any {
		s := make([]int, 0, 64)
		return &s
	},
}

// levenshtein computes bounded edit distance between two strings.
// Returns the distance if within maxDist, or maxDist+1 if it exceeds the bound.
func levenshtein(a, b string, maxDist int) int {
	la, lb := len(a), len(b)
	if la == 0 {
		if lb > maxDist {
			return maxDist + 1
		}
		return lb
	}
	if lb == 0 {
		if la > maxDist {
			return maxDist + 1
		}
		return la
	}

	// Quick length check for early termination
	diff := la - lb
	if diff < 0 {
		diff = -diff
	}
	if diff > maxDist {
		return maxDist + 1
	}

	// Single-row DP — reuse buffer from pool to avoid per-call allocation.
	bufPtr := levenPool.Get().(*[]int)
	row := *bufPtr
	if cap(row) < lb+1 {
		row = make([]int, lb+1)
	} else {
		row = row[:lb+1]
	}
	defer func() {
		*bufPtr = row
		levenPool.Put(bufPtr)
	}()

	for j := range row {
		row[j] = j
	}

	for i := 1; i <= la; i++ {
		prev := row[0]
		row[0] = i
		rowMin := row[0]
		for j := 1; j <= lb; j++ {
			old := row[j]
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			ins := row[j] + 1
			del := row[j-1] + 1
			sub := prev + cost
			val := ins
			if del < val {
				val = del
			}
			if sub < val {
				val = sub
			}
			row[j] = val
			prev = old
			if val < rowMin {
				rowMin = val
			}
		}
		// Early termination: if minimum in this row exceeds maxDist, bail out
		if rowMin > maxDist {
			return maxDist + 1
		}
	}
	return row[lb]
}
