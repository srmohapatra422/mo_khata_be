-- +goose Up
-- The parent category of a stock item (Chicken, Fish, Eggs ...). Stock is kept in kg for meat and fish.
-- bird_kg / bird_count: the kilos that came in together with a bird count (optional, for reference), so the
-- average weight of one bird is bird_kg / bird_count. A bird sold by count is taken off kg stock with it.
alter table stock_items
  add column category_id uuid references categories(id) on delete set null,
  add column bird_kg numeric(14,3) not null default 0 check (bird_kg >= 0),
  add column bird_count numeric(14,3) not null default 0 check (bird_count >= 0);

-- +goose Down
alter table stock_items drop column if exists category_id, drop column if exists bird_kg, drop column if exists bird_count;
