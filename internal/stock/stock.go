// Package stock keeps the quantity of every item per location and a log of every change.
package stock

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"mohisab-api/internal/access"
	"mohisab-api/internal/auth"
	"mohisab-api/internal/catalog"
	"mohisab-api/internal/db"
	"mohisab-api/internal/httpx"
	"mohisab-api/internal/names"
)

type Handler struct{ DB *pgxpool.Pool }

const (
	maxInItems  = 100
	maxQuantity = 10_000_000
)

var unitAliases = map[string]string{
	"kg": "kg", "kgs": "kg", "kilo": "kg", "kilos": "kg", "kilogram": "kg", "kilograms": "kg",
	"bird": "birds", "birds": "birds",
	"tray": "trays", "trays": "trays",
	"piece": "pieces", "pieces": "pieces", "pc": "pieces", "pcs": "pieces",
}

// NormalizeUnit maps what the app sends (kg, bird, trays, pcs...) to the stored unit.
func NormalizeUnit(s string) (string, bool) {
	u, ok := unitAliases[strings.ToLower(strings.TrimSpace(s))]
	return u, ok
}

// UnitFromItemUnit maps a price-item unit (kg, bird, tray, piece, dozen) to a stock unit.
func UnitFromItemUnit(s string) string {
	if u, ok := NormalizeUnit(s); ok {
		return u
	}
	return ""
}

type itemOut struct {
	ID             uuid.UUID  `json:"id"`
	LocationID     uuid.UUID  `json:"location_id"`
	Name           string     `json:"name"`
	Quantity       float64    `json:"quantity"`
	Unit           string     `json:"unit"`
	ReorderLevel   *float64   `json:"reorder_level"`
	IsLow          bool       `json:"is_low"`
	LastInAt       *time.Time `json:"last_in_at"`
	LastInQuantity *float64   `json:"last_in_quantity"`
	LastInRate     *float64   `json:"last_in_rate"` // buying price per unit of the last stock-in
	// The parent category (Chicken, Fish ...), null when none was given.
	Category *categoryRef `json:"category"`
	// Optional bird count: how many birds came in with the kilos that had a count, and the average
	// weight of one bird in kg. null when the owner never gave a count. Stock itself stays in kg.
	BirdsIn   *float64 `json:"birds_in"`
	AvgBirdKg *float64 `json:"avg_bird_kg"`
}

type categoryRef struct {
	ID   uuid.UUID `json:"id"`
	Key  *string   `json:"key"`
	Name string    `json:"name"`
}

type row struct {
	itemOut
	norm string
}

