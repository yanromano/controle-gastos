package finance

import "testing"

func TestMonthCostEstimate(t *testing.T) {
	recs := []Recurrence{
		{ID: 1, Kind: Expense, Description: "Streaming", Category: "Assinaturas", Amount: 10000, Interval: 1, Start: m("2026-01"), EndMode: EndNever, Active: true},
		{ID: 2, Kind: Expense, Description: "Seguro", Amount: 120000, Interval: 12, Start: m("2026-03"), EndMode: EndNever, Active: true},
		{ID: 3, Kind: Expense, Description: "Acabou", Amount: 5000, Interval: 1, Start: m("2026-01"), EndMode: EndUntil, End: m("2026-10"), Active: true},
		{ID: 4, Kind: Expense, Description: "Sugestão", Amount: 5000, Interval: 1, Start: m("2026-01"), Active: true, Pending: true},
		{ID: 5, Kind: Income, Description: "Salário", Amount: 600000, Interval: 1, Start: m("2026-01"), Active: true},
		{ID: 6, Kind: Expense, Description: "Depois", Amount: 5000, Interval: 1, Start: m("2027-01"), Active: true},
	}
	es := []Entry{
		{ID: 10, Kind: Expense, Date: d("2026-12-11"), Amount: 15000, Description: "Clube 6/12", InstallmentN: 6, InstallmentOf: 12, Fixed: true},
		{ID: 11, Kind: Expense, Date: d("2026-12-03"), Amount: 50000, Description: "Loja 3/10", InstallmentN: 3, InstallmentOf: 10},
		{ID: 12, Kind: Expense, Date: d("2026-12-16"), Amount: 70000, Description: "Banco", DebtID: 1},
		{ID: 13, Kind: Expense, Date: d("2026-12-10"), Amount: 10000, Description: "Streaming", RecurrenceID: 1, Projected: true},
		{ID: 14, Kind: Expense, Date: d("2026-11-27"), Amount: 120000, Description: "Relógio"},   // a year paid at once
		{ID: 15, Kind: Expense, Date: d("2026-11-05"), Amount: 10000, Description: "streaming "}, // charged before the recurrence existed
		{ID: 16, Kind: Expense, Date: d("2026-11-08"), Amount: 30000, Description: "Tênis 1/3", InstallmentN: 1, InstallmentOf: 3},
		{ID: 17, Kind: Expense, Date: d("2026-11-09"), Amount: 99000, Category: TransferCategory},
	}
	for _, mo := range []string{"2026-06", "2026-07", "2026-08", "2026-09", "2026-10", "2026-11"} {
		es = append(es, Entry{Kind: Expense, Date: m(mo).Day(10), Amount: 100000, Description: "Mercado"})
	}
	spreads := []Spread{
		{ID: 1, Description: "Relógio", Amount: 120000, Months: 12, Start: m("2026-11"), TxID: 14},
		{ID: 2, Description: "Curso", Amount: 480010, Months: 24, Start: m("2026-12"), Currency: "USD", OrigAmount: 85000},
		{ID: 3, Description: "Antigo", Amount: 60000, Months: 6, Start: m("2026-01")},
	}
	c := ComputeMonthCost(m("2026-12"), m("2026-12"), es, recs, spreads, 6)
	// fixed: Streaming 100 + Seguro 1200/12 + Clube (fixed parcel) 150 + loan 700
	if c.FixedTotal != 10000+10000+15000+70000 || len(c.Fixed) != 4 {
		t.Fatalf("fixed %d %+v", c.FixedTotal, c.Fixed)
	}
	for _, l := range c.Fixed {
		if l.Kind == CostParcel && (l.Name != "Clube" || l.Until != m("2027-06")) {
			t.Fatalf("fixed parcel %+v", l)
		}
	}
	if c.ParcTotal != 50000 || len(c.Parcels) != 1 || c.Parcels[0].Until != m("2027-07") || c.Parcels[0].Name != "Loja" {
		t.Fatalf("parcels %+v", c.Parcels)
	}
	// Relógio 1200/12; Curso 4800,10/24 = 200 a month, the first one 200,10
	if c.SpreadTot != 10000+20010 || len(c.Spreads) != 2 {
		t.Fatalf("spread %d %+v", c.SpreadTot, c.Spreads)
	}
	// the day to day leaves out the spread purchase, the parcel, the bill
	// charged before its recurrence and the move between own accounts
	if !c.DailyOK || c.Daily.Average != 100000 || len(c.Daily.Months) != 6 {
		t.Fatalf("daily %+v %v", c.Daily, c.DailyOK)
	}
	if c.Income != 600000 || c.Total != 105000+50000+30010+100000 || c.Left() != 600000-c.Total {
		t.Fatalf("income %d total %d left %d", c.Income, c.Total, c.Left())
	}
	sp := spreads[1]
	if sp.Share(m("2026-11")) != 0 || sp.Share(m("2027-01")) != 20000 || sp.Share(m("2028-11")) != 20000 || sp.Share(m("2028-12")) != 0 || sp.Last() != m("2028-11") {
		t.Fatalf("share")
	}
	if ParcelBase("Pag*Loja Exemplo 6/12") != "Pag*Loja Exemplo" || ParcelBase("Escola Exemplo* Fulana 12/12") != "Escola Exemplo* Fulana" || ParcelBase("Mensalidade") != "Mensalidade" {
		t.Fatalf("parcel base")
	}
}

