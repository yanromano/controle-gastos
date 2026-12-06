package finance

import (
	"regexp"
	"strings"
)

// Spread is a purchase that covers several months (a yearly subscription
// paid at once, a course for two years): the monthly cost spreads it over
// the months it covers.
type Spread struct {
	ID          int64
	Description string
	Amount      int64 // reais (cents); converted when paid in another currency
	Currency    string
	OrigAmount  int64 // in Currency (cents)
	FXRate      float64
	Months      int
	Start       Month
	TxID        int64 // the purchase in the app; 0 = paid outside it
}

// Last is the last month the purchase covers.
func (sp Spread) Last() Month { return sp.Start.Add(sp.Months - 1) }

// Covers reports whether month m is among the months covered.
func (sp Spread) Covers(m Month) bool { return m >= sp.Start && m <= sp.Last() }

// Share is the part of the purchase month m carries (the first month takes
// the rounding); 0 outside the months covered.
func (sp Spread) Share(m Month) int64 {
	if !sp.Covers(m) || sp.Months < 1 {
		return 0
	}
	each := sp.Amount / int64(sp.Months)
	if m == sp.Start {
		return sp.Amount - each*int64(sp.Months-1)
	}
	return each
}

// Monthly is what each month after the first carries.
func (sp Spread) Monthly() int64 {
	if sp.Months < 1 {
		return sp.Amount
	}
	return sp.Amount / int64(sp.Months)
}

// Foreign reports whether the purchase was in another currency.
func (sp Spread) Foreign() bool { return sp.Currency != "" && sp.Currency != "BRL" }

// Cost line kinds.
const (
	CostRecurrence = "recorrente"
	CostParcel     = "parcela"
	CostDebt       = "divida"
	CostSpread     = "diluida"
)

// CostLine is one item of the monthly cost.
type CostLine struct {
	Kind     string // CostRecurrence, CostParcel, CostDebt or CostSpread
	ID       int64  // recurrence, transaction or spread id
	Name     string
	Category string
	Amount   int64 // what it costs in the month
	N, Of    int   // parcel N of Of
	Until    Month // last month it costs; 0 = no end
	Spread   Spread
}

// MonthCost estimates what a month of the person's life costs: fixed bills
// (recurrences, parcels marked fixed and loan payments), the other parcels
// that fall in it, the share of purchases spread over the months they cover,
// and the day-to-day average of the months before.
type MonthCost struct {
	Month      Month
	Fixed      []CostLine
	Parcels    []CostLine
	Spreads    []CostLine
	FixedTotal int64
	ParcTotal  int64
	SpreadTot  int64
	Daily      ForecastBase // day-to-day average (Daily.Average)
	DailyOK    bool         // enough months for the average
	Income     int64        // recurring income in the month (monthly equivalent)
	Total      int64
}

// Left is what the recurring income leaves after the monthly cost.
func (c MonthCost) Left() int64 { return c.Income - c.Total }

// parcelSuffix is the " 6/12" a bank appends to a parcel's description.
var parcelSuffix = regexp.MustCompile(`\s*\d{1,2}\s*/\s*\d{1,2}\s*$`)

// ParcelBase is a parcel's description without its "n/N".
func ParcelBase(desc string) string {
	return strings.TrimSpace(parcelSuffix.ReplaceAllString(desc, ""))
}

// BillName is how a recurrence's name and a bank's text are compared: the
// other side of a transfer ("Transferência enviada pelo Pix|Fulano" →
// "fulano"), lower case, trimmed.
func BillName(desc string) string {
	if _, after, ok := strings.Cut(desc, "|"); ok && strings.TrimSpace(after) != "" {
		desc = after
	}
	return strings.ToLower(strings.Join(strings.Fields(desc), " "))
}

// IsBill reports whether an entry's text is the bill named name (a
// recurrence's description): the same, or followed by the bank's details
// ("TRANSF SALDO C/SAL P/CC - DOCTO: 123").
func IsBill(desc, name string) bool {
	d, n := BillName(desc), BillName(name)
	return n != "" && (d == n || strings.HasPrefix(d, n+" - "))
}

