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

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"mohisab-api/internal/auth"
	"mohisab-api/internal/db"
	"mohisab-api/internal/lookup"
	"mohisab-api/internal/pricing"
	"mohisab-api/internal/stock"
)

func TestIntegration_DeleteStock(t *testing.T) {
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
	var shop, shopLoc, farmLoc, chicken, eggs uuid.UUID
	must(pool.QueryRow(ctx, `insert into shops (name) values ('ZZ delete-stock test') returning id`).Scan(&shop))
	defer cleanupShop(ctx, pool, shop)
	must(pool.QueryRow(ctx, `insert into locations (shop_id, name, type) values ($1, 'Shop', 'shop') returning id`, shop).Scan(&shopLoc))
	must(pool.QueryRow(ctx, `insert into locations (shop_id, name, type) values ($1, 'Farm', 'farm') returning id`, shop).Scan(&farmLoc))
	must(pool.QueryRow(ctx, `insert into stock_items (shop_id, location_id, name, name_norm, unit, quantity, reorder_level)
		values ($1, $2, 'Chicken (whole)', 'chicken whole', 'kg', 30, 5) returning id`, shop, shopLoc).Scan(&chicken))
	must(pool.QueryRow(ctx, `insert into stock_items (shop_id, location_id, name, name_norm, unit, quantity)
		values ($1, $2, 'Egg', 'egg', 'trays', 10) returning id`, shop, shopLoc).Scan(&eggs))

	user := uuid.New()
	as := func(role string) func(*http.Request) *http.Request {
		return func(r *http.Request) *http.Request {
			return r.WithContext(auth.WithMember(auth.WithUser(r.Context(), user), auth.Member{ShopID: shop, Role: role}))
		}
	}
	owner := as("owner")
	sh := stock.Handler{DB: pool}
	del := func(who func(*http.Request) *http.Request, id uuid.UUID, query string) (int, string) {
		req := httptest.NewRequest(http.MethodDelete, "/v1/stock/"+id.String()+query, nil)
		rc := chi.NewRouteContext()
		rc.URLParams.Add("id", id.String())
		req = who(req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rc)))
		rec := httptest.NewRecorder()
		sh.Delete(rec, req)
		return rec.Code, rec.Body.String()
	}
	list := func() string {
		rec := httptest.NewRecorder()
		sh.List(rec, owner(httptest.NewRequest(http.MethodGet, "/v1/stock", nil)))
		return rec.Body.String()
	}
	stockIn := func(name, unit string, q float64) {
		t.Helper()
		body := fmt.Sprintf(`{"location_id":%q,"items":[{"name":%q,"unit":%q,"quantity":%v,"rate":100}]}`, shopLoc, name, unit, q)
		rec := httptest.NewRecorder()
		sh.In(rec, owner(httptest.NewRequest(http.MethodPost, "/v1/stock/in", strings.NewReader(body))))
		if rec.Code != 200 {
			t.Fatalf("stock in: %d %s", rec.Code, rec.Body)
		}
	}
	ph := pricing.Handler{DB: pool}
	mkItem := func(name string) uuid.UUID {
		rec := httptest.NewRecorder()
		body := fmt.Sprintf(`{"category_name":"chicken","name":%q,"unit":"kg","price":300,"stock_link":{"stock_item_id":%q,"yield_percent":65}}`, name, chicken)
		ph.CreateItem(rec, owner(httptest.NewRequest(http.MethodPost, "/v1/prices/items", strings.NewReader(body))))
		if rec.Code != 201 {
			t.Fatalf("create item: %d %s", rec.Code, rec.Body)
		}
		var out struct{ ID uuid.UUID }
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out.ID
	}
	skinless, skin := mkItem("Skinless chicken"), mkItem("With skin")

	t.Run("linked stock returns 409 with the names", func(t *testing.T) {
		code, body := del(owner, chicken, "")
		if code != 409 || !strings.Contains(body, "this stock is used by: Skinless chicken, With skin. Remove the link first") {
			t.Fatalf("%d %s", code, body)
		}
		if !strings.Contains(list(), "Chicken (whole)") {
			t.Fatal("row must still be listed")
		}
	})
	t.Run("cashier cannot delete (route role check is in main.go), farm manager cannot delete shop stock", func(t *testing.T) {
		code, _ := del(as("farm_manager"), eggs, "")
		if code != 403 {
			t.Fatalf("status %d", code)
		}
	})
	t.Run("delete hides the row from every list and match", func(t *testing.T) {
		if code, body := del(owner, eggs, ""); code != 204 || body != "" {
			t.Fatalf("%d %q", code, body)
		}
		if strings.Contains(list(), `"Egg"`) {
			t.Fatalf("still listed: %s", list())
		}
		lh := lookup.Handler{DB: pool}
		rec := httptest.NewRecorder()
		lh.Match(rec, owner(httptest.NewRequest(http.MethodGet, "/v1/items/match?name=Egg&scope=stock", nil)))
		if strings.Contains(rec.Body.String(), eggs.String()) {
			t.Fatalf("match still returns it: %s", rec.Body)
		}
	})
	t.Run("second delete returns 404", func(t *testing.T) {
		if code, body := del(owner, eggs, ""); code != 404 || !strings.Contains(body, "stock item not found") {
			t.Fatalf("%d %s", code, body)
		}
	})
	t.Run("stock-in of the same name starts at the new quantity", func(t *testing.T) {
		stockIn("Egg", "trays", 4)
		var q float64
		var active bool
		must(pool.QueryRow(ctx, `select quantity::float8, active from stock_items where shop_id = $1 and name_norm = 'egg'`, shop).Scan(&q, &active))
		if q != 4 || !active {
			t.Fatalf("quantity %v active %v", q, active)
		}
		if !strings.Contains(list(), `"Egg"`) {
			t.Fatal("not listed again")
		}
	})
	t.Run("a bill does not reduce a removed row", func(t *testing.T) {
		must2 := func(code int) {
			if code != 204 {
				t.Fatalf("delete: %d", code)
			}
		}
		code, _ := del(owner, eggs, "")
		must2(code)
		body := fmt.Sprintf(`{"id":%q,"location_id":%q,"payment_mode":"cash","lines":[{"name":"Egg","qty":1,"rate":10,"unit":"tray"}]}`, uuid.New(), shopLoc)
		rec := httptest.NewRecorder()
		Handler{DB: pool}.Create(rec, owner(httptest.NewRequest(http.MethodPost, "/v1/bills", strings.NewReader(body))))
		if rec.Code != 201 {
			t.Fatalf("bill %d %s", rec.Code, rec.Body)
		}
		var q float64
		must(pool.QueryRow(ctx, `select quantity::float8 from stock_items where id = $1`, eggs).Scan(&q))
		if q != 4 {
			t.Fatalf("removed row changed to %v", q)
		}
	})
	t.Run("?unlink=true clears the links and deletes", func(t *testing.T) {
		if code, body := del(owner, chicken, "?unlink=true"); code != 204 {
			t.Fatalf("%d %s", code, body)
		}
		var n int
		must(pool.QueryRow(ctx, `select count(*)::int from items where id = any($1::uuid[]) and stock_name is null`, []string{skinless.String(), skin.String()}).Scan(&n))
		if n != 2 {
			t.Fatalf("links left: %d unlinked", n)
		}
		if strings.Contains(list(), "Chicken (whole)") {
			t.Fatal("still listed")
		}
	})
	t.Run("farm manager can delete farm stock", func(t *testing.T) {
		var farmStock uuid.UUID
		must(pool.QueryRow(ctx, `insert into stock_items (shop_id, location_id, name, name_norm, unit, quantity)
			values ($1, $2, 'Birds', 'bird', 'birds', 50) returning id`, shop, farmLoc).Scan(&farmStock))
		if code, body := del(as("farm_manager"), farmStock, ""); code != 204 {
			t.Fatalf("%d %s", code, body)
		}
	})
	t.Run("another shop's id is 404", func(t *testing.T) {
		if code, _ := del(owner, uuid.New(), ""); code != 404 {
			t.Fatalf("status %d", code)
		}
	})
}
