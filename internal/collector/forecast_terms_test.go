package collector

import "testing"

func TestFixKiteTerms(t *testing.T) {
	got := fixKiteTerms("No significant browsing window is expected later. Browsing conditions: weak.")
	want := "No significant kiting window is expected later. Kiting conditions: weak."
	if got != want {
		t.Fatalf("got %q", got)
	}
}
