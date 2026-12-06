package db

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// OpenFinanceItem is a bank connection (Pluggy item) of the ledger.
type OpenFinanceItem struct {
	ID         int64
	ItemID     string
	Connector  string
	Status     string
	ImportFrom time.Time // zero = all history
	CreatedAt  time.Time
	SyncedAt   time.Time // zero = never synced
	SyncError  string
	RetryFrom  time.Time // oldest transaction left out by a conflict (zero = none)
	// BankEnabled: bank accounts are imported too; off, only credit cards
	// (the most reliable data) are.
	BankEnabled bool
	// Balances of the connection's accounts and investments at BalancesAt.
	Balances   []OFBalance
	BalancesAt time.Time // zero = never read
}

// OFBalance is the balance of one bank account or investment of a connection.
type OFBalance struct {
	ID      string `json:"id"`   // Pluggy id
	Kind    string `json:"kind"` // account | investment
	Name    string `json:"name"`
	Subtype string `json:"subtype,omitempty"` // CHECKING_ACCOUNT, CDB...
	Balance int64  `json:"balance_cents"`
}

const ofItemCols = `id, item_id, connector, status, import_from, created_at, synced_at, sync_error, retry_from, bank_enabled, balances, balances_at`

func scanOFItem(r pgx.Row) (OpenFinanceItem, error) {
	var it OpenFinanceItem
	var synced, from, retry, balAt *time.Time
	var bal []byte
	err := r.Scan(&it.ID, &it.ItemID, &it.Connector, &it.Status, &from, &it.CreatedAt, &synced, &it.SyncError, &retry, &it.BankEnabled, &bal, &balAt)
	if err == nil {
		err = json.Unmarshal(bal, &it.Balances)
	}
	if balAt != nil {
		it.BalancesAt = *balAt
	}
	if retry != nil {
		it.RetryFrom = *retry
	}
	if synced != nil {
		it.SyncedAt = *synced
	}
	if from != nil {
		it.ImportFrom = *from
	}
	return it, err
}

