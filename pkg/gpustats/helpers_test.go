package gpustats

func ptrTo(v float64) *float64 { return &v }

func samePtr(a, b *float64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
