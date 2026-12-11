package vendors

import (
	"maps"
	"slices"
)

// Names returns the names of the network vendors, sorted.
func Names() []string { return slices.Sorted(maps.Keys(all)) }