// Recurrences made from the history start after the last charge: the month
// before still counts what was charged under their name, and a bank's text
// for the same bill never enters the day to day.
func TestMonthCostBeforeTheRecurrence(t *testing.T) {
	recs := []Recurrence{
		{ID: 1, Kind: Expense, Description: "Assinatura Exemplo", Amount: 100000, Interval: 1, Start: m("2027-01"), Active: true},
		{ID: 2, Kind: Income, Description: "TRANSF SALDO C/SAL P/CC", Amount: 500000, Interval: 1, Start: m("2027-01"), Active: true},
		{ID: 3, Kind: Expense, Description: "Fulano de Tal", Amount: 150000, Interval: 1, Start: m("2026-12"), Active: true},
	}
	es := []Entry{
		{ID: 1, Kind: Expense, Date: d("2026-12-04"), Amount: 99000, Description: "Assinatura Exemplo"},
		{ID: 2, Kind: Income, Date: d("2026-12-04"), Amount: 500000, Description: "TRANSF SALDO C/SAL P/CC - BCO 1 - DOCTO: 9"},
		{ID: 3, Kind: Income, Date: d("2026-12-20"), Amount: 7000, Description: "Reembolso"},
	}
	for _, mo := range []string{"2026-09", "2026-10", "2026-11"} {
		es = append(es, Entry{Kind: Expense, Date: m(mo).Day(9), Amount: 150000, Description: "Transferência enviada pelo Pix|FULANO DE TAL"},
			Entry{Kind: Expense, Date: m(mo).Day(10), Amount: 200000, Description: "Mercado"})
	}
	c := ComputeMonthCost(m("2026-12"), m("2026-12"), es, recs, nil, 6)
	if c.Income != 500000 {
		t.Fatalf("income before the salary recurrence starts: %d", c.Income)
	}
	if c.FixedTotal != 99000+150000 || len(c.Fixed) != 2 {
		t.Fatalf("fixed %+v", c.Fixed)
	}
	if !c.DailyOK || c.Daily.Average != 200000 {
		t.Fatalf("the Pix to the bill counted in the day to day: %+v", c.Daily)
	}
	if c2 := ComputeMonthCost(m("2027-01"), m("2026-12"), es, recs, nil, 6); c2.Income != 500000 || c2.FixedTotal != 100000+150000 {
		t.Fatalf("january: income %d fixed %d", c2.Income, c2.FixedTotal)
	}
}