func (s *Store) OpenFinanceItems() ([]OpenFinanceItem, error) {
	rows, err := s.query(`SELECT ` + ofItemCols + ` FROM open_finance_items ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OpenFinanceItem
	for rows.Next() {
		it, err := scanOFItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

func (s *Store) OpenFinanceItem(id int64) (OpenFinanceItem, error) {
	return scanOFItem(s.queryRow(`SELECT `+ofItemCols+` FROM open_finance_items WHERE id = $1`, id))
}

// AddOpenFinanceItem links a Pluggy item to the ledger; linking it again
// updates the bank name and status. ok=false when the item already belongs
// to another ledger (the global unique key, invisible through RLS).
func (s *Store) AddOpenFinanceItem(itemID, connector, status string, importFrom time.Time) (id int64, ok bool, err error) {
	err = s.InTx(func(s *Store) error {
		err := s.queryRow(`INSERT INTO open_finance_items (item_id, connector, status, import_from) VALUES ($1, $2, $3, $4)
			ON CONFLICT (item_id) DO NOTHING RETURNING id`, itemID, connector, status, nullDate(importFrom)).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			// already linked: to this ledger (visible) or to another one
			err = s.queryRow(`UPDATE open_finance_items SET connector = $2, status = $3 WHERE item_id = $1 RETURNING id`,
				itemID, connector, status).Scan(&id)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
		}
		if err != nil {
			return err
		}
		ok = true
		return s.exec(`INSERT INTO open_finance_ledgers (ledger_id) VALUES (current_ledger()) ON CONFLICT DO NOTHING`)
	})
	return id, ok, err
}

// DeleteOpenFinanceItem unlinks an item (the transactions it imported stay).
func (s *Store) DeleteOpenFinanceItem(id int64) error {
	return s.InTx(func(s *Store) error {
		if err := s.exec(`DELETE FROM open_finance_items WHERE id = $1`, id); err != nil {
			return err
		}
		return s.exec(`DELETE FROM open_finance_ledgers WHERE ledger_id = current_ledger()
			AND NOT EXISTS (SELECT 1 FROM open_finance_items)`)
	})
}

// MarkOpenFinanceSync records the outcome of a sync of item id; retryFrom is
// kept for the next sync (zero = nothing left out).
func (s *Store) MarkOpenFinanceSync(id int64, status, syncErr string, at, retryFrom time.Time) error {
	if syncErr != "" {
		return s.exec(`UPDATE open_finance_items SET status = $2, sync_error = $3 WHERE id = $1`, id, status, syncErr)
	}
	return s.exec(`UPDATE open_finance_items SET status = $2, sync_error = '', synced_at = $3, retry_from = $4 WHERE id = $1`,
		id, status, at, nullDate(retryFrom))
}

// SaveOpenFinanceBalances records the balances read from item id.
func (s *Store) SaveOpenFinanceBalances(id int64, b []OFBalance, at time.Time) error {
	if b == nil {
		b = []OFBalance{}
	}
	raw, err := json.Marshal(b)
	if err != nil {
		return err
	}
	return s.exec(`UPDATE open_finance_items SET balances = $2, balances_at = $3 WHERE id = $1`, id, raw, at)
}

// OpenFinanceSeen returns which of ids were already handled by a sync.
func (s *Store) OpenFinanceSeen(ids []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := s.query(`SELECT external_id FROM open_finance_seen WHERE external_id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	seen, err := pgx.CollectRows(rows, pgx.RowTo[string])
	for _, id := range seen {
		out[id] = true
	}
	return out, err
}

func nullDate(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}

// SetOpenFinanceBank turns importing the bank accounts on or off. Turning it
// on makes the next sync read the whole history again (the account's).
func (s *Store) SetOpenFinanceBank(id int64, on bool) error {
	if on {
		return s.exec(`UPDATE open_finance_items SET bank_enabled = true, synced_at = NULL WHERE id = $1 AND NOT bank_enabled`, id)
	}
	return s.exec(`UPDATE open_finance_items SET bank_enabled = false WHERE id = $1`, id)
}

// OFSeen is a bank transaction handled by a sync; Entry is the app
// transaction it was judged a duplicate of (0 = none).
type OFSeen struct {
	ID    string
	Entry int64
}

// OpenFinanceClaimed returns the app transactions some bank transaction was
// already judged a duplicate of.
func (s *Store) OpenFinanceClaimed() (map[int64]bool, error) {
	rows, err := s.query(`SELECT entry_id FROM open_finance_seen WHERE entry_id IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	out := make(map[int64]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out, err
}

// SaveOpenFinanceSync inserts the imported transactions and marks every id
// in seen as handled, all or nothing.
func (s *Store) SaveOpenFinanceSync(ins []TxInput, seen []OFSeen, del []int64) ([]int64, error) {
	var ids []int64
	err := s.InTx(func(s *Store) error {
		for _, id := range del {
			if err := s.exec(`DELETE FROM transactions WHERE id = $1`, id); err != nil {
				return err
			}
		}
		for _, in := range ins {
			id, err := s.insert(txInsert, s.txArgs(in)...)
			if err != nil {
				return err
			}
			ids = append(ids, id)
		}
		for _, e := range seen {
			if err := s.exec(`INSERT INTO open_finance_seen (external_id, entry_id) VALUES ($1, NULLIF($2, 0)) ON CONFLICT DO NOTHING`, e.ID, e.Entry); err != nil {
				return err
			}
		}
		return nil
	})
	return ids, err
}

// OpenFinanceLedgers lists the ledgers with at least one connection.
func (d *DB) OpenFinanceLedgers(ctx context.Context) ([]int64, error) {
	rows, err := d.pool.Query(ctx, `SELECT ledger_id FROM open_finance_ledgers ORDER BY ledger_id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}

// TxIDsBySource returns the ids of transactions from source dated in [from, to].
func (s *Store) TxIDsBySource(source string, from, to time.Time) (map[int64]bool, error) {
	rows, err := s.query(`SELECT id FROM transactions WHERE source = $1 AND date BETWEEN $2 AND $3`, source, from, to)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	out := make(map[int64]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out, err
}

// OpenFinanceCredentials is the ledger's own Pluggy account (Meu Pluggy).
type OpenFinanceCredentials struct {
	ClientID  string
	SecretEnc []byte // sealed with the server key; never shown
	CreatedBy int64  // who saved them (0 = unknown)
	UpdatedAt time.Time
}

// OpenFinanceCredentials returns the ledger's Pluggy account (ok=false: none).
func (s *Store) OpenFinanceCredentials() (OpenFinanceCredentials, bool, error) {
	var c OpenFinanceCredentials
	var by *int64
	err := s.queryRow(`SELECT client_id, secret_enc, created_by, updated_at FROM open_finance_credentials`).Scan(&c.ClientID, &c.SecretEnc, &by, &c.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, false, nil
	}
	if by != nil {
		c.CreatedBy = *by
	}
	return c, err == nil, err
}

// SaveOpenFinanceCredentials stores (or replaces) the ledger's Pluggy
// account; the author is the store's acting user.
func (s *Store) SaveOpenFinanceCredentials(clientID string, secretEnc []byte) error {
	return s.exec(`INSERT INTO open_finance_credentials (client_id, secret_enc, created_by) VALUES ($1, $2, $3)
		ON CONFLICT (ledger_id) DO UPDATE SET client_id = EXCLUDED.client_id, secret_enc = EXCLUDED.secret_enc,
		  created_by = EXCLUDED.created_by, updated_at = now()`, clientID, secretEnc, nz(s.userID))
}

func (s *Store) DeleteOpenFinanceCredentials() error {
	return s.exec(`DELETE FROM open_finance_credentials`)
}

// OrphanCredit is an imported card purchase that sits on no card.
type OrphanCredit struct {
	ID   int64
	Date time.Time
}

// OrphanCreditPurchases lists the credit purchases from source that are on no
// card (they were imported before a card existed). Whole-fatura totals
// (category billCategory) are left out: they are bills, not purchases.
func (s *Store) OrphanCreditPurchases(source, billCategory string) ([]OrphanCredit, error) {
	rows, err := s.query(`SELECT t.id, t.date FROM transactions t JOIN categories c ON c.id = t.category_id
		WHERE t.source = $1 AND t.kind = 'expense' AND t.payment_method = 'credito' AND t.card_id IS NULL
		AND lower(c.name) <> lower($2) ORDER BY t.date, t.id`, source, billCategory)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OrphanCredit
	for rows.Next() {
		var o OrphanCredit
		if err := rows.Scan(&o.ID, &o.Date); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// TxCharge puts a transaction on a card statement.
type TxCharge struct {
	ID        int64
	Statement string // "2026-11"
	CashDate  time.Time
}

// ChargeTransactions puts purchases that are on no card on cardID, all or
// nothing.
func (s *Store) ChargeTransactions(cardID int64, rows []TxCharge) error {
	return s.InTx(func(s *Store) error {
		for _, r := range rows {
			if err := s.exec(`UPDATE transactions SET card_id = $2, statement_month = $3, cash_date = $4 WHERE id = $1 AND card_id IS NULL`,
				r.ID, cardID, r.Statement, r.CashDate); err != nil {
				return err
			}
		}
		return nil
	})
}

// ResetOpenFinanceImport deletes every transaction imported from source and
// forgets what the syncs handled, so the next sync reads the whole history
// again. It returns how many transactions were deleted.
func (s *Store) ResetOpenFinanceImport(source string) (int, error) {
	var n int
	err := s.InTx(func(s *Store) error {
		if err := s.exec(`DELETE FROM open_finance_seen`); err != nil {
			return err
		}
		if err := s.queryRow(`WITH d AS (DELETE FROM transactions WHERE source = $1 RETURNING 1) SELECT count(*) FROM d`, source).Scan(&n); err != nil {
			return err
		}
		return s.exec(`UPDATE open_finance_items SET synced_at = NULL, retry_from = NULL`)
	})
	return n, err
}

// TxIDsByExternal finds the transactions imported from these external ids.
func (s *Store) TxIDsByExternal(exts []string) (map[string]int64, error) {
	out := map[string]int64{}
	if len(exts) == 0 {
		return out, nil
	}
	rows, err := s.query(`SELECT external_id, id FROM transactions WHERE external_id = ANY($1)`, exts)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var ext string
		var id int64
		if err := rows.Scan(&ext, &id); err != nil {
			return nil, err
		}
		out[ext] = id
	}
	return out, rows.Err()
}
