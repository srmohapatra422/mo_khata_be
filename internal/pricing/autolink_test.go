package pricing

import (
	"testing"

	"mohisab-api/internal/names"
)

func cand(name, unit string) stockCand {
	return stockCand{Name: name, Norm: names.NormalizeName(name), Unit: unit}
}

func TestGuessLink(t *testing.T) {
	stock := []stockCand{
		cand("Broiler", "kg"), cand("Colour bird", "kg"), cand("Egg", "trays"),
		cand("White egg", "trays"), cand("Rohu", "kg"), cand("Hilsa", "kg"),
	}
	tests := []struct {
		item, unit string
		want       string // stock name, "" = no link
		yield      float64
		units      float64
	}{
		{"Broiler · Whole", "kg", "Broiler", 100, 1},
		{"Broiler with skin", "kg", "Broiler", 75, 1},
		{"Broiler Without Skin", "kg", "Broiler", 65, 1},
		{"Broiler · Skinless", "kg", "Broiler", 65, 1},
		{"Color bird with skin", "kg", "Colour bird", 75, 1},
		{"Brown egg", "piece", "Egg", 100, 30},
		{"White egg", "piece", "White egg", 100, 30},
		{"Rohu cut piece", "kg", "Rohu", 100, 1},
		{"Hilsa whole", "kg", "Hilsa", 100, 1},
		{"Mutton", "kg", "", 0, 0},
		{"Broiler", "bird", "", 0, 0}, // stock is in kg, birds do not fit
	}
	for _, tc := range tests {
		got, ok := guessLink(tc.item, tc.unit, stock)
		if tc.want == "" {
			if ok {
				t.Errorf("%q: linked to %q, want no link", tc.item, *got.Name)
			}
			continue
		}
		if !ok || *got.Name != tc.want || got.Yield != tc.yield || got.Units != tc.units {
			t.Errorf("%q: got %+v ok=%v, want %s yield %v units %v", tc.item, got, ok, tc.want, tc.yield, tc.units)
		}
	}
}

func TestGuessLinkAmbiguous(t *testing.T) {
	two := []stockCand{cand("Brown egg", "trays"), cand("White egg", "trays")}
	if _, ok := guessLink("Egg", "piece", two); ok {
		t.Error("Egg should not link when two egg stocks exist")
	}
	both := []stockCand{cand("Egg", "trays"), cand("Egg", "pieces")}
	got, ok := guessLink("Egg", "piece", both)
	if !ok || *got.Unit != "pieces" {
		t.Errorf("same-kind unit should win, got %+v", got)
	}
}