// load reads stock items. locs and ids are optional filters (nil = no filter).
func load(ctx context.Context, q db.Querier, shopID uuid.UUID, locs, ids []string) ([]row, error) {
	rows, err := q.Query(ctx, `
		select s.id, s.location_id, s.name, s.name_norm, s.quantity::float8, s.unit, s.reorder_level::float8,
		       (s.reorder_level is not null and s.quantity <= s.reorder_level),
		       li.created_at, li.quantity::float8, li.rate::float8,
		       c.id, c.key, c.name,
		       case when s.bird_count > 0 then s.bird_count::float8 end,
		       case when s.bird_count > 0 then round(s.bird_kg / s.bird_count, 3)::float8 end
		from stock_items s
		left join categories c on c.id = s.category_id
		left join lateral (
		    select m.created_at, m.quantity, m.rate from stock_movements m
		    where m.stock_item_id = s.id and m.kind = 'in' order by m.id desc limit 1) li on true
		where s.shop_id = $1 and s.active
		  and ($2::uuid[] is null or s.location_id = any($2::uuid[]))
		  and ($3::uuid[] is null or s.id = any($3::uuid[]))
		order by s.name_norm, s.unit
		limit 1000`, shopID, locs, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []row
	for rows.Next() {
		var r row
		var cid *uuid.UUID
		var ckey, cname *string
		if err := rows.Scan(&r.ID, &r.LocationID, &r.Name, &r.norm, &r.Quantity, &r.Unit, &r.ReorderLevel,
			&r.IsLow, &r.LastInAt, &r.LastInQuantity, &r.LastInRate, &cid, &ckey, &cname, &r.BirdsIn, &r.AvgBirdKg); err != nil {
			return nil, err
		}
		if cid != nil && cname != nil {
			r.Category = &categoryRef{ID: *cid, Key: ckey, Name: *cname}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func items(rs []row) []itemOut {
	out := make([]itemOut, 0, len(rs))
	for _, r := range rs {
		out = append(out, r.itemOut)
	}
	return out
}

// GET /v1/stock?location_id=&search=
func (h Handler) List(w http.ResponseWriter, r *http.Request) {
	m := auth.MemberOf(r.Context())
	req, err := access.LocationParam(r)
	if err != nil {
		httpx.Fail(w, err)
		return
	}
	locs, err := access.Locations(r.Context(), h.DB, m, req)
	if err != nil {
		httpx.Fail(w, err)
		return
	}
	rs, err := load(r.Context(), h.DB, m.ShopID, locs, nil)
	if err != nil {
		httpx.Fail(w, err)
		return
	}
	if q := names.NormalizeName(r.URL.Query().Get("search")); q != "" {
		kept := rs[:0]
		for _, row := range rs {
			if names.Matches(row.norm, q) {
				kept = append(kept, row)
			}
		}
		rs = kept
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"items": items(rs)})
}

// ---------- stock in ----------

type inItem struct {
	Name     string   `json:"name"`
	Unit     string   `json:"unit"`
	Quantity float64  `json:"quantity"`
	Rate     *float64 `json:"rate"`
	// The parent category (id, or a name that is used or created). Optional.
	CategoryID   *uuid.UUID `json:"category_id"`
	CategoryName string     `json:"category_name"`
	// Optional: how many birds the quantity (kg) is. Only for kg stock. Stock stays in kg.
	Birds *float64 `json:"birds"`
}

type inReq struct {
	LocationID uuid.UUID `json:"location_id"`
	Source     string    `json:"source"`
	Items      []inItem  `json:"items"`
}

// validate cleans the request (trims names, maps units, defaults source) and returns a message for the first problem.
func (in *inReq) validate() string {
	if in.LocationID == uuid.Nil {
		return "location_id is required"
	}
	switch in.Source {
	case "":
		in.Source = "form"
	case "form", "voice":
	default:
		return "source must be form or voice"
	}
	if len(in.Items) == 0 || len(in.Items) > maxInItems {
		return fmt.Sprintf("send between 1 and %d items", maxInItems)
	}
	for i := range in.Items {
		it := &in.Items[i]
		it.Name = strings.TrimSpace(it.Name)
		n := i + 1
		if it.Name == "" || names.NormalizeName(it.Name) == "" {
			return fmt.Sprintf("item %d: name is required", n)
		}
		if utf8.RuneCountInString(it.Name) > 80 {
			return fmt.Sprintf("item %d: name is too long", n)
		}
		u, ok := NormalizeUnit(it.Unit)
		if !ok {
			return fmt.Sprintf("item %d: unit must be kg, birds, trays or pieces", n)
		}
		it.Unit = u
		if !(it.Quantity > 0) || it.Quantity > maxQuantity {
			return fmt.Sprintf("item %d: quantity must be more than 0", n)
		}
		it.CategoryName = strings.TrimSpace(it.CategoryName)
		if utf8.RuneCountInString(it.CategoryName) > 80 {
			return fmt.Sprintf("item %d: category_name is too long", n)
		}
		if it.Birds != nil {
			if u != "kg" {
				return fmt.Sprintf("item %d: birds can only be given for stock kept in kg", n)
			}
			if !(*it.Birds > 0) || *it.Birds > 1_000_000 || math.IsNaN(*it.Birds) {
				return fmt.Sprintf("item %d: birds must be more than 0", n)
			}
		}
		if it.Rate == nil {
			return fmt.Sprintf("item %d: rate (buying price per unit) is required", n)
		}
		if *it.Rate < 0 || *it.Rate > maxQuantity {
			return fmt.Sprintf("item %d: rate must be 0 or more", n)
		}
	}
	return ""
}

// Item is one line of opening or added stock.
type Item = inItem

// ValidateItems cleans the items (trims names, maps units) and returns a message for the first problem, or "".
func ValidateItems(items []Item) string {
	r := inReq{LocationID: uuid.New(), Items: items}
	return r.validate()
}

// addOne adds one line to a location: the quantity goes onto the same name and unit (which keeps its first
// spelling), the optional category and bird count are recorded, and a stock-in movement is written.
func addOne(ctx context.Context, q db.Querier, shopID, locationID, userID uuid.UUID, source string, it Item) (uuid.UUID, error) {
	var catID *uuid.UUID
	if it.CategoryID != nil || it.CategoryName != "" {
		c, err := catalog.Resolve(ctx, q, shopID, it.CategoryID, it.CategoryName)
		if errors.Is(err, catalog.ErrUnknownCategory) {
			return uuid.Nil, httpx.BadRequest("unknown category")
		}
		if err != nil {
			return uuid.Nil, err
		}
		catID = &c.ID
	}
	birds, birdKg := 0.0, 0.0
	if it.Birds != nil {
		birds, birdKg = math.Round(*it.Birds*1000)/1000, it.Quantity
	}
	var id uuid.UUID
	err := q.QueryRow(ctx, `
		insert into stock_items (shop_id, location_id, name, name_norm, unit, quantity, category_id, bird_kg, bird_count)
		values ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		on conflict (shop_id, location_id, name_norm, unit)
		do update set
		  quantity = case when stock_items.active then stock_items.quantity + excluded.quantity else excluded.quantity end,
		  reorder_level = case when stock_items.active then stock_items.reorder_level else null end,
		  name = case when stock_items.active then stock_items.name else excluded.name end,
		  category_id = coalesce(excluded.category_id, case when stock_items.active then stock_items.category_id end),
		  bird_kg = case when stock_items.active then stock_items.bird_kg else 0 end + excluded.bird_kg,
		  bird_count = case when stock_items.active then stock_items.bird_count else 0 end + excluded.bird_count,
		  active = true, deleted_at = null, updated_at = now()
		returning id`,
		shopID, locationID, it.Name, names.NormalizeName(it.Name), it.Unit, it.Quantity, catID, birdKg, birds).Scan(&id)
	if err != nil {
		return uuid.Nil, err
	}
	_, err = q.Exec(ctx, `
		insert into stock_movements (shop_id, location_id, stock_item_id, kind, quantity, rate, source, created_by)
		values ($1, $2, $3, 'in', $4, $5, $6, $7)`,
		shopID, locationID, id, it.Quantity, it.Rate, source, userID)
	return id, err
}

// AddItems adds the (validated) items to one location and records a stock-in movement for each.
func AddItems(ctx context.Context, q db.Querier, shopID, locationID, userID uuid.UUID, source string, items []Item) error {
	for _, it := range items {
		if _, err := addOne(ctx, q, shopID, locationID, userID, source, it); err != nil {
			return err
		}
	}
	return nil
}

// POST /v1/stock/in — the "Add stock" form and the voice save. One transaction.
func (h Handler) In(w http.ResponseWriter, r *http.Request) {
	var in inReq
	if err := httpx.Decode(r, &in); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid body")
		return
	}
	if msg := in.validate(); msg != "" {
		httpx.Error(w, http.StatusBadRequest, msg)
		return
	}
	ctx := r.Context()
	m := auth.MemberOf(ctx)
	userID := auth.UserID(ctx)
	if _, err := access.Locations(ctx, h.DB, m, &in.LocationID); err != nil {
		httpx.Fail(w, err)
		return
	}
	tx, err := h.DB.Begin(ctx)
	if err != nil {
		httpx.Fail(w, err)
		return
	}
	defer tx.Rollback(ctx)

	var ids []string
	seen := map[uuid.UUID]bool{}
	for _, it := range in.Items {
		id, err := addOne(ctx, tx, m.ShopID, in.LocationID, userID, in.Source, it)
		if err != nil {
			httpx.Fail(w, err)
			return
		}
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id.String())
		}
	}
	rs, err := load(ctx, tx, m.ShopID, nil, ids)
	if err != nil {
		httpx.Fail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		httpx.Fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"saved": len(in.Items), "items": items(rs)})
}

