package billing

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"mohisab-api/internal/auth"
	"mohisab-api/internal/db"
	"mohisab-api/internal/pricing"
	"mohisab-api/internal/stock"
)

// Runs against a real database. Set TEST_DATABASE_URL to run it; it creates and deletes its own shop.
func TestIntegration_BillReducesStock(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := db.NewPool(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	var shop, loc, otherLoc, broilerItem uuid.UUID
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(pool.QueryRow(ctx, `insert into shops (name) values ('ZZ stock-sale test') returning id`).Scan(&shop))
	defer cleanupShop(ctx, pool, shop)
	must(pool.QueryRow(ctx, `insert into locations (shop_id, name, type) values ($1, 'Shop', 'shop') returning id`, shop).Scan(&loc))
	must(pool.QueryRow(ctx, `insert into locations (shop_id, name, type) values ($1, 'Farm', 'farm') returning id`, shop).Scan(&otherLoc))
	must(pool.QueryRow(ctx, `insert into items (shop_id, category, name, unit) values ($1, 'chicken', 'Broiler', 'kg') returning id`, shop).Scan(&broilerItem))

	addStock := func(location uuid.UUID, name, unit string, qty float64) {
		t.Helper()
		_, err := pool.Exec(ctx, `insert into stock_items (shop_id, location_id, name, name_norm, unit, quantity)
			values ($1, $2, $3, $4, $5, $6)`, shop, location, name, strings.ToLower(name), unit, qty)
		must(err)
	}
	addStock(loc, "Broiler", "kg", 10)
	addStock(loc, "Chicken curry", "birds", 6) // for the "bird" unit test
	addStock(loc, "egg", "trays", 5)
	addStock(otherLoc, "Broiler", "kg", 10) // same item, other location

	qty := func(location uuid.UUID, name, unit string) float64 {
		t.Helper()
		var q float64
		must(pool.QueryRow(ctx, `select quantity::float8 from stock_items where shop_id=$1 and location_id=$2 and name=$3 and unit=$4`,
			shop, location, name, unit).Scan(&q))
		return q
	}
	h := Handler{DB: pool}
	user := uuid.New()
	post := func(id uuid.UUID, location uuid.UUID, lines string) (int, billOut) {
		t.Helper()
		body := fmt.Sprintf(`{"id":%q,"location_id":%q,"payment_mode":"cash","created_at":%q,"lines":%s}`,
			id, location, time.Now().Format(time.RFC3339), lines)
		req := httptest.NewRequest(http.MethodPost, "/v1/bills", strings.NewReader(body))
		c := auth.WithMember(auth.WithUser(req.Context(), user), auth.Member{ShopID: shop, Role: "owner"})
		rec := httptest.NewRecorder()
		h.Create(rec, req.WithContext(c))
		var out billOut
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	line := func(item *uuid.UUID, name string, q float64, unit string) string {
		it := "null"
		if item != nil {
			it = `"` + item.String() + `"`
		}
		return fmt.Sprintf(`[{"item_id":%s,"name":%q,"qty":%v,"rate":320,"unit":%q}]`, it, name, q, unit)
	}

	t.Run("1.5 kg of Broiler: 10 -> 8.5, and GET /v1/stock shows it", func(t *testing.T) {
		if code, _ := post(uuid.New(), loc, line(&broilerItem, "Broiler", 1.5, "kg")); code != 201 {
			t.Fatalf("status %d", code)
		}
		if got := qty(loc, "Broiler", "kg"); got != 8.5 {
			t.Fatalf("stock %v want 8.5", got)
		}
		req := httptest.NewRequest(http.MethodGet, "/v1/stock?location_id="+loc.String(), nil)
		c := auth.WithMember(auth.WithUser(req.Context(), user), auth.Member{ShopID: shop, Role: "owner"})
		rec := httptest.NewRecorder()
		stock.Handler{DB: pool}.List(rec, req.WithContext(c))
		var list struct {
			Items []struct {
				Name     string  `json:"name"`
				Unit     string  `json:"unit"`
				Quantity float64 `json:"quantity"`
			} `json:"items"`
		}
		must(json.Unmarshal(rec.Body.Bytes(), &list))
		found := false
		for _, it := range list.Items {
			if it.Name == "Broiler" && it.Unit == "kg" {
				found = it.Quantity == 8.5
			}
		}
		if !found {
			t.Fatalf("GET /v1/stock does not show 8.5: %s", rec.Body)
		}
	})

	t.Run("the same bill id twice reduces stock once", func(t *testing.T) {
		id := uuid.New()
		before := qty(loc, "Broiler", "kg")
		c1, _ := post(id, loc, line(nil, "Broiler", 1, "kg"))
		c2, out := post(id, loc, line(nil, "Broiler", 1, "kg"))
		if c1 != 201 || c2 != 200 || !out.AlreadySaved {
			t.Fatalf("statuses %d %d saved=%v", c1, c2, out.AlreadySaved)
		}
		if got := qty(loc, "Broiler", "kg"); got != before-1 {
			t.Fatalf("stock %v want %v", got, before-1)
		}
	})

	t.Run("a sale logs one 'sale' movement with the bill id", func(t *testing.T) {
		id := uuid.New()
		post(id, loc, line(nil, "Broiler", 0.5, "kg"))
		var n int
		var sum float64
		must(pool.QueryRow(ctx, `select count(*), coalesce(sum(quantity),0)::float8 from stock_movements
			where shop_id=$1 and kind='sale' and source='bill' and ref_id=$2`, shop, id).Scan(&n, &sum))
		if n != 1 || sum != -0.5 {
			t.Fatalf("movements %d sum %v", n, sum)
		}
	})

	t.Run("unit bird matches stock unit birds", func(t *testing.T) {
		if code, _ := post(uuid.New(), loc, line(nil, "Chicken curry", 2, "bird")); code != 201 {
			t.Fatalf("status %d", code)
		}
		if got := qty(loc, "Chicken curry", "birds"); got != 4 {
			t.Fatalf("stock %v want 4", got)
		}
	})

	t.Run("Eggs line takes from stock 'egg'", func(t *testing.T) {
		post(uuid.New(), loc, line(nil, "Eggs", 2, "tray"))
		if got := qty(loc, "egg", "trays"); got != 3 {
			t.Fatalf("stock %v want 3", got)
		}
		post(uuid.New(), loc, line(nil, "anda", 1, "tray"))
		if got := qty(loc, "egg", "trays"); got != 2 {
			t.Fatalf("anda: stock %v want 2", got)
		}
	})

	t.Run("name with ' · ' falls back to the part before it", func(t *testing.T) {
		before := qty(loc, "Broiler", "kg")
		post(uuid.New(), loc, line(&broilerItem, "Broiler · Boneless", 1, "kg"))
		if got := qty(loc, "Broiler", "kg"); got != before-1 {
			t.Fatalf("stock %v want %v", got, before-1)
		}
	})

	t.Run("the line's unit wins over the price item's unit", func(t *testing.T) {
		before := qty(loc, "Broiler", "kg")
		// the price item is in kg, but this line is sold by the bird: there is no 'Broiler' in birds
		post(uuid.New(), loc, line(&broilerItem, "Broiler", 1, "bird"))
		if got := qty(loc, "Broiler", "kg"); got != before {
			t.Fatalf("kg stock changed to %v, want %v", got, before)
		}
	})

	t.Run("no unit and an item: the price item's unit is used", func(t *testing.T) {
		before := qty(loc, "Broiler", "kg")
		post(uuid.New(), loc, line(&broilerItem, "Broiler", 1, ""))
		if got := qty(loc, "Broiler", "kg"); got != before-1 {
			t.Fatalf("stock %v want %v", got, before-1)
		}
	})

	t.Run("same item in another location is unchanged", func(t *testing.T) {
		if got := qty(otherLoc, "Broiler", "kg"); got != 10 {
			t.Fatalf("other location changed to %v", got)
		}
	})

	t.Run("a line without item_id still reduces by name", func(t *testing.T) {
		before := qty(loc, "Broiler", "kg")
		post(uuid.New(), loc, line(nil, "Broiler", 1, "kg"))
		if got := qty(loc, "Broiler", "kg"); got != before-1 {
			t.Fatalf("stock %v want %v", got, before-1)
		}
	})

	t.Run("an unknown item changes nothing", func(t *testing.T) {
		before := qty(loc, "Broiler", "kg")
		if code, _ := post(uuid.New(), loc, line(nil, "Mutton", 3, "kg")); code != 201 {
			t.Fatalf("status %d", code)
		}
		if got := qty(loc, "Broiler", "kg"); got != before {
			t.Fatalf("stock changed to %v", got)
		}
	})

	t.Run("more than the stock: stock 0, bill still 201", func(t *testing.T) {
		id := uuid.New()
		code, _ := post(id, loc, line(nil, "Broiler", 500, "kg"))
		if code != 201 {
			t.Fatalf("status %d", code)
		}
		if got := qty(loc, "Broiler", "kg"); got != 0 {
			t.Fatalf("stock %v want 0", got)
		}
		var sum float64
		must(pool.QueryRow(ctx, `select coalesce(sum(quantity),0)::float8 from stock_movements where ref_id=$1 and kind='sale'`, id).Scan(&sum))
		if sum < -10 || sum >= 0 {
			t.Fatalf("log should record what was really taken (at most the 10 kg on hand), got %v", sum)
		}
		// selling from an empty shelf is still fine and logs nothing
		if code, _ := post(uuid.New(), loc, line(nil, "Broiler", 1, "kg")); code != 201 {
			t.Fatalf("empty shelf: status %d", code)
		}
	})
}

func cleanupShop(ctx context.Context, pool *pgxpool.Pool, shop uuid.UUID) {
	for _, q := range []string{
		`delete from stock_ledger where shop_id = $1`,
		`delete from points_ledger where shop_id = $1`,
		`delete from bills where shop_id = $1`,
		`delete from shops where id = $1`,
	} {
		_, _ = pool.Exec(ctx, q, shop)
	}
}

// Buy whole chicken in kg; sell it whole, with skin, or skinless. Each sold item is linked to the
// one stock item with a yield, so 1 kg skinless takes 1/0.65 kg off the whole chicken.
func TestIntegration_SellDressedFromWholeChicken(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := db.NewPool(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var shop, loc, wholeStock uuid.UUID
	must(pool.QueryRow(ctx, `insert into shops (name) values ('ZZ dressed-chicken test') returning id`).Scan(&shop))
	defer cleanupShop(ctx, pool, shop)
	must(pool.QueryRow(ctx, `insert into locations (shop_id, name, type) values ($1, 'Shop', 'shop') returning id`, shop).Scan(&loc))
	must(pool.QueryRow(ctx, `insert into stock_items (shop_id, location_id, name, name_norm, unit, quantity)
		values ($1, $2, 'Chicken (whole)', 'chicken whole', 'kg', 30) returning id`, shop, loc).Scan(&wholeStock))

	user := uuid.New()
	member := auth.Member{ShopID: shop, Role: "owner"}
	ctxFor := func(r *http.Request) *http.Request {
		return r.WithContext(auth.WithMember(auth.WithUser(r.Context(), user), member))
	}
	ph := pricing.Handler{DB: pool}
	createItem := func(body string) (int, map[string]any) {
		t.Helper()
		rec := httptest.NewRecorder()
		ph.CreateItem(rec, ctxFor(httptest.NewRequest(http.MethodPost, "/v1/prices/items", strings.NewReader(body))))
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	mk := func(name string, yield float64) uuid.UUID {
		code, out := createItem(fmt.Sprintf(`{"category_name":"chicken","name":%q,"unit":"kg","price":300,
			"stock_link":{"stock_item_id":%q,"yield_percent":%v}}`, name, wholeStock, yield))
		if code != 201 {
			t.Fatalf("create %s: %d %v", name, code, out)
		}
		link, _ := out["stock_link"].(map[string]any)
		if link == nil || link["name"] != "Chicken (whole)" || link["unit"] != "kg" || link["yield_percent"] != yield {
			t.Fatalf("stock_link in the response: %v", out["stock_link"])
		}
		id, _ := uuid.Parse(out["id"].(string))
		return id
	}
	whole, skin, skinless := mk("Whole chicken", 100), mk("Chicken with skin", 75), mk("Skinless chicken", 65)

	stockQty := func() float64 {
		var q float64
		must(pool.QueryRow(ctx, `select quantity::float8 from stock_items where id = $1`, wholeStock).Scan(&q))
		return q
	}
	h := Handler{DB: pool}
	sell := func(item uuid.UUID, name string, qty float64) {
		t.Helper()
		body := fmt.Sprintf(`{"id":%q,"location_id":%q,"payment_mode":"cash","lines":[{"item_id":%q,"name":%q,"qty":%v,"rate":300,"unit":"kg"}]}`,
			uuid.New(), loc, item, name, qty)
		rec := httptest.NewRecorder()
		h.Create(rec, ctxFor(httptest.NewRequest(http.MethodPost, "/v1/bills", strings.NewReader(body))))
		if rec.Code != 201 {
			t.Fatalf("bill: %d %s", rec.Code, rec.Body)
		}
	}
	near := func(got, want float64) {
		t.Helper()
		if d := got - want; d < -0.0011 || d > 0.0011 {
			t.Fatalf("stock %v, want %v", got, want)
		}
	}

	sell(whole, "Whole chicken", 2) // 100%: 2 kg
	near(stockQty(), 28)
	sell(skin, "Chicken with skin", 3) // 75%: 3 / 0.75 = 4 kg
	near(stockQty(), 24)
	sell(skinless, "Skinless chicken", 1.3) // 65%: 1.3 / 0.65 = 2 kg
	near(stockQty(), 22)
	sell(skinless, "Skinless chicken", 1) // 1.538 kg
	near(stockQty(), 22-1.538)

	var note string
	must(pool.QueryRow(ctx, `select note from stock_movements where stock_item_id=$1 and kind='sale' order by id desc limit 1`, wholeStock).Scan(&note))
	if !strings.Contains(note, "Skinless chicken") || !strings.Contains(note, "65% yield") {
		t.Fatalf("movement note: %q", note)
	}

	t.Run("selling more than the whole chicken left stops at 0", func(t *testing.T) {
		sell(skinless, "Skinless chicken", 500)
		near(stockQty(), 0)
	})

	t.Run("a link that does not fit the unit is refused", func(t *testing.T) {
		code, out := createItem(fmt.Sprintf(`{"category_name":"chicken","name":"Chicken piece","unit":"piece","price":50,
			"stock_link":{"stock_item_id":%q,"yield_percent":50}}`, wholeStock))
		if code != 400 {
			t.Fatalf("status %d %v", code, out)
		}
	})
	t.Run("a link to another shop's stock is refused", func(t *testing.T) {
		code, _ := createItem(fmt.Sprintf(`{"category_name":"chicken","name":"Other","unit":"kg","price":50,
			"stock_link":{"stock_item_id":%q}}`, uuid.New()))
		if code != 400 {
			t.Fatalf("status %d", code)
		}
	})
	t.Run("PATCH changes the yield and removes the link", func(t *testing.T) {
		patch := func(body string) (int, map[string]any) {
			req := httptest.NewRequest(http.MethodPatch, "/v1/prices/items/"+skinless.String(), strings.NewReader(body))
			rc := chi.NewRouteContext()
			rc.URLParams.Add("id", skinless.String())
			req = ctxFor(req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rc)))
			rec := httptest.NewRecorder()
			ph.PatchItem(rec, req)
			var out map[string]any
			_ = json.Unmarshal(rec.Body.Bytes(), &out)
			return rec.Code, out
		}
		code, out := patch(`{"stock_link":{"stock_item_id":"` + wholeStock.String() + `","yield_percent":60}}`)
		if code != 200 || out["stock_link"].(map[string]any)["yield_percent"] != 60.0 {
			t.Fatalf("set: %d %v", code, out)
		}
		code, out = patch(`{"stock_link":null}`)
		if code != 200 || out["stock_link"] != nil {
			t.Fatalf("remove: %d %v", code, out)
		}
		if code, _ = patch(`{"unit":"piece","stock_link":{"stock_item_id":"` + wholeStock.String() + `"}}`); code != 400 {
			t.Fatalf("unit change with a link that no longer fits: %d", code)
		}
	})
}

// Eggs are bought in trays and sold by the piece or by the tray: units_per_stock_unit converts.
func TestIntegration_SellEggsByPieceFromTrays(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := db.NewPool(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var shop, loc, eggStock uuid.UUID
	must(pool.QueryRow(ctx, `insert into shops (name) values ('ZZ egg-units test') returning id`).Scan(&shop))
	defer cleanupShop(ctx, pool, shop)
	must(pool.QueryRow(ctx, `insert into locations (shop_id, name, type) values ($1, 'Shop', 'shop') returning id`, shop).Scan(&loc))
	must(pool.QueryRow(ctx, `insert into stock_items (shop_id, location_id, name, name_norm, unit, quantity)
		values ($1, $2, 'Egg', 'egg', 'trays', 10) returning id`, shop, loc).Scan(&eggStock))

	user := uuid.New()
	member := auth.Member{ShopID: shop, Role: "owner"}
	ctxFor := func(r *http.Request) *http.Request {
		return r.WithContext(auth.WithMember(auth.WithUser(r.Context(), user), member))
	}
	ph := pricing.Handler{DB: pool}
	create := func(body string) (int, map[string]any) {
		t.Helper()
		rec := httptest.NewRecorder()
		ph.CreateItem(rec, ctxFor(httptest.NewRequest(http.MethodPost, "/v1/prices/items", strings.NewReader(body))))
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	mk := func(name, unit, link string) (uuid.UUID, map[string]any) {
		code, out := create(fmt.Sprintf(`{"category_name":"eggs","name":%q,"unit":%q,"price":10,"stock_link":%s}`, name, unit, link))
		if code != 201 {
			t.Fatalf("create %s: %d %v", name, code, out)
		}
		id, _ := uuid.Parse(out["id"].(string))
		return id, out["stock_link"].(map[string]any)
	}
	brown, bl := mk("Brown egg", "piece", fmt.Sprintf(`{"stock_item_id":%q,"units_per_stock_unit":30}`, eggStock))
	if bl["units_per_stock_unit"] != 30.0 || bl["unit"] != "trays" || bl["yield_percent"] != 100.0 {
		t.Fatalf("stock_link: %v", bl)
	}
	white, wl := mk("White egg", "piece", fmt.Sprintf(`{"stock_item_id":%q}`, eggStock)) // default 30
	if wl["units_per_stock_unit"] != 30.0 {
		t.Fatalf("default for piece from trays: %v", wl)
	}
	tray, tl := mk("Egg tray", "tray", fmt.Sprintf(`{"stock_item_id":%q}`, eggStock))
	if tl["units_per_stock_unit"] != 1.0 {
		t.Fatalf("tray from trays: %v", tl)
	}

	qty := func() float64 {
		var q float64
		must(pool.QueryRow(ctx, `select quantity::float8 from stock_items where id = $1`, eggStock).Scan(&q))
		return q
	}
	near := func(want float64) {
		t.Helper()
		if d := qty() - want; d < -0.0001 || d > 0.0001 {
			t.Fatalf("stock %v, want %v", qty(), want)
		}
	}
	h := Handler{DB: pool}
	sell := func(id uuid.UUID, item uuid.UUID, name, unit string, q float64) {
		t.Helper()
		body := fmt.Sprintf(`{"id":%q,"location_id":%q,"payment_mode":"cash","lines":[{"item_id":%q,"name":%q,"qty":%v,"rate":10,"unit":%q}]}`,
			id, loc, item, name, q, unit)
		rec := httptest.NewRecorder()
		h.Create(rec, ctxFor(httptest.NewRequest(http.MethodPost, "/v1/bills", strings.NewReader(body))))
		if rec.Code != 201 && rec.Code != 200 {
			t.Fatalf("bill: %d %s", rec.Code, rec.Body)
		}
	}

	billID := uuid.New()
	sell(billID, brown, "Brown egg", "piece", 15)
	near(9.5)
	sell(billID, brown, "Brown egg", "piece", 15) // retry: same bill id
	near(9.5)
	sell(uuid.New(), white, "White egg", "piece", 30)
	near(8.5)
	sell(uuid.New(), tray, "Egg tray", "tray", 1)
	near(7.5)

	var note string
	must(pool.QueryRow(ctx, `select note from stock_movements where stock_item_id=$1 and kind='sale' and ref_id=$2`, eggStock, billID).Scan(&note))
	if note != "sold 15 Brown egg (piece) = 0.5 tray" {
		t.Fatalf("note: %q", note)
	}

	t.Run("yield and units together", func(t *testing.T) {
		code, out := create(fmt.Sprintf(`{"category_name":"eggs","name":"Cracked egg","unit":"piece","price":5,
			"stock_link":{"stock_item_id":%q,"yield_percent":50,"units_per_stock_unit":30}}`, eggStock))
		if code != 201 {
			t.Fatalf("%d %v", code, out)
		}
		id, _ := uuid.Parse(out["id"].(string))
		sell(uuid.New(), id, "Cracked egg", "piece", 15) // 15 / 0.5 / 30 = 1 tray
		near(6.5)
	})
	t.Run("bad factor and bad pairs are refused", func(t *testing.T) {
		for name, body := range map[string]string{
			"zero":     fmt.Sprintf(`{"category_name":"eggs","name":"A","unit":"piece","price":5,"stock_link":{"stock_item_id":%q,"units_per_stock_unit":0}}`, eggStock),
			"negative": fmt.Sprintf(`{"category_name":"eggs","name":"B","unit":"piece","price":5,"stock_link":{"stock_item_id":%q,"units_per_stock_unit":-3}}`, eggStock),
			"kg item":  fmt.Sprintf(`{"category_name":"eggs","name":"C","unit":"kg","price":5,"stock_link":{"stock_item_id":%q}}`, eggStock),
		} {
			if code, out := create(body); code != 400 {
				t.Fatalf("%s: %d %v", name, code, out)
			}
		}
	})
	t.Run("GET /v1/prices returns units_per_stock_unit", func(t *testing.T) {
		rec := httptest.NewRecorder()
		ph.List(rec, ctxFor(httptest.NewRequest(http.MethodGet, "/v1/prices", nil)))
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"units_per_stock_unit":30`) {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
	})
}
