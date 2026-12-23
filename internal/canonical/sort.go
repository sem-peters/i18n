package canonical

import (
	"sort"
	"unicode/utf16"
)

func sortUTF16(values []string) {
	sortStringsUTF16(values)
}

func sortStringsUTF16(values []string) {
	sort.Slice(values, func(i, j int) bool { return utf16Less(values[i], values[j]) })
}

func utf16Less(left, right string) bool {
	leftUnits := utf16.Encode([]rune(left))
	rightUnits := utf16.Encode([]rune(right))
	for i := 0; i < len(leftUnits) && i < len(rightUnits); i++ {
		if leftUnits[i] != rightUnits[i] {
			return leftUnits[i] < rightUnits[i]
		}
	}
	return len(leftUnits) < len(rightUnits)
}
