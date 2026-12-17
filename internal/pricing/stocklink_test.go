package pricing

import (
	"encoding/json"
	"math"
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
		{"kg", "birds", false}, {"piece", "kg", false}, {"kg", "trays", false}, {"tray", "kg", false},
		{"piece", "trays", true}, {"tray", "pieces", true}, {"bird", "trays", false},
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
		{"piece item from trays", linkIn{Name: "Egg", Unit: "trays", UnitsPerStockUnit: fp(30)}, "piece", false},
		{"piece item from trays, no factor", linkIn{Name: "Egg", Unit: "trays"}, "piece", false},
		{"tray item from pieces", linkIn{Name: "Egg", Unit: "pieces"}, "tray", false},
		{"kg item from trays", linkIn{Name: "Egg", Unit: "trays"}, "kg", true},
		{"units 0", linkIn{Name: "Egg", Unit: "trays", UnitsPerStockUnit: fp(0)}, "piece", true},
		{"units negative", linkIn{Name: "Egg", Unit: "trays", UnitsPerStockUnit: fp(-30)}, "piece", true},
		{"units rounds to 0", linkIn{Name: "Egg", Unit: "trays", UnitsPerStockUnit: fp(0.0000004)}, "piece", true},
		{"yield 65 with units 1", linkIn{Name: "Chicken", Unit: "kg", YieldPercent: fp(65), UnitsPerStockUnit: fp(1)}, "kg", false},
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

func TestDefaultUnitsPer(t *testing.T) {
	if got := defaultUnitsPer("piece", "trays"); got != 30 {
		t.Errorf("piece from trays: %v", got)
	}
	if got := defaultUnitsPer("tray", "pieces"); got < 0.03333 || got > 0.03334 {
		t.Errorf("tray from pieces: %v", got)
	}
	if got := defaultUnitsPer("kg", "kg"); got != 1 {
		t.Errorf("kg: %v", got)
	}
}

func TestCleanUnitsPer(t *testing.T) {
	if v, msg := cleanUnitsPer(fp(30.1234549)); msg != "" || v != 30.123455 {
		t.Errorf("%v %q", v, msg)
	}
	if _, msg := cleanUnitsPer(fp(0)); msg != "units_per_stock_unit must be more than 0" {
		t.Errorf("zero: %q", msg)
	}
	if _, msg := cleanUnitsPer(nil); msg != "" {
		t.Errorf("nil: %q", msg)
	}
}

func TestBirdFromKgStock(t *testing.T) {
	if !unitFits("bird", "kg") {
		t.Fatal("a bird should fit kg stock")
	}
	l := &linkIn{Name: "Broiler", Unit: "kg"}
	if msg := l.validate("bird"); msg == "" {
		t.Fatal("a bird from kg stock needs units_per_stock_unit")
	}
	per := 1 / 1.5 // 1.5 kg a bird
	l = &linkIn{Name: "Broiler", Unit: "kg", UnitsPerStockUnit: &per}
	if msg := l.validate("bird"); msg != "" {
		t.Fatalf("valid bird link rejected: %s", msg)
	}
	if got, _ := cleanUnitsPer(&per); got != 0.666667 {
		t.Fatalf("birds per kg kept as %v, want 0.666667", got)
	}
	// 2 birds at 100% yield take 2 / 0.666667 = 3 kg (rounded to 4 places like the bill does)
	if kg := math.Round(2/0.666667*10000) / 10000; kg != 3.0000 && kg != 3.0001 {
		t.Fatalf("2 birds = %v kg", kg)
	}
}
