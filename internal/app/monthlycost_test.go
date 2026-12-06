package app

import (
	"fmt"
	"testing"

	"controle-gastos/internal/db"
	"controle-gastos/internal/finance"
)

func TestFixedParcelsAndSpreadPurchases(t *testing.T) {
	s := newSvc(t)         // today: 2026-11-16
	cardID := nubank(t, s) // closes on the 3rd, due on the 10th
	card, err := s.st.Card(cardID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddTx(TxIn{Kind: finance.Expense, Date: d("2026-11-01"), Amount: 1000, Category: CategoryRef{Name: "Lazer", Create: true}}); err != nil {
		t.Fatal(err)
	}
	cats, _ := s.st.Categories(finance.Expense)
	var lazer int64
	for _, c := range cats {
		if c.Name == "Lazer" {
			lazer = c.ID
		}
	}
	// parcels read from the bank: one transaction each, no installment group
	var rows []db.TxInput
	parcel := func(desc string, n int, date string, amount int64) {
		rows = append(rows, db.TxInput{Kind: finance.Expense, Date: d(date), Amount: amount, CategoryID: lazer, Payment: finance.Credit,
			Description: fmt.Sprintf("%s %d/12", desc, n), InstallmentN: n, InstallmentOf: 12}.Charge(card, true))
	}
	for n := 1; n <= 12; n++ {
		parcel("Clube Exemplo", n, finance.MonthOf(d("2026-06-11")).Add(n-1).Day(11).Format("2006-01-02"), 15000)
		parcel("Outra Loja", n, finance.MonthOf(d("2026-06-11")).Add(n-1).Day(11).Format("2006-01-02"), 15000)
	}
	parcel("Clube Exemplo", 12, "2026-05-11", 15000) // the last parcel of the plan before
	ids, err := s.st.InsertTxs(rows)
	if err != nil {
		t.Fatal(err)
	}
	sixth := ids[10] // Clube Exemplo 6/12, bought on 11 Nov
	if n, err := s.SetFixed(sixth, true); err != nil || n != 12 {
		t.Fatalf("mark the plan fixed: %d %v", n, err)
	}
	for i, id := range ids {
		e, _ := s.st.Tx(id)
		if want := i%2 == 0 && i < 24; e.Fixed != want {
			t.Fatalf("%s fixed=%v", e.Description, e.Fixed)
		}
	}
	// parcels entered in the app share a group
	if _, err := s.AddTx(TxIn{Kind: finance.Expense, Date: d("2026-11-12"), Amount: 30000, Category: CategoryRef{Name: "Lazer"},
		Payment: finance.Credit, CardID: cardID, Installments: 3}); err != nil {
		t.Fatal(err)
	}
	es, _, _ := s.st.Entries(finance.MonthOf(d("2026-11-12")), finance.MonthOf(d("2026-11-12")))
	var grouped int64
	for _, e := range es {
		if e.InstallmentGroup != 0 {
			grouped = e.ID
		}
	}
	if n, err := s.SetFixed(grouped, true); err != nil || n != 3 {
		t.Fatalf("group: %d %v", n, err)
	}
	if n, err := s.SetFixed(grouped, false); err != nil || n != 3 {
		t.Fatalf("group back: %d %v", n, err)
	}
	inc, _ := s.AddTx(TxIn{Kind: finance.Income, Date: d("2026-11-05"), Amount: 1000, Category: CategoryRef{Name: "Salário", Create: true}})
	if _, err := s.SetFixed(inc, true); err == nil {
		t.Fatal("income marked fixed")
	}

	// a year paid at once, spread over 12 months (then changed to 24)
	band, _ := s.AddTx(TxIn{Kind: finance.Expense, Date: d("2026-11-10"), Amount: 120000, Description: "Pulseira", Category: CategoryRef{Name: "Lazer"}})
	sp, err := s.SaveSpread(SpreadIn{TxID: band, Months: 12})
	if err != nil || sp.Start != finance.MonthOf(d("2026-11-10")) || sp.Amount != 120000 || sp.Description != "Pulseira" {
		t.Fatalf("spread: %+v %v", sp, err)
	}
	again, err := s.SaveSpread(SpreadIn{TxID: band, Months: 24})
	if err != nil || again.ID != sp.ID || again.Months != 24 {
		t.Fatalf("spread again: %+v %v", again, err)
	}
	// paid outside the app, in dollars
	course, err := s.SaveSpread(SpreadIn{Description: "Curso", Amount: 70000, Currency: "usd", FXRate: 5.5, Months: 24, Start: finance.MonthOf(d("2026-12-01"))})
	if err != nil || course.Amount != 385000 || course.Currency != "USD" || course.OrigAmount != 70000 {
		t.Fatalf("course: %+v %v", course, err)
	}
	for _, bad := range []SpreadIn{{TxID: band, Months: 1}, {Amount: 100, Months: 12}, {Description: "X", Months: 12},
		{Description: "X", Amount: 100, Currency: "XYZ", FXRate: 2, Months: 12}, {ID: 999999, Months: 12}, {TxID: inc, Months: 12}} {
		if _, err := s.SaveSpread(bad); !IsValidation(err) {
			t.Fatalf("%+v: %v", bad, err)
		}
	}

	c, err := s.MonthlyCost(finance.MonthOf(d("2026-12-01")))
	if err != nil {
		t.Fatal(err)
	}
	// Pulseira 1200/24 = 50; Curso 3850/24 = 160,41, the first month 160,57
	if c.SpreadTot != 5000+16057 || len(c.Spreads) != 2 {
		t.Fatalf("spreads %d %+v", c.SpreadTot, c.Spreads)
	}
	// December's fatura: Clube 6/12 (fixed, bought 11 Nov) and Outra Loja 6/12 (not)
	var fixedParcel bool
	for _, l := range c.Fixed {
		fixedParcel = fixedParcel || (l.Kind == finance.CostParcel && l.Name == "Clube Exemplo" && l.N == 6 && l.Until == finance.MonthOf(d("2027-06-01")))
	}
	if !fixedParcel {
		t.Fatalf("fixed %+v", c.Fixed)
	}
	var loja bool
	for _, l := range c.Parcels {
		loja = loja || (l.Name == "Outra Loja" && l.N == 6)
	}
	if !loja {
		t.Fatalf("parcels %+v", c.Parcels)
	}

	if err := s.DeleteSpread(sp.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteSpread(sp.ID); !IsValidation(err) {
		t.Fatalf("delete twice: %v", err)
	}
	if left, _ := s.Spreads(); len(left) != 1 || left[0].ID != course.ID {
		t.Fatalf("left %+v", left)
	}
	// the purchase stays
	if _, err := s.st.Tx(band); err != nil {
		t.Fatal(err)
	}
}
