package catalog

import (
	"testing"

	"github.com/k0stett/teleboyankeeper/internal/store"
)

func TestExactReturnsOldest(t *testing.T) {
	t.Parallel()
	c := New()
	c.Replace([]store.Feature{
		{MessageID: 20, PixelHash: "same"},
		{MessageID: 10, PixelHash: "same"},
	})
	got, ok := c.Exact("same")
	if !ok || got.MessageID != 10 {
		t.Fatalf("exact = %#v, %v", got, ok)
	}
}

func TestCandidatesAreRanked(t *testing.T) {
	t.Parallel()
	c := New()
	c.Replace([]store.Feature{
		{MessageID: 2, PHash: 0b1111, DHash: 0},
		{MessageID: 1, PHash: 0b0001, DHash: 0},
	})
	got := c.Candidates(0, 0, 4, 4, 10)
	if len(got) != 2 || got[0].MessageID != 1 {
		t.Fatalf("candidates = %#v", got)
	}
}

func TestSearchUsesInclusiveANDThresholdsAndReportsStats(t *testing.T) {
	t.Parallel()
	c := New()
	c.Replace([]store.Feature{
		{MessageID: 1, PHash: 0b0011, DHash: 0b0011}, // exactly on both boundaries
		{MessageID: 2, PHash: 0b0111, DHash: 0},      // pHash rejects
		{MessageID: 3, PHash: 0, DHash: 0b0111},      // dHash rejects
	})

	got, stats := c.Search(0, 0, 2, 2, 10)
	if len(got) != 1 || got[0].Feature.MessageID != 1 {
		t.Fatalf("candidates = %#v", got)
	}
	if stats.CatalogSize != 3 || stats.PHashCandidates != 2 || stats.DHashCandidates != 2 || stats.HashCandidates != 1 {
		t.Fatalf("stats = %#v", stats)
	}
}

func TestSearchReportsLimitAndNearestRejectedCandidate(t *testing.T) {
	t.Parallel()
	c := New()
	c.Replace([]store.Feature{
		{MessageID: 1, PHash: 0, DHash: 0},
		{MessageID: 2, PHash: 1, DHash: 0},
	})
	got, stats := c.Search(0, 0, 1, 1, 1)
	if len(got) != 1 || !stats.CandidateLimitReached || stats.HashCandidates != 2 {
		t.Fatalf("candidates = %#v, stats = %#v", got, stats)
	}

	c.Replace([]store.Feature{
		{MessageID: 10, PHash: 0, DHash: 0b0111},
		{MessageID: 20, PHash: 1, DHash: 1},
	})
	got, stats = c.Search(0, 0, 0, 0, 10)
	if len(got) != 0 || !stats.HasNearest || stats.Nearest.Feature.MessageID != 20 {
		t.Fatalf("candidates = %#v, nearest stats = %#v", got, stats)
	}
}

func TestDeletionRemovesExactMatch(t *testing.T) {
	t.Parallel()
	c := New()
	c.Replace([]store.Feature{{MessageID: 9, Filename: "9.png", PixelHash: "same"}})
	c.Upsert(store.Feature{MessageID: 9, Deleted: true})
	if c.Count() != 0 {
		t.Fatalf("count after deletion = %d", c.Count())
	}
	if _, ok := c.Exact("same"); ok {
		t.Fatal("deleted image remains in exact index")
	}
}
