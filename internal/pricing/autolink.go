package pricing

import (
	"context"
	"math"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"mohisab-api/internal/auth"
	"mohisab-api/internal/db"
	"mohisab-api/internal/httpx"
	"mohisab-api/internal/names"
)

// Auto-linking: a price item such as "Broiler · Skinless" or "Brown egg" is tied to the stock item it
// is sold from ("Broiler", "Egg") when it is created, so a bill reduces that stock without depending on
// the bill line name matching the stock name.

// noiseTokens describe the form an item is sold in, not what it is. They are ignored when comparing
// an item name with a stock name ("Skinless chicken" == "Chicken (whole)").
var noiseTokens = map[string]bool{
	"whole": true, "live": true, "fresh": true, "raw": true, "with": true, "without": true, "no": true,
	"skin": true, "skinless": true, "boneless": true, "cut": true, "piece": true, "pc": true, "pcs": true,
	"kg": true, "per": true,
}

type stockCand struct {
	Name, Norm, Unit string
	// AvgBirdKg is the average weight of one bird (kg) when the owner gave bird counts with the stock, else 0.
	AvgBirdKg float64
}

// shopStock lists the distinct active stock items of the shop (the same name at two locations counts once).
func shopStock(ctx context.Context, q db.Querier, shopID uuid.UUID) ([]stockCand, error) {
	rows, err := q.Query(ctx, `select (array_agg(name order by updated_at desc))[1], name_norm, unit,
		       case when sum(bird_count) > 0 then (sum(bird_kg) / sum(bird_count))::float8 else 0 end
		from stock_items where shop_id = $1 and active group by name_norm, unit order by name_norm, unit`, shopID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []stockCand
	for rows.Next() {
		var c stockCand
		if err := rows.Scan(&c.Name, &c.Norm, &c.Unit, &c.AvgBirdKg); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// isNoise compares after the same folding NormalizeName applies ("skinless" becomes "skinles").
func isNoise(t string) bool { return noiseTokens[t] || noiseTokens[t+"s"] }

func coreTokens(norm string) []string {
	var out []string
	for _, t := range strings.Fields(norm) {
		if t == "color" {
			t = "colour"
		}
		if isNoise(t) {
			continue
		}
		out = append(out, t)
	}
	return out
}

func sameToken(a, b string) bool {
	if a == b {
		return true
	}
	return len([]rune(a)) >= 5 && len([]rune(b)) >= 5 && names.Near(a, b)
}

// subset reports whether every token of sub is in all.
func subset(sub, all []string) bool {
	if len(sub) == 0 {
		return false
	}
	for _, s := range sub {
		found := false
		for _, a := range all {
			if sameToken(s, a) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// guessYield suggests how much sellable item one kg of stock gives, from the form named in the item.
func guessYield(itemName, itemUnit string) float64 {
	if itemUnit != "kg" {
		return 100
	}
	n := " " + names.NormalizeName(itemName) + " "
	switch {
	case strings.Contains(n, " skinles "), strings.Contains(n, " without skin "), strings.Contains(n, " no skin "):
		return 65
	case strings.Contains(n, " with skin "), strings.Contains(n, " withskin "):
		return 75
	}
	return 100
}

// guessLink picks the stock an item is sold from. ok is false when nothing fits or two different stock
// items fit equally well (the owner then picks one).
func guessLink(itemName, itemUnit string, cands []stockCand) (linkVals, bool) {
	itemToks := coreTokens(names.NormalizeName(itemName))
	var best *stockCand
	bestScore, ambiguous := 0, false
	for i := range cands {
		c := cands[i]
		if !unitFits(itemUnit, c.Unit) {
			continue
		}
		if needsExplicitUnits(itemUnit, c.Unit) && !(c.AvgBirdKg > 0) {
			continue // a bird from kg stock needs the average bird weight: known from a bird count, or set by the owner
		}
		toks := coreTokens(c.Norm)
		if !subset(toks, itemToks) {
			continue
		}
		score := len(toks) * 2
		if stockUnitKind(itemUnit) == c.Unit {
			score++ // the same kind of unit beats a tray/piece conversion
		}
		switch {
		case score > bestScore:
			best, bestScore, ambiguous = &cands[i], score, false
		case score == bestScore && best != nil && best.Norm != c.Norm:
			ambiguous = true
		}
	}
	if best == nil || ambiguous {
		return linkVals{}, false
	}
	name, unit := best.Name, best.Unit
	units := defaultUnitsPer(itemUnit, unit)
	if needsExplicitUnits(itemUnit, unit) {
		units = math.Round(1/best.AvgBirdKg*1e6) / 1e6 // birds per kg
	}
	return linkVals{Name: &name, Unit: &unit, Yield: guessYield(itemName, itemUnit), Units: units}, true
}

func stockUnitKind(itemUnit string) string {
	switch itemUnit {
	case "bird":
		return "birds"
	case "tray":
		return "trays"
	case "piece":
		return "pieces"
	}
	return "kg"
}

// ---------- POST /v1/prices/auto-link ----------

type autoLinkItem struct {
	ItemID uuid.UUID     `json:"item_id"`
	Name   string        `json:"name"`
	Unit   string        `json:"unit"`
	Link   *stockLinkOut `json:"stock_link,omitempty"`
}

// AutoLink (owner, cashier) links every active item that has no stock link yet to the stock it is sold
// from, when exactly one stock item fits. It fixes shops whose prices were set before the stock link existed.
// Response: {"linked":[...], "unlinked":[...]}; "unlinked" items need the owner to pick a stock item.
func (h Handler) AutoLink(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	m := auth.MemberOf(ctx)
	tx, err := h.DB.Begin(ctx)
	if err != nil {
		httpx.Fail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	cands, err := shopStock(ctx, tx, m.ShopID)
	if err != nil {
		httpx.Fail(w, err)
		return
	}
	rows, err := tx.Query(ctx, `select id, name, unit from items where shop_id = $1 and active and stock_name is null order by name`, m.ShopID)
	if err != nil {
		httpx.Fail(w, err)
		return
	}
	var todo []autoLinkItem
	for rows.Next() {
		var it autoLinkItem
		if err := rows.Scan(&it.ItemID, &it.Name, &it.Unit); err != nil {
			rows.Close()
			httpx.Fail(w, err)
			return
		}
		todo = append(todo, it)
	}
	rows.Close()
	linked, unlinked := []autoLinkItem{}, []autoLinkItem{}
	for _, it := range todo {
		lv, ok := guessLink(it.Name, it.Unit, cands)
		if !ok {
			unlinked = append(unlinked, it)
			continue
		}
		if _, err := tx.Exec(ctx, `update items set stock_name = $2, stock_unit = $3, yield_percent = $4, units_per_stock_unit = $5 where id = $1`,
			it.ItemID, lv.Name, lv.Unit, lv.Yield, lv.Units); err != nil {
			httpx.Fail(w, err)
			return
		}
		it.Link = &stockLinkOut{Name: *lv.Name, Unit: *lv.Unit, YieldPercent: lv.Yield, UnitsPerStockUnit: lv.Units}
		linked = append(linked, it)
	}
	if err := tx.Commit(ctx); err != nil {
		httpx.Fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"linked": linked, "unlinked": unlinked})
}
