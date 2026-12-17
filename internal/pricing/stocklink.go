package pricing

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"mohisab-api/internal/db"
	"mohisab-api/internal/httpx"
	"mohisab-api/internal/names"
	"mohisab-api/internal/stock"
)

// linkIn links a price item to the stock it is sold from. Send either stock_item_id (a row from
// GET /v1/stock) or name + unit. yield_percent is how much of the item one unit of stock gives:
// 100 for whole chicken sold as it is, 65 for skinless meat from whole chicken.
type linkIn struct {
	StockItemID  *uuid.UUID `json:"stock_item_id"`
	Name         string     `json:"name"`
	Unit         string     `json:"unit"`
	YieldPercent *float64   `json:"yield_percent"`
	// UnitsPerStockUnit is how many sold units one stock unit gives (a tray of eggs = 30 pieces).
	// Left out it is 1, or the usual 30 for piece-from-trays / 1/30 for tray-from-pieces.
	UnitsPerStockUnit *float64 `json:"units_per_stock_unit"`
}

// optLink is a JSON field that can be absent, null, or an object.
type optLink struct {
	Set   bool
	Value *linkIn
}

func (o *optLink) UnmarshalJSON(b []byte) error {
	o.Set = true
	if string(b) == "null" {
		return nil
	}
	var l linkIn
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&l); err != nil {
		return err
	}
	o.Value = &l
	return nil
}

// piecesPerTray is the usual egg tray, used when a piece item is linked to tray stock (or the reverse)
// and units_per_stock_unit is not sent.
const piecesPerTray = 30

// unitFits reports whether an item sold by itemUnit (kg, bird, tray, piece) can come from stock kept
// in stockUnit (kg, birds, trays, pieces): the same kind of unit, pieces from trays, trays from pieces,
// or whole birds from stock kept in kg (needs the birds per kg, see needsExplicitUnits).
func unitFits(itemUnit, stockUnit string) bool {
	su := stock.UnitFromItemUnit(itemUnit)
	return su == stockUnit || (itemUnit == "piece" && stockUnit == "trays") || (itemUnit == "tray" && stockUnit == "pieces") ||
		(itemUnit == "bird" && stockUnit == "kg")
}

// needsExplicitUnits is true when no sensible default exists for units_per_stock_unit: a bird sold from
// stock kept in kg depends on the shop's average bird weight (1.5 kg a bird = 1/1.5 = 0.666667 birds per kg).
func needsExplicitUnits(itemUnit, stockUnit string) bool {
	return itemUnit == "bird" && stockUnit == "kg"
}

const needsBirdsPerKg = "units_per_stock_unit is required for a bird sold from kg stock: birds per kg, which is 1 divided by the average weight of a bird in kg"

// defaultUnitsPer is units_per_stock_unit when none is sent.
func defaultUnitsPer(itemUnit, stockUnit string) float64 {
	switch {
	case itemUnit == "piece" && stockUnit == "trays":
		return piecesPerTray
	case itemUnit == "tray" && stockUnit == "pieces":
		return 1.0 / piecesPerTray
	}
	return 1
}

// cleanUnitsPer checks a sent units_per_stock_unit and rounds it to 6 decimals (what the column keeps,
// so 1/1.5 birds per kg stays exact enough). "" means fine.
func cleanUnitsPer(v *float64) (float64, string) {
	if v == nil {
		return 0, ""
	}
	r := math.Round(*v*1e6) / 1e6
	if math.IsNaN(*v) || math.IsInf(*v, 0) || r <= 0 {
		return 0, "units_per_stock_unit must be more than 0"
	}
	if r > 1e6 {
		return 0, "units_per_stock_unit is too large"
	}
	return r, ""
}

// validate returns a message for the first problem, or "". itemUnit is the unit the item is sold in.
func (l *linkIn) validate(itemUnit string) string {
	l.Name = strings.TrimSpace(l.Name)
	if l.StockItemID == nil {
		if l.Name == "" || names.NormalizeName(l.Name) == "" {
			return "stock_link needs stock_item_id, or name and unit"
		}
		if utf8.RuneCountInString(l.Name) > maxNameLen {
			return "stock_link name is too long"
		}
		u, ok := stock.NormalizeUnit(l.Unit)
		if !ok {
			return "stock_link unit must be kg, birds, trays or pieces"
		}
		l.Unit = u
		if !unitFits(itemUnit, u) {
			return "unit " + itemUnit + " does not fit the stock unit " + u
		}
		if needsExplicitUnits(itemUnit, u) && l.UnitsPerStockUnit == nil {
			return needsBirdsPerKg
		}
	}
	if l.YieldPercent != nil && (math.IsNaN(*l.YieldPercent) || *l.YieldPercent <= 0 || *l.YieldPercent > 100) {
		return "yield_percent must be more than 0 and at most 100"
	}
	if _, msg := cleanUnitsPer(l.UnitsPerStockUnit); msg != "" {
		return msg
	}
	return ""
}

// linkVals is what is stored on the item. Name and Unit are nil when there is no link.
type linkVals struct {
	Name  *string
	Unit  *string
	Yield float64
	Units float64 // units_per_stock_unit
}

// resolveLink turns the request into what is stored. A nil link means "not linked".
// With stock_item_id the stock row gives the name and unit, and the item's unit must fit it.
func resolveLink(ctx context.Context, q db.Querier, shopID uuid.UUID, in *linkIn, itemUnit string) (linkVals, error) {
	if in == nil {
		return linkVals{Yield: 100, Units: 1}, nil
	}
	out := linkVals{Yield: 100, Units: 1}
	if in.YieldPercent != nil {
		out.Yield = math.Round(*in.YieldPercent*100) / 100
	}
	units, _ := cleanUnitsPer(in.UnitsPerStockUnit)
	if in.StockItemID == nil {
		out.Name, out.Unit = &in.Name, &in.Unit
		out.Units = units
		if in.UnitsPerStockUnit == nil {
			out.Units = defaultUnitsPer(itemUnit, in.Unit)
		}
		return out, nil
	}
	var name, unit string
	err := q.QueryRow(ctx, `select name, unit from stock_items where id = $1 and shop_id = $2 and active`, *in.StockItemID, shopID).Scan(&name, &unit)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, httpx.BadRequest("stock_link: unknown stock item")
	}
	if err != nil {
		return out, err
	}
	if !unitFits(itemUnit, unit) {
		return out, httpx.BadRequest("unit " + itemUnit + " does not fit the stock unit " + unit)
	}
	if needsExplicitUnits(itemUnit, unit) && in.UnitsPerStockUnit == nil {
		return out, httpx.BadRequest(needsBirdsPerKg)
	}
	out.Name, out.Unit = &name, &unit
	out.Units = units
	if in.UnitsPerStockUnit == nil {
		out.Units = defaultUnitsPer(itemUnit, unit)
	}
	return out, nil
}
