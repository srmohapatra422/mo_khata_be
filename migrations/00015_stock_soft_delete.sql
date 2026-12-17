-- +goose Up
-- Removing a stock item hides it. History (movements, bills, close-day) keeps pointing at the row.
alter table stock_items
  add column active boolean not null default true,
  add column deleted_at timestamptz;

-- +goose Down
alter table stock_items drop column if exists deleted_at, drop column if exists active;
