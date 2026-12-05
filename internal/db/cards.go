package db

import (
	"errors"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"controle-gastos/internal/finance"
)

// ---------- cards ----------

const cardSelect = `SELECT id, name, closing_day, due_day, limit_cents, active FROM cards`

func scanCard(sc interface{ Scan(...any) error }) (finance.CreditCard, error) {
	var c finance.CreditCard
	err := sc.Scan(&c.ID, &c.Name, &c.ClosingDay, &c.DueDay, &c.Limit, &c.Active)
	return c, err
}

// Cards lists the ledger's credit cards, active first.
func (s *Store) Cards() ([]finance.CreditCard, error) {
	rows, err := s.query(cardSelect + ` ORDER BY active DESC, lower(name)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []finance.CreditCard
	for rows.Next() {
		c, err := scanCard(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// CardMap is every card by id.
func (s *Store) CardMap() (map[int64]finance.CreditCard, error) {
	cs, err := s.Cards()
	if err != nil {
		return nil, err
	}
	m := make(map[int64]finance.CreditCard, len(cs))
	for _, c := range cs {
		m[c.ID] = c
	}
	return m, nil
}

func (s *Store) Card(id int64) (finance.CreditCard, error) {
	return scanCard(s.queryRow(cardSelect+` WHERE id = $1`, id))
}

// SaveCard inserts (ID == 0) or updates a card and returns its id.
func (s *Store) SaveCard(c finance.CreditCard) (int64, error) {
	if c.ID == 0 {
		return s.insert(`INSERT INTO cards (name, closing_day, due_day, limit_cents, active) VALUES ($1, $2, $3, $4, $5)`,
			c.Name, c.ClosingDay, c.DueDay, c.Limit, c.Active)
	}
	err := s.exec(`UPDATE cards SET name = $1, closing_day = $2, due_day = $3, limit_cents = $4, active = $5 WHERE id = $6`,
		c.Name, c.ClosingDay, c.DueDay, c.Limit, c.Active, c.ID)
	return c.ID, err
}

// RedateCard moves the cash date of every purchase on the card to its
// statement's due date (after the due day changed). Statements are kept.
func (s *Store) RedateCard(c finance.CreditCard) error {
	months, err := s.cardStatementMonths(c.ID)
	if err != nil {
		return err
	}
	return s.InTx(func(s *Store) error {
		for _, m := range months {
			if err := s.exec(`UPDATE transactions SET cash_date = $1 WHERE card_id = $2 AND statement_month = $3`,
				c.Due(m), c.ID, m.String()); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) cardStatementMonths(cardID int64) ([]finance.Month, error) {
	rows, err := s.query(`SELECT DISTINCT statement_month FROM transactions WHERE card_id = $1`, cardID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []finance.Month
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		m, err := finance.ParseMonth(v)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// CardTxCount is how many transactions are charged to the card.
func (s *Store) CardTxCount(id int64) (int, error) {
	var n int
	err := s.queryRow(`SELECT count(*) FROM transactions WHERE card_id = $1`, id).Scan(&n)
	return n, err
}

// DeleteCard removes a card with no transactions (and its declared totals).
func (s *Store) DeleteCard(id int64) error {
	return s.exec(`DELETE FROM cards WHERE id = $1`, id)
}

// ---------- statements ----------

// SetStatementTotal records the total the bank charges for a statement
// (valor cheio); 0 clears it.
func (s *Store) SetStatementTotal(cardID int64, m finance.Month, cents int64) error {
	if cents == 0 {
		return s.exec(`DELETE FROM card_statements WHERE card_id = $1 AND month = $2`, cardID, m.String())
	}
	return s.exec(`INSERT INTO card_statements (card_id, month, total_cents) VALUES ($1, $2, $3)
		ON CONFLICT (ledger_id, card_id, month) DO UPDATE SET total_cents = EXCLUDED.total_cents`, cardID, m.String(), cents)
}

type statementKey struct {
	card  int64
	month finance.Month
}

// Statements sums every statement of the cards in [from, to]: the items
// stored on it and the declared total. Months with neither are left out.
func (s *Store) Statements(cards map[int64]finance.CreditCard, from, to finance.Month) ([]finance.Statement, error) {
	sums := map[statementKey]*finance.Statement{}
	get := func(k statementKey) *finance.Statement {
		st, ok := sums[k]
		if !ok {
			st = &finance.Statement{Card: cards[k.card], Month: k.month}
			sums[k] = st
		}
		return st
	}
	rows, err := s.query(`SELECT card_id, statement_month, sum(amount_cents), count(*) FROM transactions
		WHERE card_id IS NOT NULL AND statement_month BETWEEN $1 AND $2 GROUP BY 1, 2`, from.String(), to.String())
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var k statementKey
		var m string
		var sum int64
		var n int
		if err := rows.Scan(&k.card, &m, &sum, &n); err != nil {
			rows.Close()
			return nil, err
		}
		if k.month, err = finance.ParseMonth(m); err != nil {
			rows.Close()
			return nil, err
		}
		st := get(k)
		st.Items, st.Count = sum, n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows, err = s.query(`SELECT card_id, month, total_cents, bank_total_cents, paid_cents, paid_on, due_date
		FROM card_statements WHERE month BETWEEN $1 AND $2`, from.String(), to.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var k statementKey
		var m string
		var total int64
		var bank, paid *int64
		var on, due *time.Time
		if err := rows.Scan(&k.card, &m, &total, &bank, &paid, &on, &due); err != nil {
			return nil, err
		}
		if k.month, err = finance.ParseMonth(m); err != nil {
			return nil, err
		}
		st := get(k)
		st.Declared, st.HasTotal = total, true
		if bank != nil {
			st.HasBank, st.BankTotal = true, *bank
			if paid != nil {
				st.Paid = *paid
			}
			if on != nil {
				st.PaidOn = *on
			}
			if due != nil {
				st.BankDue = *due
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]finance.Statement, 0, len(sums))
	for _, st := range sums {
		if _, ok := cards[st.Card.ID]; ok {
			out = append(out, *st)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Month != out[j].Month {
			return out[i].Month > out[j].Month
		}
		return out[i].Card.Name < out[j].Card.Name
	})
	return out, nil
}

// StatementItems lists the transactions billed on one statement.
func (s *Store) StatementItems(cardID int64, m finance.Month) ([]finance.Entry, error) {
	rows, err := s.query(txSelect+` WHERE t.card_id = $1 AND t.statement_month = $2 ORDER BY t.date, t.id`, cardID, m.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []finance.Entry
	for rows.Next() {
		e, err := scanTx(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// InstallmentParcels lists the parcels n of `of` already on the card's
// statement (the caller picks the one that matches by value or description).
func (s *Store) InstallmentParcels(cardID int64, n, of int, statement finance.Month) ([]finance.Entry, error) {
	return s.entries(txSelect+` WHERE t.card_id = $1 AND t.installment_n = $2 AND t.installment_of = $3
		AND t.statement_month = $4 ORDER BY t.id`, cardID, n, of, statement.String())
}

// ParcelsOf lists every parcel of `of`-parcel purchases on the card.
func (s *Store) ParcelsOf(cardID int64, of int) ([]finance.Entry, error) {
	return s.entries(txSelect+` WHERE t.card_id = $1 AND t.installment_of = $2 ORDER BY t.id`, cardID, of)
}

func (s *Store) entries(q string, args ...any) ([]finance.Entry, error) {
	rows, err := s.query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []finance.Entry
	for rows.Next() {
		e, err := scanTx(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// billProjected puts projected card recurrences on their statement.
func billProjected(cards map[int64]finance.CreditCard, es []finance.Entry) {
	for i := range es {
		c, ok := cards[es[i].CardID]
		if !ok || es[i].Payment != finance.Credit {
			es[i].CardID = 0
			continue
		}
		es[i].Card = c.Name
		es[i].Statement = c.StatementFor(es[i].Date)
		es[i].CashDate = c.Due(es[i].Statement)
	}
}

// statementRests are the undetailed parts of declared statement totals whose
// closing date falls in [from, to]. Projected card recurrences on a statement
// count as its items, like the stored ones.
func (s *Store) statementRests(cards map[int64]finance.CreditCard, from, to finance.Month, proj []finance.Entry) ([]finance.Entry, error) {
	if len(cards) == 0 {
		return nil, nil
	}
	// a statement closing the month before can be due inside the window
	sts, err := s.Statements(cards, from.Add(-1), to)
	if err != nil {
		return nil, err
	}
	// the undetailed part follows its category's budget choice
	var off bool
	if err := s.queryRow(`SELECT COALESCE(bool_or(NOT in_budget), false) FROM categories WHERE kind = 'expense' AND name = $1`, finance.RestCategory).Scan(&off); err != nil {
		return nil, err
	}
	var out []finance.Entry
	for _, st := range sts {
		if !st.HasTotal {
			continue
		}
		if m := finance.MonthOf(st.Card.Due(st.Month)); m < from || m > to {
			continue
		}
		for _, e := range proj {
			if e.CardID == st.Card.ID && e.Statement == st.Month {
				st.Items += e.Amount
			}
		}
		if st.Rest() > 0 {
			e := st.RestEntry()
			e.OffBudget = off
			out = append(out, e)
		}
	}
	return out, nil
}

// Charge bills the transaction on card c (when ok): its statement comes from
// the date and the closing day, its cash date is that statement's due date.
func (in TxInput) Charge(c finance.CreditCard, ok bool) TxInput {
	if !ok {
		return in
	}
	in.CardID = c.ID
	in.Statement = c.StatementFor(in.Date)
	in.CashDate = c.Due(in.Statement)
	return in
}

// DeleteInstallmentsFrom deletes parcels n.. of an installment group.
func (s *Store) DeleteInstallmentsFrom(group int64, n int) (int, error) {
	var count int
	err := s.queryRow(`WITH d AS (DELETE FROM transactions WHERE installment_group = $1 AND installment_n >= $2 RETURNING 1)
		SELECT count(*) FROM d`, group, n).Scan(&count)
	return count, err
}

// BankBill is a fatura as the bank issued it (Open Finance).
type BankBill struct {
	CardID     int64
	Month      finance.Month
	BillID     string
	Total      int64
	Close, Due time.Time // zero: not told
	Paid       int64
	PaidOn     time.Time
}

// SaveBankBills records the bank's faturas. A statement with no declared
// total, or whose declared total is the one the bank gave before, takes the
// bank's total; a total the person declared stays.
func (s *Store) SaveBankBills(bills []BankBill) error {
	return s.InTx(func(s *Store) error {
		for _, b := range bills {
			if err := s.exec(`INSERT INTO card_statements (card_id, month, total_cents, bank_bill_id, bank_total_cents, close_date, due_date, paid_cents, paid_on)
				VALUES ($1, $2, $3, $4, $3, $5, $6, $7, $8)
				ON CONFLICT (ledger_id, card_id, month) DO UPDATE SET
					total_cents = CASE WHEN card_statements.bank_total_cents IS NOT NULL AND card_statements.total_cents = card_statements.bank_total_cents
						THEN EXCLUDED.total_cents ELSE card_statements.total_cents END,
					bank_bill_id = EXCLUDED.bank_bill_id, bank_total_cents = EXCLUDED.bank_total_cents,
					close_date = EXCLUDED.close_date, due_date = EXCLUDED.due_date,
					paid_cents = EXCLUDED.paid_cents, paid_on = EXCLUDED.paid_on`,
				b.CardID, b.Month.String(), b.Total, b.BillID, nullDate(b.Close), nullDate(b.Due), b.Paid, nullDate(b.PaidOn)); err != nil {
				return err
			}
		}
		return nil
	})
}

// StatementBank is the bank's record of a fatura, if Open Finance read it.
func (s *Store) StatementBank(cardID int64, m finance.Month) (BankBill, bool, error) {
	b := BankBill{CardID: cardID, Month: m}
	var id *string
	var total, paid *int64
	var cl, due, on *time.Time
	err := s.queryRow(`SELECT bank_bill_id, bank_total_cents, close_date, due_date, paid_cents, paid_on
		FROM card_statements WHERE card_id = $1 AND month = $2`, cardID, m.String()).Scan(&id, &total, &cl, &due, &paid, &on)
	if errors.Is(err, pgx.ErrNoRows) {
		return b, false, nil
	}
	if err != nil || id == nil || total == nil {
		return b, false, err
	}
	b.BillID, b.Total = *id, *total
	if cl != nil {
		b.Close = *cl
	}
	if due != nil {
		b.Due = *due
	}
	if paid != nil {
		b.Paid = *paid
	}
	if on != nil {
		b.PaidOn = *on
	}
	return b, true, nil
}

// TxPlace moves an imported card transaction to the fatura the bank put it on.
type TxPlace struct {
	ExternalID string
	CardID     int64
	Statement  finance.Month
	CashDate   time.Time
}

// PlaceTransactions moves imported transactions to the faturas the bank put
// them on: the one imported from the bank transaction, or the one it was
// judged a duplicate of (only on the same card, and only when something
// changes).
func (s *Store) PlaceTransactions(rows []TxPlace) error {
	return s.InTx(func(s *Store) error {
		for _, r := range rows {
			if err := s.exec(`UPDATE transactions SET statement_month = $3, cash_date = $4
				WHERE (external_id = $1 OR id = (SELECT entry_id FROM open_finance_seen WHERE external_id = $1))
				AND card_id = $2 AND (statement_month IS DISTINCT FROM $3 OR cash_date IS DISTINCT FROM $4)`,
				r.ExternalID, r.CardID, r.Statement.String(), r.CashDate); err != nil {
				return err
			}
		}
		return nil
	})
}
