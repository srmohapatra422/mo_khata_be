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

// unitFits reports whether an item sold by itemUnit (kg, bird, tray, piece) can come from stock kept
// in stockUnit (kg, birds, trays, pieces). Weights must meet weights, birds meet birds, and so on.
func unitFits(itemUnit, stockUnit string) bool {
	return stock.UnitFromItemUnit(itemUnit) == stockUnit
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
	}
	if l.YieldPercent != nil && (math.IsNaN(*l.YieldPercent) || *l.YieldPercent <= 0 || *l.YieldPercent > 100) {
		return "yield_percent must be more than 0 and at most 100"
	}
	return ""
}

// linkVals is what is stored on the item. Name and Unit are nil when there is no link.
type linkVals struct {
	Name  *string
	Unit  *string
	Yield float64
}

// resolveLink turns the request into what is stored. A nil link means "not linked".
// With stock_item_id the stock row gives the name and unit, and the item's unit must fit it.
func resolveLink(ctx context.Context, q db.Querier, shopID uuid.UUID, in *linkIn, itemUnit string) (linkVals, error) {
	if in == nil {
		return linkVals{Yield: 100}, nil
	}
	out := linkVals{Yield: 100}
	if in.YieldPercent != nil {
		out.Yield = math.Round(*in.YieldPercent*100) / 100
	}
	if in.StockItemID == nil {
		out.Name, out.Unit = &in.Name, &in.Unit
		return out, nil
	}
	var name, unit string
	err := q.QueryRow(ctx, `select name, unit from stock_items where id = $1 and shop_id = $2`, *in.StockItemID, shopID).Scan(&name, &unit)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, httpx.BadRequest("stock_link: unknown stock item")
	}
	if err != nil {
		return out, err
	}
	if !unitFits(itemUnit, unit) {
		return out, httpx.BadRequest("unit " + itemUnit + " does not fit the stock unit " + unit)
	}
	out.Name, out.Unit = &name, &unit
	return out, nil
}
