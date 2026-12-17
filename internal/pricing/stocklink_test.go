package pricing

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
)

func fp(f float64) *float64 { return &f }

func TestUnitFits(t *testing.T) {
	tests := []struct {
		item, stock string
		want        bool
	}{
		{"kg", "kg", true}, {"bird", "birds", true}, {"tray", "trays", true}, {"piece", "pieces", true},
		{"kg", "birds", false}, {"piece", "kg", false}, {"tray", "pieces", false},
	}
	for _, tt := range tests {
		if got := unitFits(tt.item, tt.stock); got != tt.want {
			t.Errorf("%s -> %s: got %v want %v", tt.item, tt.stock, got, tt.want)
		}
	}
}

func TestLinkValidate(t *testing.T) {
	id := uuid.New()
	tests := []struct {
		name     string
		in       linkIn
		itemUnit string
		wantErr  bool
	}{
		{"name and unit", linkIn{Name: "Chicken (whole)", Unit: "kg", YieldPercent: fp(65)}, "kg", false},
		{"unit alias", linkIn{Name: "Chicken", Unit: "kilo"}, "kg", false},
		{"by stock row id", linkIn{StockItemID: &id, YieldPercent: fp(100)}, "kg", false},
		{"no yield means 100", linkIn{Name: "Chicken", Unit: "kg"}, "kg", false},
		{"nothing given", linkIn{}, "kg", true},
		{"name without unit", linkIn{Name: "Chicken"}, "kg", true},
		{"bad unit", linkIn{Name: "Chicken", Unit: "litre"}, "kg", true},
		{"item in kg, stock in birds", linkIn{Name: "Chicken", Unit: "birds"}, "kg", true},
		{"yield 0", linkIn{Name: "Chicken", Unit: "kg", YieldPercent: fp(0)}, "kg", true},
		{"yield negative", linkIn{Name: "Chicken", Unit: "kg", YieldPercent: fp(-5)}, "kg", true},
		{"yield over 100", linkIn{Name: "Chicken", Unit: "kg", YieldPercent: fp(101)}, "kg", true},
		{"yield exactly 100", linkIn{Name: "Chicken", Unit: "kg", YieldPercent: fp(100)}, "kg", false},
		{"yield with decimals", linkIn{Name: "Chicken", Unit: "kg", YieldPercent: fp(62.5)}, "kg", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg := tt.in.validate(tt.itemUnit)
			if (msg != "") != tt.wantErr {
				t.Fatalf("message %q, wantErr=%v", msg, tt.wantErr)
			}
		})
	}
}

func TestOptLink(t *testing.T) {
	var p struct {
		L optLink `json:"stock_link"`
	}
	if err := json.Unmarshal([]byte(`{}`), &p); err != nil || p.L.Set {
		t.Fatalf("absent: %+v %v", p.L, err)
	}
	p = struct {
		L optLink `json:"stock_link"`
	}{}
	if err := json.Unmarshal([]byte(`{"stock_link":null}`), &p); err != nil || !p.L.Set || p.L.Value != nil {
		t.Fatalf("null: %+v %v", p.L, err)
	}
	p = struct {
		L optLink `json:"stock_link"`
	}{}
	if err := json.Unmarshal([]byte(`{"stock_link":{"name":"Chicken","unit":"kg","yield_percent":65}}`), &p); err != nil ||
		!p.L.Set || p.L.Value == nil || *p.L.Value.YieldPercent != 65 {
		t.Fatalf("object: %+v %v", p.L, err)
	}
	if err := json.Unmarshal([]byte(`{"stock_link":{"colour":"red"}}`), &p); err == nil {
		t.Fatal("unknown field inside stock_link must be rejected")
	}
}
