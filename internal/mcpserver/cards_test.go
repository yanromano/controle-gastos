package mcpserver

import (
	"strings"
	"testing"
	"time"

	"controle-gastos/internal/db"
	"controle-gastos/internal/finance"
)

type stmt struct {
	Statement struct {
		Month      string                `json:"month"`
		Due        string                `json:"due_date"`
		Count      int                   `json:"items_count"`
		Total      struct{ Cents int64 } `json:"total"`
		Undetailed struct{ Cents int64 } `json:"undetailed"`
		Bank       *struct {
			Total    struct{ Cents int64 } `json:"total"`
			Paid     struct{ Cents int64 } `json:"paid"`
			PaidOn   string                `json:"paid_on"`
			PaidFull bool                  `json:"paid_in_full"`
			Gap      struct{ Cents int64 } `json:"gap"`
		} `json:"bank"`
	} `json:"statement"`
	Items []struct {
		Description string `json:"description"`
		Installment string `json:"installment"`
		Card        string `json:"card"`
	} `json:"items"`
	Warning string `json:"warning"`
}

func TestCardTools(t *testing.T) {
	cs, svc := connect(t)
	call(t, cs, "save_card", map[string]any{"name": "Nubank", "closing_day": 3, "due_day": 10}, nil, false)
	call(t, cs, "save_card", map[string]any{"name": "nubank", "closing_day": 3, "due_day": 10}, nil, true)
	var cards struct {
		Cards []struct {
			Name string `json:"name"`
			Open struct {
				Month string `json:"month"`
			} `json:"open_statement"`
		} `json:"cards"`
	}
	call(t, cs, "list_cards", map[string]any{}, &cards, false)
	if len(cards.Cards) != 1 || cards.Cards[0].Open.Month != "2026-12" { // today 16/11, closes on the 3rd
		t.Fatalf("cards: %+v", cards)
	}

	// valor cheio
	var s stmt
	call(t, cs, "set_statement_total", map[string]any{"card": "Nubank", "month": "2026-11", "total": 1000}, &s, false)
	if s.Statement.Total.Cents != 100000 || s.Statement.Undetailed.Cents != 100000 || s.Statement.Due != "2026-11-10" {
		t.Fatalf("total: %+v", s)
	}
	// item a item na mesma fatura: o não detalhado diminui
	call(t, cs, "import_statement", map[string]any{"card": "Nubank", "month": "2026-11", "items": []map[string]any{
		{"date": "2026-10-28", "description": "Padaria", "amount": 12.5, "category": "Alimentação", "create_category": true},
		{"date": "2026-10-30", "description": "Magazine", "amount": 99.9, "category": "Casa", "create_category": true, "installment_n": 3, "installments": 10},
	}}, nil, false)
	call(t, cs, "get_statement", map[string]any{"card": "Nubank", "month": "2026-11"}, &s, false)
	if s.Statement.Count != 2 || s.Statement.Undetailed.Cents != 100000-1250-9990 || s.Statement.Total.Cents != 100000 {
		t.Fatalf("after import: %+v", s)
	}
	if s.Statement.Bank != nil {
		t.Fatalf("no bank record yet: %+v", s.Statement.Bank)
	}
	// a fatura como o banco emitiu (Open Finance): total, pagamento e o que
	// os lançamentos não detalham
	nov, _ := finance.ParseMonth("2026-11")
	if err := svc.Store().SaveBankBills([]db.BankBill{{CardID: 1, Month: nov, BillID: "b1", Total: 150000,
		Due: time.Date(2026, 11, 12, 0, 0, 0, 0, time.UTC), Paid: 150000, PaidOn: time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC)}}); err != nil {
		t.Fatal(err)
	}
	call(t, cs, "get_statement", map[string]any{"card": "Nubank", "month": "2026-11"}, &s, false)
	if b := s.Statement.Bank; b == nil || b.Total.Cents != 150000 || !b.PaidFull || b.PaidOn != "2026-11-11" || b.Gap.Cents != 150000-1250-9990 ||
		s.Statement.Due != "2026-11-12" || s.Statement.Total.Cents != 100000 {
		t.Fatalf("bank: %+v %+v", s.Statement, s.Statement.Bank)
	}
	// a parcela 4/10 já está na fatura seguinte
	call(t, cs, "get_statement", map[string]any{"card": "Nubank", "month": "2026-12"}, &s, false)
	if len(s.Items) != 1 || s.Items[0].Installment != "4/10" {
		t.Fatalf("next statement: %+v", s.Items)
	}

	// compra parcelada nova pelo add_transactions: total dividido
	var added struct {
		IDs []int64 `json:"ids"`
	}
	call(t, cs, "add_transactions", map[string]any{"items": []map[string]any{
		{"kind": "expense", "date": "2026-11-16", "amount": 300, "category": "Casa", "card": "Nubank", "installments": 3},
	}}, &added, false)
	if len(added.IDs) != 3 {
		t.Fatalf("parcels: %v", added.IDs)
	}
	var list struct {
		Transactions []struct {
			Card, Statement, Installment, Group string
			CashDate                            string `json:"cash_date"`
		} `json:"transactions"`
	}
	call(t, cs, "list_transactions", map[string]any{"from": "2026-12", "kind": "expense", "text": "casa"}, &list, false) // counts when the fatura is due
	found := false
	for _, tx := range list.Transactions {
		if tx.Installment == "1/3" {
			found = tx.Statement == "2026-12" && tx.CashDate == "2026-12-10" && tx.Group == "cartao" && tx.Card == "Nubank"
		}
	}
	if !found {
		t.Fatalf("parcel 1/3: %+v", list.Transactions)
	}
	call(t, cs, "add_transactions", map[string]any{"items": []map[string]any{
		{"kind": "expense", "date": "2026-11-16", "amount": 1, "category": "Casa", "card": "Inexistente"},
	}}, nil, true)
	call(t, cs, "delete_card", map[string]any{"id": 1}, nil, true) // has purchases
}

