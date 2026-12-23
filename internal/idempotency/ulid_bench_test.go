package idempotency

import "testing"

func BenchmarkULIDString(b *testing.B) {
	u, _ := NewULID(1767225600000, [10]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10})
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = u.String()
	}
}

func BenchmarkParseULID(b *testing.B) {
	s := "01KDVDNA000000000000000000"
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = ParseULID(s)
	}
}
