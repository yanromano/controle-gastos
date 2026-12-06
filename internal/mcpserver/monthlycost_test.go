package mcpserver

import "testing"

func TestMonthlyCostTools(t *testing.T) {
	cs, _ := connect(t) // today: 2026-11-16
	var added addTxOut
	call(t, cs, "add_transactions", map[string]any{"items": []any{
		map[string]any{"kind": "expense", "date": "2026-11-10", "amount": 1200, "category": "Saúde", "create_category": true, "description": "Pulseira anual"},
		map[string]any{"kind": "expense", "date": "2026-11-12", "amount": 600, "category": "Lazer", "create_category": true, "description": "Clube", "installments": 3},
	}}, &added, false)
	if len(added.IDs) < 2 {
		t.Fatalf("added %+v", added)
	}
	var sp spreadOut
	call(t, cs, "spread_purchase", map[string]any{"transaction_id": added.IDs[0], "months": 12}, &sp, false)
	if sp.Monthly.Cents != 10000 || sp.Start != "2026-11" || sp.Last != "2027-10" {
		t.Fatalf("spread %+v", sp)
	}
	var course spreadOut
	call(t, cs, "spread_purchase", map[string]any{"description": "Curso online", "amount": 700, "currency": "USD", "fx_rate": 5.5, "months": 24, "start": "2026-12"}, &course, false)
	if course.Total.Cents != 385000 {
		t.Fatalf("course %+v", course)
	}
	call(t, cs, "spread_purchase", map[string]any{"description": "X", "amount": 10, "months": 1}, nil, true)

	var fx setFixedOut
	call(t, cs, "set_fixed_expense", map[string]any{"id": added.IDs[len(added.IDs)-1], "fixed": true}, &fx, false)
	if fx.Changed != 3 {
		t.Fatalf("fixed %+v", fx)
	}

	var c monthlyCostOut
	call(t, cs, "get_monthly_cost", map[string]any{"month": "2026-12"}, &c, false)
	if c.Month != "2026-12" || c.Spread.Cents != 10000+16057 || len(c.SpreadItems) != 2 {
		t.Fatalf("spread items %+v", c)
	}
	var band, usd bool
	for _, l := range c.SpreadItems {
		band = band || (l.Kind == "diluida" && l.Transaction == added.IDs[0] && l.Months == 12 && l.Until == "2027-10")
		usd = usd || (l.Currency == "USD" && l.OrigAmount == 700 && l.Transaction == 0)
	}
	if !band || !usd {
		t.Fatalf("spread items %+v", c.SpreadItems)
	}
	var parcel bool
	for _, l := range c.FixedItems {
		parcel = parcel || (l.Kind == "parcela" && l.Name == "Clube" && l.Parcel != "")
	}
	if !parcel || c.Fixed.Cents == 0 || c.Total.Cents != c.Fixed.Cents+c.Parcels.Cents+c.Spread.Cents {
		t.Fatalf("fixed items %+v total %+v", c.FixedItems, c.Total)
	}

	call(t, cs, "delete_spread_purchase", map[string]any{"id": course.ID}, nil, false)
	call(t, cs, "delete_spread_purchase", map[string]any{"id": course.ID}, nil, true)
	call(t, cs, "get_monthly_cost", map[string]any{"month": "2026-12"}, &c, false)
	if len(c.SpreadItems) != 1 {
		t.Fatalf("after delete %+v", c.SpreadItems)
	}
}
