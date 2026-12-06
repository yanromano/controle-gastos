package app

import (
	"sort"
	"strings"
	"time"

	"controle-gastos/internal/db"
	"controle-gastos/internal/finance"
)

// CardBill puts a bill the bank issued next to the app's fatura of the same
// month, to tell whether the app's faturas match what was charged and paid.
type CardBill struct {
	Account     string        // the bank's card account
	BillID      string        // the bank's bill
	Month       finance.Month // the app's statement: the month the bill closed in
	Close, Due  time.Time     // Close is zero when the bank does not tell it
	BankTotal   int64         // what the bank charged
	MinPayment  int64
	Paid        int64     // payments the bank applied to this bill
	PaidOn      time.Time // the last of them
	Charges     int64     // finance charges the bank lists (interest, fees, IOF): informational
	LinkedCount int       // card transactions the bank links to this bill
	LinkedDebit int64     // their purchases and charges
	LinkedCred  int64     // their credits (refunds, IOF back, payments received)
	CardID      int64     // the app card compared (0 = none)
	AppTotal    int64     // the app's fatura of Month on that card
	AppCount    int
}

// Diff is how much the bank charged beyond the app's fatura (negative: the
// app has more).
func (b CardBill) Diff() int64 { return b.BankTotal - b.AppTotal }

// CardBills reads the bills of a connection's cards from the bank and sets
// each next to the app's fatura of its month, newest first. Read only: it
// changes nothing, it answers "does every fatura match what I paid".
func (s *Service) CardBills(id int64) ([]CardBill, error) {
	if s.client() == nil {
		return nil, s.errOFOff()
	}
	biller, ok := s.of.(OFBiller)
	if !ok {
		return nil, invalid("o Open Finance configurado não lê faturas")
	}
	it, err := s.st.OpenFinanceItem(id)
	if err != nil {
		return nil, notFound(err, "conexão")
	}
	ctx := s.st.Context()
	pi, err := s.of.Item(ctx, it.ItemID)
	if err != nil {
		return nil, err
	}
	if pi.ClientUserID != s.of.ClientUserID(s.st.LedgerID()) {
		return nil, invalid("%s", OFOrphanMsg)
	}
	accounts, err := s.of.Accounts(ctx, it.ItemID)
	if err != nil {
		return nil, err
	}
	cards, err := s.Cards()
	if err != nil {
		return nil, err
	}
	var out []CardBill
	for _, a := range accounts {
		if !strings.EqualFold(a.Type, "CREDIT") {
			continue
		}
		card := ofAppCard(cards, a)
		bills, err := biller.Bills(ctx, a.ID)
		if err != nil {
			return nil, err
		}
		txs, err := s.of.Transactions(ctx, a.ID, it.ImportFrom)
		if err != nil {
			return nil, err
		}
		linked := map[string]*CardBill{}
		for _, b := range bills {
			cb := CardBill{Account: a.Name, BillID: b.ID, Due: ofDate(b.DueDate, s.loc), Close: ofDate(b.CloseDate, s.loc),
				BankTotal: finance.FromReais(b.TotalAmount), MinPayment: finance.FromReais(b.MinimumPayment), CardID: card.ID}
			switch {
			case !cb.Close.IsZero():
				cb.Month = finance.MonthOf(cb.Close)
			case card.ID != 0 && !cb.Due.IsZero():
				cb.Month = card.StatementDueNear(cb.Due)
			case !cb.Due.IsZero():
				cb.Month = finance.MonthOf(cb.Due)
			}
			for _, c := range b.FinanceCharges {
				cb.Charges += finance.FromReais(c.Amount)
			}
			for _, p := range b.Payments {
				cb.Paid += finance.FromReais(p.Amount)
				if d := ofDate(p.PaymentDate, s.loc); d.After(cb.PaidOn) {
					cb.PaidOn = d
				}
			}
			out = append(out, cb)
		}
		for i := range out {
			if out[i].BillID != "" {
				linked[out[i].BillID] = &out[i]
			}
		}
		for _, t := range txs {
			m := t.CreditCardMetadata
			if m == nil || linked[m.BillID] == nil {
				continue
			}
			cb := linked[m.BillID]
			cb.LinkedCount++
			v := finance.FromReais(t.Amount)
			if v < 0 {
				v = -v
			}
			if strings.EqualFold(t.Type, "CREDIT") {
				cb.LinkedCred += v
			} else {
				cb.LinkedDebit += v
			}
		}
		if card.ID != 0 {
			for i := range out {
				if out[i].CardID != card.ID || out[i].Month == 0 {
					continue
				}
				items, err := s.st.StatementItems(card.ID, out[i].Month)
				if err != nil {
					return nil, err
				}
				for _, e := range items {
					if !e.Projected {
						out[i].AppTotal += e.Amount
						out[i].AppCount++
					}
				}
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Due.After(out[j].Due) })
	return out, nil
}

// ofAppCard is the app card a bank card account is: the one with its name,
// else the wallet's only card.
func ofAppCard(cards []finance.CreditCard, a OFAccount) finance.CreditCard {
	for _, c := range cards {
		if strings.EqualFold(strings.TrimSpace(c.Name), strings.TrimSpace(a.Name)) {
			return c
		}
	}
	if len(cards) == 1 {
		return cards[0]
	}
	return finance.CreditCard{}
}

// CardBillItem is a card transaction the bank put on a bill, with what the
// import did with it.
type CardBillItem struct {
	Date        time.Time
	Description string
	Amount      int64 // positive: a charge; negative: a credit
	N, Total    int   // parcel n of total (0 = à vista)
	Status      string
	Note        string // why it is out, when it is
}

// CardBillItems lists the card transactions the bank links to one of its
// bills, each with what the import does with it: what the bank charged on
// that fatura, line by line, to find what the app's fatura lacks.
func (s *Service) CardBillItems(id int64, billID string) ([]CardBillItem, error) {
	if s.client() == nil {
		return nil, s.errOFOff()
	}
	it, err := s.st.OpenFinanceItem(id)
	if err != nil {
		return nil, notFound(err, "conexão")
	}
	pi, err := s.of.Item(s.st.Context(), it.ItemID)
	if err != nil {
		return nil, err
	}
	if pi.ClientUserID != s.of.ClientUserID(s.st.LedgerID()) {
		return nil, invalid("%s", OFOrphanMsg)
	}
	cands, err := s.ofFetch(it, func(OFAccount) time.Time { return time.Time{} })
	if err != nil {
		return nil, err
	}
	var out []CardBillItem
	for _, c := range cands {
		if !c.card || c.bill != billID {
			continue
		}
		r := CardBillItem{Date: c.tx.Date, Description: c.tx.Description, Amount: c.tx.Amount, N: c.n, Total: c.total, Status: OFNew}
		if c.tx.Kind == finance.Income {
			r.Amount = -r.Amount
		}
		switch {
		case c.ignore:
			r.Status, r.Note = OFSkipped, "fora da importação (pendente, sem data ou antes da data inicial)"
		case c.skip != "":
			r.Status, r.Note = OFSkipped, c.skip
		}
		out = append(out, r)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Date.Before(out[j].Date) })
	return out, nil
}

