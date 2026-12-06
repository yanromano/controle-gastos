package db

import (
	"controle-gastos/internal/finance"
)

const spreadSelect = `SELECT id, description, amount_cents, COALESCE(currency, ''), COALESCE(orig_amount_cents, 0), COALESCE(fx_rate, 0),
	months, start_month, COALESCE(transaction_id, 0) FROM spread_costs`

// Spreads lists every spread purchase, newest start first.
func (s *Store) Spreads() ([]finance.Spread, error) {
	rows, err := s.query(spreadSelect + ` ORDER BY start_month DESC, id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []finance.Spread
	for rows.Next() {
		var sp finance.Spread
		var start string
		if err := rows.Scan(&sp.ID, &sp.Description, &sp.Amount, &sp.Currency, &sp.OrigAmount, &sp.FXRate, &sp.Months, &start, &sp.TxID); err != nil {
			return nil, err
		}
		if sp.Start, err = finance.ParseMonth(start); err != nil {
			return nil, err
		}
		out = append(out, sp)
	}
	return out, rows.Err()
}

// SaveSpread creates (ID 0) or updates a spread purchase and returns its id.
func (s *Store) SaveSpread(sp finance.Spread) (int64, error) {
	args := []any{sp.Description, sp.Amount, orNil(sp.Currency), orNil(sp.OrigAmount), orNil(sp.FXRate), sp.Months, sp.Start.String(), orNil(sp.TxID)}
	if sp.ID == 0 {
		return s.insert(`INSERT INTO spread_costs (description, amount_cents, currency, orig_amount_cents, fx_rate, months, start_month, transaction_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, args...)
	}
	return sp.ID, s.exec(`UPDATE spread_costs SET description = $1, amount_cents = $2, currency = $3, orig_amount_cents = $4, fx_rate = $5,
		months = $6, start_month = $7, transaction_id = $8 WHERE id = $9`, append(args, sp.ID)...)
}

// DeleteSpread removes a spread purchase (the transaction, if any, stays).
func (s *Store) DeleteSpread(id int64) error {
	return s.exec(`DELETE FROM spread_costs WHERE id = $1`, id)
}

// GroupParcels lists the parcels of a purchase entered in the app (one
// installment group).
func (s *Store) GroupParcels(group int64) ([]finance.Entry, error) {
	return s.entries(txSelect+` WHERE t.installment_group = $1 ORDER BY t.installment_n`, group)
}

// SetFixed marks expenses as fixed (or not) and returns how many changed.
func (s *Store) SetFixed(ids []int64, fixed bool) (int, error) {
	tag, err := s.q.Exec(s.ctx, `UPDATE transactions SET fixed = $2 WHERE id = ANY($1) AND kind = 'expense' AND fixed <> $2`, ids, fixed)
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

// orNil stores a zero value as NULL.
func orNil[T comparable](v T) any {
	var zero T
	if v == zero {
		return nil
	}
	return v
}