// ---------- reorder level ----------

// PATCH /v1/stock/{id} (owner) — body {"reorder_level": 5}; null clears it.
func (h Handler) PatchReorder(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid stock item id")
		return
	}
	var in struct {
		ReorderLevel json.RawMessage `json:"reorder_level"`
	}
	if err := httpx.Decode(r, &in); err != nil || len(in.ReorderLevel) == 0 {
		httpx.Error(w, http.StatusBadRequest, "send reorder_level (a number, or null to clear it)")
		return
	}
	var level *float64
	if string(in.ReorderLevel) != "null" {
		var v float64
		if err := json.Unmarshal(in.ReorderLevel, &v); err != nil || v < 0 || v > maxQuantity {
			httpx.Error(w, http.StatusBadRequest, "reorder_level must be 0 or more")
			return
		}
		level = &v
	}
	ctx := r.Context()
	m := auth.MemberOf(ctx)
	tag, err := h.DB.Exec(ctx, `update stock_items set reorder_level = $3, updated_at = now() where id = $1 and shop_id = $2 and active`,
		id, m.ShopID, level)
	if err != nil {
		httpx.Fail(w, err)
		return
	}
	if tag.RowsAffected() == 0 {
		httpx.Error(w, http.StatusNotFound, "stock item not found")
		return
	}
	rs, err := load(ctx, h.DB, m.ShopID, nil, []string{id.String()})
	if err != nil || len(rs) == 0 {
		httpx.Fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, rs[0].itemOut)
}

