package meter

import "testing"

func TestMemoryAccumulatesValues(t *testing.T) {
	meter := NewMemory()
	meter.Add("requests", 1)
	meter.Add("requests", 2)
	meter.Add("tokens", 4)

	if got := meter.Value("requests"); got != 3 {
		t.Fatalf("requests = %v, want 3", got)
	}
	if got := meter.Value("tokens"); got != 4 {
		t.Fatalf("tokens = %v, want 4", got)
	}
	if got := meter.Value("missing"); got != 0 {
		t.Fatalf("missing = %v, want 0", got)
	}
}
