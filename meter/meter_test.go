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

func TestMemorySeparatesLabelSets(t *testing.T) {
	meter := NewMemory()
	meter.AddLabels("llm_errors", 1, Label{"provider", "a"}, Label{"model", "m1"}, Label{"class", "error"})
	meter.AddLabels("llm_errors", 1, Label{"provider", "b"}, Label{"model", "m1"}, Label{"class", "error"})

	if got := meter.Labeled("llm_errors", Label{"provider", "a"}, Label{"model", "m1"}, Label{"class", "error"}); got != 1 {
		t.Fatalf("labeled a = %v, want 1", got)
	}
	if got := meter.Labeled("llm_errors", Label{"provider", "b"}, Label{"model", "m1"}, Label{"class", "error"}); got != 1 {
		t.Fatalf("labeled b = %v, want 1", got)
	}
	if got := meter.Labeled("llm_errors", Label{"provider", "a"}); got != 0 {
		t.Fatalf("partial label set = %v, want 0", got)
	}
	if got := meter.Value("llm_errors"); got != 2 {
		t.Fatalf("total = %v, want 2", got)
	}
}