// ---------- wastage ----------

type wastageIn struct {
	Quantity float64 `json:"quantity"`
	Note     string  `json:"note"`
}

// POST /v1/stock/{id}/wastage (owner, farm manager)
func (h Handler) Wastage(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid stock item id")
		return
	}
	var in wastageIn
	if err := httpx.Decode(r, &in); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid body")
		return
	}
	in.Note = strings.TrimSpace(in.Note)
	if !(in.Quantity > 0) || in.Quantity > maxQuantity {
		httpx.Error(w, http.StatusBadRequest, "quantity must be more than 0")
		return
	}
	if utf8.RuneCountInString(in.Note) > 200 {
		httpx.Error(w, http.StatusBadRequest, "note is too long")
		return
	}
	ctx := r.Context()
	m := auth.MemberOf(ctx)
	tx, err := h.DB.Begin(ctx)
	if err != nil {
		httpx.Fail(w, err)
		return
	}
	defer tx.Rollback(ctx)

	var loc uuid.UUID
	var qty float64
	err = tx.QueryRow(ctx, `select location_id, quantity::float8 from stock_items where id = $1 and shop_id = $2 and active for update`,
		id, m.ShopID).Scan(&loc, &qty)
	if errors.Is(err, pgx.ErrNoRows) {
		httpx.Error(w, http.StatusNotFound, "stock item not found")
		return
	}
	if err != nil {
		httpx.Fail(w, err)
		return
	}
	if _, err := access.Locations(ctx, tx, m, &loc); err != nil {
		httpx.Fail(w, err)
		return
	}
	if in.Quantity > qty+1e-9 {
		httpx.Error(w, http.StatusConflict, "wastage is more than the stock available")
		return
	}
	if _, err := tx.Exec(ctx, `update stock_items set quantity = greatest(quantity - $2, 0), updated_at = now() where id = $1`,
		id, in.Quantity); err != nil {
		httpx.Fail(w, err)
		return
	}
	var note *string
	if in.Note != "" {
		note = &in.Note
	}
	if _, err := tx.Exec(ctx, `
		insert into stock_movements (shop_id, location_id, stock_item_id, kind, quantity, source, note, created_by)
		values ($1, $2, $3, 'wastage', $4, 'form', $5, $6)`,
		m.ShopID, loc, id, -in.Quantity, note, auth.UserID(ctx)); err != nil {
		httpx.Fail(w, err)
		return
	}
	rs, err := load(ctx, tx, m.ShopID, nil, []string{id.String()})
	if err != nil || len(rs) == 0 {
		httpx.Fail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		httpx.Fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, rs[0].itemOut)
}

// ---------- used by billing ----------

