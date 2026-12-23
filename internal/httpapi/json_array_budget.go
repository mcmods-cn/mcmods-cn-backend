package httpapi

import (
	"encoding/json"
	"sort"
)

// Offsets include a virtual comma after each element. Empty brackets belong
// to the fixed envelope, so the last comma is excluded for any nonempty slice.
type jsonArraySizes []int

func jsonArrayPrefixSizes[T any](items []T) (jsonArraySizes, error) {
	sizes := make(jsonArraySizes, len(items)+1)
	for i := range items {
		raw, err := json.Marshal(items[i])
		if err != nil {
			return nil, err
		}
		sizes[i+1] = sizes[i] + len(raw) + 1
	}
	return sizes, nil
}
func (s jsonArraySizes) bytes(start, end int) int { return max(0, s[end]-s[start]-1) }
func largestJSONPrefix(s jsonArraySizes, budget int) int {
	return sort.Search(len(s)-1, func(i int) bool { return s.bytes(0, i+1) > budget })
}