// check_statement tells new purchases from the ones already in the app and
// suggests categories; set_cards_module turns the card tools off.
func TestCheckStatementAndModule(t *testing.T) {
	cs, _ := connect(t)
	var saved struct {
		ID int64 `json:"id"`
	}
	call(t, cs, "save_card", map[string]any{"name": "Nubank", "closing_day": 3, "due_day": 10}, &saved, false)
	call(t, cs, "import_statement", map[string]any{"card": "Nubank", "month": "2026-11", "items": []map[string]any{
		{"date": "2026-10-28", "description": "Padaria Pão Quente", "amount": 12.5, "category": "Alimentação", "create_category": true},
		{"date": "2026-10-30", "description": "Magazine", "amount": 99.9, "category": "Casa", "create_category": true, "installment_n": 3, "installments": 10},
	}}, nil, false)
	var out struct {
		Lines []struct {
			Status            string `json:"status"`
			SuggestedCategory string `json:"suggested_category"`
		} `json:"lines"`
		NewCount int `json:"new_count"`
	}
	call(t, cs, "check_statement", map[string]any{"card": "Nubank", "month": "2026-12", "lines": []map[string]any{
		{"date": "2026-10-30", "description": "Magazine", "amount": 99.9, "installment_n": 4, "installments": 10},
		{"date": "2026-11-20", "description": "PADARIA PAO QUENTE", "amount": 15},
	}}, &out, false)
	if len(out.Lines) != 2 || out.Lines[0].Status != "duplicado" || out.Lines[1].Status != "novo" ||
		out.Lines[1].SuggestedCategory != "Alimentação" || out.NewCount != 1 {
		t.Fatalf("check: %+v", out)
	}

	// limite: as parcelas 4/10 a 10/10 (dez a jun) ainda não foram pagas; a fatura de nov venceu dia 10
	id := saved.ID
	call(t, cs, "save_card", map[string]any{"id": id, "name": "Nubank", "closing_day": 3, "due_day": 10, "limit": 31000}, nil, false)
	call(t, cs, "save_card", map[string]any{"id": id, "name": "Nubank", "closing_day": 3, "due_day": 10}, nil, false) // omitido mantém
	call(t, cs, "save_card", map[string]any{"id": id, "name": "Nubank", "closing_day": 3, "due_day": 10, "limit": -1}, nil, true)
	var lim struct {
		CardsOn bool `json:"cards_module"`
		Cards   []struct {
			Limit     moneyOut `json:"limit"`
			Used      moneyOut `json:"used"`
			Available moneyOut `json:"available"`
		} `json:"cards"`
	}
	call(t, cs, "get_limits", map[string]any{}, &lim, false)
	if !lim.CardsOn {
		t.Fatal("module should start on")
	}
	if len(lim.Cards) != 1 || lim.Cards[0].Limit.Cents != 3100000 || lim.Cards[0].Used.Cents != 7*9990 ||
		lim.Cards[0].Available.Cents != 3100000-7*9990 {
		t.Fatalf("limits: %+v", lim)
	}
	call(t, cs, "set_cards_module", map[string]any{"enabled": false}, nil, false)
	if text := call(t, cs, "list_cards", map[string]any{}, nil, false); !strings.Contains(text, `"cards":[]`) {
		t.Errorf("list_cards with module off: %s", text)
	}
	if text := call(t, cs, "get_statement", map[string]any{"card": "Nubank"}, nil, true); !strings.Contains(text, "desativado") {
		t.Errorf("get_statement with module off: %s", text)
	}
	call(t, cs, "set_cards_module", map[string]any{"enabled": true}, nil, false)
	call(t, cs, "get_statement", map[string]any{"card": "Nubank"}, nil, false)
}