// SaleNames lists the normalised names a bill line can match, best first: the whole name, then
// the part before " · " ("Broiler · Boneless" also tries "Broiler").
func SaleNames(name string) []string {
	out := []string{}
	add := func(raw string) {
		n := names.NormalizeName(raw)
		if n == "" {
			return
		}
		for _, o := range out {
			if o == n {
				return
			}
		}
		out = append(out, n)
	}
	add(name)
	if head, _, ok := strings.Cut(name, "·"); ok {
		add(head)
	}
	return out
}

// saleRow is a stock row that a sale could be taken from.
type saleRow struct {
	ID       uuid.UUID
	NameNorm string
	Unit     string
	Quantity float64
}

// pickSale chooses the stock row a sold line comes off. An empty unit means "any unit"; a known
// unit must match. Exact (normalised) names win over near typos, the first candidate name wins over
// the later ones, and among equal rows the one with the most stock is used.
func pickSale(rows []saleRow, candidates []string, unit string) (saleRow, bool) {
	for _, exact := range []bool{true, false} {
		for _, cand := range candidates {
			var best *saleRow
			for i := range rows {
				r := rows[i]
				if unit != "" && r.Unit != unit {
					continue
				}
				if exact && r.NameNorm != cand || !exact && (r.NameNorm == cand || !names.Near(r.NameNorm, cand)) {
					continue
				}
				if best == nil || r.Quantity > best.Quantity {
					best = &r
				}
			}
			if best != nil {
				return *best, true
			}
		}
	}
	return saleRow{}, false
}

