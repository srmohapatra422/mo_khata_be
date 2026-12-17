-- +goose Up
-- A price item (what you sell) can be linked to the stock item it comes from.
-- Example: you buy and stock "Chicken (whole)" in kg, and sell "Skinless chicken" and
-- "Chicken with skin" in kg. Selling 1 kg skinless at a 65% yield takes 1 / 0.65 kg off the whole chicken.
-- stock_name / stock_unit name the stock item (it is kept per location, so the link is by name + unit).
alter table items
  add column stock_name text,
  add column stock_unit text check (stock_unit in ('kg','birds','trays','pieces')),
  add column yield_percent numeric(5,2) not null default 100 check (yield_percent > 0 and yield_percent <= 100),
  add constraint items_stock_link_both check ((stock_name is null) = (stock_unit is null));

-- +goose Down
alter table items
  drop constraint if exists items_stock_link_both,
  drop column if exists yield_percent,
  drop column if exists stock_unit,
  drop column if exists stock_name;