// ComputeMonthCost builds the monthly cost of month m. entries are the real
// transactions (projected ones are ignored, recurrences come from recs);
// the day-to-day average samples the window closed months before ref.
func ComputeMonthCost(m, ref Month, entries []Entry, recs []Recurrence, spreads []Spread, window int) MonthCost {
	c := MonthCost{Month: m}
	spreadTx := map[int64]bool{}
	for _, sp := range spreads {
		if sp.TxID != 0 {
			spreadTx[sp.TxID] = true
		}
		if v := sp.Share(m); v > 0 {
			c.Spreads = append(c.Spreads, CostLine{Kind: CostSpread, ID: sp.ID, Name: sp.Description, Amount: v, Until: sp.Last(), Spread: sp})
			c.SpreadTot += v
		}
	}
	var bills []string // active expense recurrences, by name
	for _, r := range recs {
		if !r.Active || r.Pending {
			continue
		}
		last, ends := r.LastMonth()
		if r.Kind == Expense {
			bills = append(bills, r.Description)
		}
		if r.Start > m || (ends && last < m) {
			// not in the month (it starts later: made from the history
			// after this month's charge): what was charged under its name
			var paid int64
			for _, e := range entries {
				if e.Kind == r.Kind && !e.Projected && e.RecurrenceID == 0 && e.DebtID == 0 && e.InstallmentOf <= 1 &&
					!e.Transfer() && e.Month() == m && IsBill(e.Description, r.Description) {
					paid += e.Amount
				}
			}
			switch {
			case paid == 0:
			case r.Kind == Income:
				c.Income += paid
			default:
				c.Fixed = append(c.Fixed, CostLine{Kind: CostRecurrence, ID: r.ID, Name: r.Description, Category: r.Category, Amount: paid})
				c.FixedTotal += paid
			}
			continue
		}
		if r.Kind == Income {
			c.Income += r.MonthlyEquivalent()
			continue
		}
		l := CostLine{Kind: CostRecurrence, ID: r.ID, Name: r.Description, Category: r.Category, Amount: r.MonthlyEquivalent()}
		if ends {
			l.Until = last
		}
		c.Fixed = append(c.Fixed, l)
		c.FixedTotal += l.Amount
	}
	for _, e := range entries {
		if e.Kind != Expense || e.Projected || e.Forecast || e.Transfer() || e.Month() != m || spreadTx[e.ID] {
			continue
		}
		switch {
		case e.DebtID != 0 && e.RecurrenceID == 0:
			c.Fixed = append(c.Fixed, CostLine{Kind: CostDebt, ID: e.ID, Name: e.Description, Category: e.Category, Amount: e.Amount})
			c.FixedTotal += e.Amount
		case e.InstallmentOf > 1 && e.RecurrenceID == 0:
			l := CostLine{Kind: CostParcel, ID: e.ID, Name: ParcelBase(e.Description), Category: e.Category, Amount: e.Amount,
				N: e.InstallmentN, Of: e.InstallmentOf, Until: m.Add(e.InstallmentOf - e.InstallmentN)}
			if e.Fixed {
				c.Fixed = append(c.Fixed, l)
				c.FixedTotal += l.Amount
			} else {
				c.Parcels = append(c.Parcels, l)
				c.ParcTotal += l.Amount
			}
		}
	}
	// day to day: what is left of the variable spending once the parcels,
	// the spread purchases and the bills already counted as recurrences
	// (charges imported before the recurrence existed) are taken out
	isBill := func(e Entry) bool {
		for _, b := range bills {
			if IsBill(e.Description, b) {
				return true
			}
		}
		return false
	}
	c.Daily, c.DailyOK = BaselinesOf(entries, ref, window, func(e Entry) bool {
		return e.Variable() && !e.Projected && e.InstallmentOf <= 1 && !spreadTx[e.ID] && !isBill(e)
	})
	c.Total = c.FixedTotal + c.ParcTotal + c.SpreadTot
	if c.DailyOK {
		c.Total += c.Daily.Average
	}
	return c
}
