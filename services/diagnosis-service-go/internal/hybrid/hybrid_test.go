package hybrid

import "testing"

type item struct{ id string }

func (i item) ID() string { return i.id }

func TestFuseMergesAndDedupes(t *testing.T) {
	vector := []item{{"c1"}, {"c2"}, {"c3"}}
	keyword := []item{{"c2"}, {"c4"}}

	fused := Fuse(vector, keyword, 60, 10)

	if len(fused) != 4 {
		t.Fatalf("expected 4 unique fused items, got %d", len(fused))
	}
	// c2 is in both lists → highest RRF score
	if fused[0].Item.id != "c2" {
		t.Fatalf("expected c2 first, got %s", fused[0].Item.id)
	}
	if fused[0].Source != "hybrid" {
		t.Fatalf("expected source hybrid, got %s", fused[0].Source)
	}
	for _, f := range fused {
		if f.Item.id == "c4" && f.Source != "keyword" {
			t.Fatalf("c4 should be keyword-only, got %s", f.Source)
		}
	}
	for i := 0; i < len(fused)-1; i++ {
		if fused[i].Score < fused[i+1].Score {
			t.Fatalf("scores not descending at %d", i)
		}
	}
}

func TestFuseLimitAndEmpty(t *testing.T) {
	if got := Fuse([]item{}, []item{}, 60, 8); len(got) != 0 {
		t.Fatalf("expected empty, got %d", len(got))
	}
	fused := Fuse([]item{{"a"}, {"b"}}, nil, 60, 1)
	if len(fused) != 1 {
		t.Fatalf("expected limit 1, got %d", len(fused))
	}
}