func TestCategoryMemoryTools(t *testing.T) {
	cs, _ := connect(t)
	call(t, cs, "save_card", map[string]any{"name": "Nubank", "closing_day": 3, "due_day": 10}, nil, false)
	var imp struct {
		IDs []int64 `json:"ids"`
	}
	call(t, cs, "import_statement", map[string]any{"card": "Nubank", "month": "2026-11", "items": []map[string]any{
		{"date": "2026-10-10", "description": "Vmt*Shelf", "amount": 10, "category": "Outros", "create_category": true},
	}}, &imp, false)
	var rc struct {
		Remembered bool `json:"remembered"`
	}
	call(t, cs, "recategorize", map[string]any{"id": imp.IDs[0], "category": "Alimentação", "create_category": true}, &rc, false)
	var rules struct {
		Rules []struct{ Merchant, Category string } `json:"rules"`
	}
	call(t, cs, "list_category_rules", map[string]any{}, &rules, false)
	if !rc.Remembered || len(rules.Rules) != 1 || rules.Rules[0].Category != "Alimentação" {
		t.Fatalf("rules: %+v %+v", rc, rules)
	}
	call(t, cs, "forget_category", map[string]any{"merchant": "Vmt*Shelf"}, nil, false)
	call(t, cs, "forget_category", map[string]any{"merchant": "Vmt*Shelf"}, nil, true)
}

func TestCashAccountTools(t *testing.T) {
	cs, _ := connect(t)
	call(t, cs, "save_cash_account", map[string]any{"name": "Nubank", "cdi_pct": 100}, nil, false)
	call(t, cs, "save_cash_account", map[string]any{"name": "CDB", "cdi_pct": 120}, nil, false)
	if text := call(t, cs, "set_cash", map[string]any{"accounts": []map[string]any{{"account": "nubank", "amount": 1000}, {"account": "CDB", "amount": 4000}}}, nil, false); !strings.Contains(text, "5.000,00") {
		t.Fatalf("set_cash: %s", text)
	}
	var out struct {
		Accounts []struct {
			Name    string
			Balance struct{ Cents int64 } `json:"balance"`
		} `json:"accounts"`
		Pct float64 `json:"cash_pct_of_cdi"`
	}
	call(t, cs, "list_cash_accounts", map[string]any{}, &out, false)
	if len(out.Accounts) != 2 || out.Pct != 116 {
		t.Fatalf("accounts: %+v", out)
	}
	call(t, cs, "set_cash", map[string]any{"accounts": []map[string]any{{"account": "Inexistente", "amount": 1}}}, nil, true)
}

// A fatura total from another bank sent through MCP stays off the only card.
func TestOtherBankBillViaMCP(t *testing.T) {
	cs, _ := connect(t)
	call(t, cs, "save_card", map[string]any{"name": "Nubank", "closing_day": 3, "due_day": 10}, nil, false)
	call(t, cs, "add_transactions", map[string]any{"items": []map[string]any{
		{"kind": "expense", "date": "2026-11-24", "amount": 1207.71, "category": "Fatura cartão", "create_category": true,
			"description": "Fatura Bradesco - Adiantamento", "payment_method": "credito"},
	}}, nil, false)
	text := call(t, cs, "list_transactions", map[string]any{"from": "2026-11", "text": "bradesco"}, nil, false)
	if strings.Contains(text, `"card"`) || !strings.Contains(text, `"date":"2026-11-24"`) {
		t.Fatalf("bradesco bill: %s", text)
	}
}
