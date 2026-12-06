package finance

import "time"

// CreditCard is a credit card. Purchases are grouped into monthly statements
// (faturas): a statement is named by the month it closes in, and its total
// leaves the cash on the due date.
type CreditCard struct {
	ID         int64
	Name       string
	ClosingDay int   // dia do fechamento, 1–31 (clamped to the month's length)
	DueDay     int   // dia do vencimento, 1–31
	Limit      int64 // limite de crédito em centavos; 0 = não informado
	Active     bool
}

// StatementFor is the statement a purchase on d falls into: the one closing
// this month, or the next one when bought on the closing day or after it.
func (c CreditCard) StatementFor(d time.Time) Month {
	m := MonthOf(d)
	if !d.Before(c.Closing(m)) {
		return m.Add(1)
	}
	return m
}

// Closing is the closing date of statement m.
func (c CreditCard) Closing(m Month) time.Time { return m.Day(c.ClosingDay) }

// Due is the due date of statement m: in the closing month when the due day
// comes after the closing day, otherwise in the following month.
func (c CreditCard) Due(m Month) time.Time {
	if c.DueDay > c.ClosingDay {
		return m.Day(c.DueDay)
	}
	return m.Add(1).Day(c.DueDay)
}

// StatementDueNear is the statement whose due date is closest to d (the bill
// being paid on d).
func (c CreditCard) StatementDueNear(d time.Time) Month {
	best, bestDiff := Month(0), time.Duration(-1)
	for m := MonthOf(d).Add(-2); m <= MonthOf(d).Add(1); m++ {
		diff := c.Due(m).Sub(d)
		if diff < 0 {
			diff = -diff
		}
		if bestDiff < 0 || diff < bestDiff {
			best, bestDiff = m, diff
		}
	}
	return best
}

// OpenStatement is the statement still taking purchases on day today.
func (c CreditCard) OpenStatement(today time.Time) Month { return c.StatementFor(today) }

// LimitUse is how much of the card's credit limit is taken: every statement
// not paid yet (due today or later), which includes the open one, a closed one
// waiting for its due date and the parcels already billed to future ones.
type LimitUse struct {
	Limit int64
	Used  int64
}

// Available is what is left of the limit (negative when over it).
func (u LimitUse) Available() int64 { return u.Limit - u.Used }

// Ratio is Used / Limit (0 without a limit).
func (u LimitUse) Ratio() float64 {
	if u.Limit <= 0 {
		return 0
	}
	return float64(u.Used) / float64(u.Limit)
}

// UseOfLimit sums the statements of c still unpaid on today.
func (c CreditCard) UseOfLimit(sts []Statement, today time.Time) LimitUse {
	u := LimitUse{Limit: c.Limit}
	today = DateOnly(today)
	for _, st := range sts {
		if !c.Due(st.Month).Before(today) {
			u.Used += st.Total()
		}
	}
	return u
}

// Statement is one fatura: the items charged to it and, optionally, the total
// the bank says it has (valor cheio). When the declared total is larger than
// the items, the difference counts as an undetailed card expense, so a fatura
// can be entered as one total, item by item, or partly both, never twice.
type Statement struct {
	Card     CreditCard
	Month    Month
	Items    int64 // soma dos lançamentos desta fatura
	Count    int
	Declared int64 // valor informado da fatura (0 = não informado)
	HasTotal bool
	// Bank is the fatura as the bank issued it (Open Finance): its total,
	// what was paid on it and when. HasBank = the bank told.
	HasBank   bool
	BankTotal int64
	Paid      int64
	PaidOn    time.Time
	BankDue   time.Time
}

// PaidInFull: the bank applied payments covering its whole total.
func (s Statement) PaidInFull() bool { return s.HasBank && s.Paid >= s.BankTotal }

// BankGap is what the app's items miss of the bank's total (negative: the
// app has more, e.g. a refund the app does not subtract).
func (s Statement) BankGap() int64 { return s.BankTotal - s.Items }

// Total is what the statement charges: the declared total or, if larger or
// not declared, the sum of its items.
func (s Statement) Total() int64 { return max(s.Items, s.Declared) }

// Rest is the undetailed part of a declared total.
func (s Statement) Rest() int64 { return max(0, s.Declared-s.Items) }

// RestCategory is the category name of the undetailed part of a fatura.
const RestCategory = "Fatura cartão"

// RestEntry is the entry standing for the undetailed part of the statement:
// dated on the closing day (competência) and paid on the due date.
func (s Statement) RestEntry() Entry {
	due := s.Card.Due(s.Month)
	if !s.BankDue.IsZero() {
		due = s.BankDue
	}
	if s.PaidInFull() && !s.PaidOn.IsZero() {
		due = s.PaidOn // paid early or late: it left the cash that day
	}
	return Entry{
		Kind: Expense, Date: s.Card.Closing(s.Month), Amount: s.Rest(), Category: RestCategory,
		Description: "Fatura " + s.Card.Name + " (não detalhado)", Payment: Credit,
		CardID: s.Card.ID, Card: s.Card.Name, Statement: s.Month, CashDate: due, StatementRest: true,
	}
}
