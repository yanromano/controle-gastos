-- A purchase that covers several months (a yearly subscription paid at
-- once, a course for two years): the monthly cost view spreads it over the
-- months it covers. Linked to the transaction when there is one; a cost
-- paid outside the app's accounts has none.
CREATE TABLE spread_costs (
  ledger_id         bigint NOT NULL DEFAULT current_ledger() REFERENCES ledgers (id) ON DELETE CASCADE,
  id                bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  description       text NOT NULL,
  amount_cents      bigint NOT NULL CHECK (amount_cents > 0),
  currency          text,
  orig_amount_cents bigint,
  fx_rate           double precision,
  months            integer NOT NULL CHECK (months BETWEEN 2 AND 120),
  start_month       text NOT NULL CHECK (start_month ~ '^\d{4}-\d{2}$'),
  transaction_id    bigint,
  UNIQUE (ledger_id, id),
  FOREIGN KEY (transaction_id) REFERENCES transactions (id) ON DELETE CASCADE
);
CREATE UNIQUE INDEX spread_costs_tx ON spread_costs (ledger_id, transaction_id) WHERE transaction_id IS NOT NULL;
ALTER TABLE spread_costs ENABLE ROW LEVEL SECURITY;
ALTER TABLE spread_costs FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant ON spread_costs USING (ledger_id = current_ledger()) WITH CHECK (ledger_id = current_ledger());
