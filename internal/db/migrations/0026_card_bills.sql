-- The bank's own record of a fatura, read through Open Finance: the bill,
-- its real closing and due dates, what it charged and what was paid on it.
-- total_cents (the declared total) follows bank_total_cents unless the
-- person declared another value.
ALTER TABLE card_statements
  ADD COLUMN bank_bill_id     text,
  ADD COLUMN bank_total_cents bigint,
  ADD COLUMN close_date       date,
  ADD COLUMN due_date         date,
  ADD COLUMN paid_cents       bigint,
  ADD COLUMN paid_on          date;
