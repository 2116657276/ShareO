package upload

import (
	"bytes"
	"testing"
)

func TestImageVisibilityAndHotCaches(t *testing.T) {
	ClearImageCaches()
	t.Cleanup(ClearImageCaches)

	key := "posts/medium/2026/12/08/sample.jpg"
	if _, ok := LookupImageVisibility(key); ok {
		t.Fatal("expected cold miss for visibility cache")
	}
	SetImageVisibility(key, true)
	if vis, ok := LookupImageVisibility(key); !ok || !vis {
		t.Fatalf("LookupImageVisibility = (%v, %v), want (true, true)", vis, ok)
	}
	InvalidateAllImageVisibility()
	if _, ok := LookupImageVisibility(key); ok {
		t.Fatal("expected miss after InvalidateAllImageVisibility")
	}

	// Bounded hot cache byte-budget eviction (~242B/entry -> 2 fit in 550B, 3rd evicts LRU).
	hc := newImageHotCache(550)
	hc.set("k1", bytes.Repeat([]byte("a"), 100), "image/jpeg", "e1")
	hc.set("k2", bytes.Repeat([]byte("b"), 100), "image/jpeg", "e2")
	if _, ok := hc.get("k1"); !ok {
		t.Fatal("expected k1 to still be present")
	}
	// k1 was touched so k2 should be evicted when k3 arrives.
	hc.set("k3", bytes.Repeat([]byte("c"), 100), "image/jpeg", "e3")
	if _, ok := hc.get("k2"); ok {
		t.Fatal("expected LRU k2 to be evicted under byte budget")
	}
	if got, ok := hc.get("k1"); !ok || len(got.Data) != 100 {
		t.Fatalf("expected k1 present, got ok=%v", ok)
	}
}