// RecordSale takes a sold quantity off the stock item at the bill's location that matches the line
// (spelling variants, plurals, "Broiler · Boneless" -> "Broiler", a small typo; same unit when the
// unit is known) and logs a 'sale' movement. It runs in the caller's transaction. No match means
// nothing happens. The quantity never goes below 0 (the log records what was really taken), and a
// sale is never refused because of stock.
func RecordSale(ctx context.Context, q db.Querier, shopID, locationID, billID, userID uuid.UUID, itemID *uuid.UUID, name, unit string, qty float64, note string) (SaleResult, error) {
	cands := SaleNames(name)
	qty = math.Round(qty*1000) / 1000
	if len(cands) == 0 || !(qty > 0) {
		return SaleResult{Status: SaleNoMatch}, nil
	}
	rows, err := q.Query(ctx, `
		select id, name_norm, unit, quantity::float8 from stock_items
		where shop_id = $1 and location_id = $2 and active order by name_norm, unit for update`, shopID, locationID)
	if err != nil {
		return SaleResult{}, err
	}
	var all []saleRow
	for rows.Next() {
		var r saleRow
		if err := rows.Scan(&r.ID, &r.NameNorm, &r.Unit, &r.Quantity); err != nil {
			rows.Close()
			return SaleResult{}, err
		}
		all = append(all, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return SaleResult{}, err
	}

	hit, ok := pickSale(all, cands, unit)
	if !ok {
		log.Printf("sale stock: bill=%s item=%v name=%q unit=%q location=%s -> no match", billID, itemID, cands[0], unit, locationID)
		return SaleResult{Status: SaleNoMatch}, nil
	}
	taken := math.Min(hit.Quantity, qty)
	left := math.Max(hit.Quantity-qty, 0)
	res := SaleResult{Status: SaleDeducted, StockItemID: &hit.ID, Unit: hit.Unit, Wanted: qty, Taken: taken, Left: left}
	if _, err := q.Exec(ctx, `
		update stock_items set quantity = greatest(quantity - $2::numeric, 0), updated_at = now() where id = $1::uuid`,
		hit.ID, qty); err != nil {
		return SaleResult{}, err
	}
	_ = q.QueryRow(ctx, `select name from stock_items where id = $1`, hit.ID).Scan(&res.StockName)
	log.Printf("sale stock: bill=%s item=%v name=%q unit=%q location=%s -> stock=%s old=%v new=%v",
		billID, itemID, cands[0], unit, locationID, hit.ID, hit.Quantity, left)
	if taken <= 0 {
		res.Status = SaleOutOfStock
		return res, nil // nothing was left to take
	}
	if taken < qty {
		res.Status = SaleShort
	}
	_, err = q.Exec(ctx, `
		insert into stock_movements (shop_id, location_id, stock_item_id, kind, quantity, source, note, ref_id, created_by)
		values ($1, $2, $3, 'sale', $4::numeric, 'bill', nullif($5::text, ''), $6, $7)`,
		shopID, locationID, hit.ID, -taken, note, billID, userID)
	return res, err
}

// Sale statuses reported to the app, so it never has to guess whether stock moved.
const (
	SaleDeducted   = "deducted"     // the whole quantity came off stock
	SaleShort      = "short"        // stock was lower than the sale: it went to 0
	SaleOutOfStock = "out_of_stock" // the stock row exists but was already 0
	SaleNoMatch    = "no_match"     // no stock row matched this line at the bill's location
)

// SaleResult is what one bill line did to stock. Wanted, Taken and Left are in the stock row's unit.
type SaleResult struct {
	Status      string     `json:"status"`
	StockItemID *uuid.UUID `json:"stock_item_id,omitempty"`
	StockName   string     `json:"stock_name,omitempty"`
	Unit        string     `json:"unit,omitempty"`
	Wanted      float64    `json:"wanted"`
	Taken       float64    `json:"taken"`
	Left        float64    `json:"left"`
}

// ---------- remove ----------

// DELETE /v1/stock/{id}?unlink=true (owner, farm manager: farm location only)
// Soft delete: the row is hidden and kept, because stock history, bills and close-day records point at it.
func (h Handler) Delete(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpx.Error(w, http.StatusNotFound, "stock item not found")
		return
	}
	unlink := r.URL.Query().Get("unlink") == "true"
	ctx := r.Context()
	m := auth.MemberOf(ctx)
	tx, err := h.DB.Begin(ctx)
	if err != nil {
		httpx.Fail(w, err)
		return
	}
	defer tx.Rollback(ctx)

	var loc uuid.UUID
	var name, norm, unit string
	err = tx.QueryRow(ctx, `select location_id, name, name_norm, unit from stock_items where id = $1 and shop_id = $2 and active for update`,
		id, m.ShopID).Scan(&loc, &name, &norm, &unit)
	if errors.Is(err, pgx.ErrNoRows) {
		httpx.Error(w, http.StatusNotFound, "stock item not found")
		return
	}
	if err != nil {
		httpx.Fail(w, err)
		return
	}
	if _, err := access.Locations(ctx, tx, m, &loc); err != nil {
		httpx.Fail(w, err)
		return
	}

	// Price items link to stock by name and unit (shop-wide). Another active row with the same
	// name and unit at a different location keeps those links working.
	var others bool
	if err := tx.QueryRow(ctx, `select exists(select 1 from stock_items where shop_id = $1 and id <> $2 and active and name_norm = $3 and unit = $4)`,
		m.ShopID, id, norm, unit).Scan(&others); err != nil {
		httpx.Fail(w, err)
		return
	}
	if !others {
		rows, err := tx.Query(ctx, `select id, name, stock_name from items where shop_id = $1 and active and stock_unit = $2 order by name`, m.ShopID, unit)
		if err != nil {
			httpx.Fail(w, err)
			return
		}
		var ids []string
		var used []string
		for rows.Next() {
			var iid uuid.UUID
			var iname, sname string
			if err := rows.Scan(&iid, &iname, &sname); err != nil {
				rows.Close()
				httpx.Fail(w, err)
				return
			}
			if names.NormalizeName(sname) == norm {
				ids, used = append(ids, iid.String()), append(used, iname)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			httpx.Fail(w, err)
			return
		}
		if len(ids) > 0 {
			if !unlink {
				httpx.Error(w, http.StatusConflict, "this stock is used by: "+strings.Join(used, ", ")+". Remove the link first")
				return
			}
			if _, err := tx.Exec(ctx, `update items set stock_name = null, stock_unit = null, yield_percent = 100, units_per_stock_unit = 1 where id = any($1::uuid[])`, ids); err != nil {
				httpx.Fail(w, err)
				return
			}
		}
	}
	if _, err := tx.Exec(ctx, `update stock_items set active = false, deleted_at = now(), updated_at = now() where id = $1`, id); err != nil {
		httpx.Fail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		httpx.Fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
