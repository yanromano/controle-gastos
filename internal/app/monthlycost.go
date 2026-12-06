package app

import (
	"math"
	"strings"

	"controle-gastos/internal/finance"
)

// MaxSpreadMonths bounds how many months a purchase can be spread over.
const MaxSpreadMonths = 120

// MonthlyCost estimates what month m costs (0 = the current one): fixed
// bills, parcels, the share of spread purchases and the day-to-day average
// of the ForecastWindow closed months before it (before today's month for a
// future one).
func (s *Service) MonthlyCost(m finance.Month) (finance.MonthCost, error) {
	cur := finance.MonthOf(s.Today())
	if m == 0 {
		m = cur
	}
	ref := min(m, cur)
	es, _, err := s.st.Entries(min(ref.Add(-ForecastWindow), m).Add(-cardLag), max(m, cur))
	if err != nil {
		return finance.MonthCost{}, err
	}
	recs, err := s.st.Recurrences()
	if err != nil {
		return finance.MonthCost{}, err
	}
	spreads, err := s.st.Spreads()
	if err != nil {
		return finance.MonthCost{}, err
	}
	return finance.ComputeMonthCost(m, ref, es, recs, spreads, ForecastWindow), nil
}

// Spreads lists the purchases spread over several months.
func (s *Service) Spreads() ([]finance.Spread, error) { return s.st.Spreads() }

// SpreadIn spreads a purchase over the months it covers. With TxID the
// purchase is that transaction (its value in reais; Description and Start
// default to its own and to its month). Without it, a purchase paid outside
// the app: Description and Amount (in Currency, "" = reais) are required;
// another currency is converted at FXRate, or at today's PTAX.
type SpreadIn struct {
	ID          int64
	TxID        int64
	Description string
	Amount      int64
	Currency    string
	FXRate      float64
	Months      int
	Start       finance.Month // 0 = the purchase's month, or the current one
}

// SaveSpread creates or changes a spread purchase. Spreading a transaction
// already spread changes that one.
func (s *Service) SaveSpread(in SpreadIn) (finance.Spread, error) {
	if in.Months < 2 || in.Months > MaxSpreadMonths {
		return finance.Spread{}, invalid("informe em quantos meses diluir (2 a %d)", MaxSpreadMonths)
	}
	spreads, err := s.st.Spreads()
	if err != nil {
		return finance.Spread{}, err
	}
	var old finance.Spread
	for _, sp := range spreads {
		if (in.ID != 0 && sp.ID == in.ID) || (in.ID == 0 && in.TxID != 0 && sp.TxID == in.TxID) {
			old = sp
		}
	}
	if in.ID != 0 && old.ID == 0 {
		return finance.Spread{}, invalid("compra diluída não encontrada")
	}
	sp := finance.Spread{ID: old.ID, Description: strings.TrimSpace(in.Description), Months: in.Months, Start: in.Start}
	if in.TxID == 0 && in.ID != 0 && in.Amount == 0 {
		in.TxID = old.TxID // changing only the months or the start
	}
	if in.TxID != 0 {
		e, err := s.st.Tx(in.TxID)
		if err != nil {
			return finance.Spread{}, notFound(err, "transação")
		}
		if e.Kind != finance.Expense {
			return finance.Spread{}, invalid("só um gasto pode ser diluído")
		}
		sp.TxID, sp.Amount, sp.Currency, sp.OrigAmount, sp.FXRate = e.ID, e.Amount, e.Currency, e.OrigAmount, e.FXRate
		if sp.Description == "" {
			sp.Description = e.Description
		}
		if sp.Start == 0 {
			sp.Start = finance.MonthOf(e.Date)
		}
	} else {
		if sp.Description == "" {
			return finance.Spread{}, invalid("informe a descrição da compra")
		}
		if in.Amount <= 0 {
			return finance.Spread{}, invalid("valor inválido")
		}
		if sp.Start == 0 {
			sp.Start = finance.MonthOf(s.Today())
		}
		sp.Amount = in.Amount
		if cur := strings.ToUpper(strings.TrimSpace(in.Currency)); cur != "" && cur != finance.BRLCode {
			if _, ok := finance.CurrencyOf(cur); !ok {
				return finance.Spread{}, invalid("moeda %q não suportada (use %s)", cur, currencyCodes())
			}
			rate := in.FXRate
			if rate <= 0 {
				q, err := s.Rate(cur, s.Today())
				if err != nil {
					return finance.Spread{}, err
				}
				rate = q.Rate
			}
			if rate > maxFXRate {
				return finance.Spread{}, invalid("cotação inválida")
			}
			sp.Currency, sp.OrigAmount, sp.FXRate = cur, in.Amount, rate
			sp.Amount = int64(math.Round(float64(in.Amount) * rate))
		}
	}
	if sp.ID, err = s.st.SaveSpread(sp); err != nil {
		return finance.Spread{}, err
	}
	return sp, nil
}

// DeleteSpread stops spreading a purchase (the transaction stays).
func (s *Service) DeleteSpread(id int64) error {
	spreads, err := s.st.Spreads()
	if err != nil {
		return err
	}
	for _, sp := range spreads {
		if sp.ID == id {
			return s.st.DeleteSpread(id)
		}
	}
	return invalid("compra diluída não encontrada")
}

// SetFixed marks an expense as fixed (a bill paid every month, even when
// it comes as parcels: a yearly plan in 12x) or not. A parcel marks every
// parcel of the same purchase. Fixed spending leaves the day-to-day budget
// and its average. Returns how many transactions changed.
func (s *Service) SetFixed(txID int64, fixed bool) (int, error) {
	e, err := s.st.Tx(txID)
	if err != nil {
		return 0, notFound(err, "transação")
	}
	if e.Kind != finance.Expense {
		return 0, invalid("só um gasto pode ser fixo")
	}
	ids := []int64{e.ID}
	if e.InstallmentOf > 1 {
		parcels, err := s.parcelSeries(e)
		if err != nil {
			return 0, err
		}
		ids = ids[:0]
		for _, p := range parcels {
			ids = append(ids, p.ID)
		}
	}
	return s.st.SetFixed(ids, fixed)
}

// parcelSeries is every parcel of the purchase e belongs to: its
// installment group, or, for parcels read from the bank (one transaction
// each), the same card, value, number of parcels and description on
// consecutive faturas.
func (s *Service) parcelSeries(e finance.Entry) ([]finance.Entry, error) {
	if e.InstallmentGroup != 0 {
		return s.st.GroupParcels(e.InstallmentGroup)
	}
	if e.CardID == 0 {
		return []finance.Entry{e}, nil
	}
	all, err := s.st.ParcelsOf(e.CardID, e.InstallmentOf)
	if err != nil {
		return nil, err
	}
	first := e.Statement.Add(-(e.InstallmentN - 1))
	base := strings.ToLower(finance.ParcelBase(e.Description))
	var out []finance.Entry
	for _, p := range all {
		if p.Amount == e.Amount && p.Statement.Add(-(p.InstallmentN-1)) == first && strings.ToLower(finance.ParcelBase(p.Description)) == base {
			out = append(out, p)
		}
	}
	return out, nil
}
