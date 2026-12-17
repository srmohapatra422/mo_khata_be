-- +goose Up
-- How many sold units one stock unit gives. Eggs kept in trays and sold by the piece: 30.
-- Existing links are same-unit (kg/kg, tray/trays ...), so 1 keeps them working.
alter table items
  add column units_per_stock_unit numeric(14,6) not null default 1 check (units_per_stock_unit > 0);

-- +goose Down
alter table items drop column if exists units_per_stock_unit;