// ofBillInfo is where a bank bill sits in the app: its card, its statement
// (the month it closed in) and the day it leaves the cash: the day it was
// paid in full, else its due date.
type ofBillInfo struct {
	CardID int64
	Month  finance.Month
	Due    time.Time
}

// billCashDay is the day a fatura leaves the cash: the day the bank applied
// the payments that cover it (a fatura paid late or early leaves then), else
// its due date.
func billCashDay(due time.Time, total, paid int64, paidOn time.Time) time.Time {
	if total > 0 && paid >= total && !paidOn.IsZero() {
		return paidOn
	}
	return due
}

// ofBills reads the bills of the connection's cards: where each bill sits in
// the app, and the closed ones as the bank's record of the fatura. Best
// effort: a bank or a provider without bills leaves the faturas as the
// closing day makes them.
func (s *Service) ofBills(it db.OpenFinanceItem) (map[string]ofBillInfo, []db.BankBill) {
	biller, ok := s.of.(OFBiller)
	if !ok || !s.CardsEnabled() {
		return nil, nil
	}
	ctx := s.st.Context()
	accounts, err := s.of.Accounts(ctx, it.ItemID)
	if err != nil {
		return nil, nil
	}
	cards, err := s.Cards()
	if err != nil || len(cards) == 0 {
		return nil, nil
	}
	today := s.Today()
	info := map[string]ofBillInfo{}
	var bank []db.BankBill
	for _, a := range accounts {
		if !strings.EqualFold(a.Type, "CREDIT") {
			continue
		}
		card := ofAppCard(cards, a)
		if card.ID == 0 {
			continue
		}
		bills, err := biller.Bills(ctx, a.ID)
		if err != nil {
			continue
		}
		for _, b := range bills {
			cl, due := ofDate(b.CloseDate, s.loc), ofDate(b.DueDate, s.loc)
			var m finance.Month
			switch {
			case !cl.IsZero():
				m = finance.MonthOf(cl)
			case !due.IsZero():
				m = card.StatementDueNear(due)
			default:
				continue
			}
			if due.IsZero() {
				due = card.Due(m)
			}
			bb := db.BankBill{CardID: card.ID, Month: m, BillID: b.ID, Total: finance.FromReais(b.TotalAmount), Close: cl, Due: due}
			for _, p := range b.Payments {
				bb.Paid += finance.FromReais(p.Amount)
				if d := ofDate(p.PaymentDate, s.loc); d.After(bb.PaidOn) {
					bb.PaidOn = d
				}
			}
			info[b.ID] = ofBillInfo{CardID: card.ID, Month: m, Due: billCashDay(due, bb.Total, bb.Paid, bb.PaidOn)}
			if !cl.IsZero() && cl.After(today) {
				continue // still open: its total is not final
			}
			if bb.Total < 0 {
				bb.Total = 0 // a bill in credit charges nothing
			}
			bank = append(bank, bb)
		}
	}
	return info, bank
}

// ofPlaceOnBills puts each card purchase whose bill the bank tells on that
// bill's statement and due date: on the rows about to be imported, and as
// moves for the ones imported before (the bank closes a bill after its
// purchases came in, and closes it on its own calendar, not always on the
// card's closing day).
func ofPlaceOnBills(cands []ofCand, bills map[string]ofBillInfo) []db.TxPlace {
	var moves []db.TxPlace
	for i := range cands {
		c := &cands[i]
		b, ok := bills[c.bill]
		if !ok || !c.card || c.ignore || c.tx.Kind != finance.Expense {
			continue
		}
		c.tx.Statement, c.tx.CardID, c.billDue = b.Month, b.CardID, b.Due
		moves = append(moves, db.TxPlace{ExternalID: c.ext, CardID: b.CardID, Statement: b.Month, CashDate: b.Due})
	}
	return moves
}
