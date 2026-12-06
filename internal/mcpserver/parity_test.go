package mcpserver

import (
	"context"
	"testing"
	"time"

	"controle-gastos/internal/app"
)

// The web operations of the recent features (net worth, Binance, cash
// accounts, Open Finance, categories, budget) each have an MCP tool with the
// annotation that matches what it does.
func TestParityToolAnnotations(t *testing.T) {
	cs, _ := connect(t)
	tl, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	kind := map[string]string{}
	for _, tool := range tl.Tools {
		a := tool.Annotations
		switch {
		case a == nil:
			kind[tool.Name] = "?"
		case a.ReadOnlyHint:
			kind[tool.Name] = "readOnly"
		case a.DestructiveHint != nil && *a.DestructiveHint:
			kind[tool.Name] = "destructive"
		case a.IdempotentHint:
			kind[tool.Name] = "idempotent"
		default:
			kind[tool.Name] = "write"
		}
	}
	want := map[string]string{
		"get_investments": "readOnly", "save_asset": "idempotent", "delete_asset": "destructive", "set_investments_module": "idempotent",
		"get_crypto_balances": "readOnly", "refresh_binance": "idempotent", "set_crypto_adjustment": "idempotent",
		"list_cash_accounts": "readOnly", "save_cash_account": "idempotent", "delete_cash_account": "destructive",
		"link_cash_account_open_finance": "idempotent", "set_cash": "write",
		"list_open_finance": "readOnly", "preview_open_finance": "readOnly", "sync_open_finance": "idempotent",
		"import_open_finance": "write", "set_open_finance_bank": "idempotent", "set_open_finance_household": "idempotent",
		"list_categories": "readOnly", "add_category": "idempotent", "rename_category": "idempotent",
		"delete_category": "destructive", "set_category_budget": "idempotent", "forget_category": "destructive",
		"get_budget": "readOnly", "set_budget": "idempotent", "get_networth_history": "readOnly",
		"get_monthly_cost": "readOnly", "spread_purchase": "idempotent", "delete_spread_purchase": "destructive", "set_fixed_expense": "idempotent",
	}
	for name, w := range want {
		if got, ok := kind[name]; !ok {
			t.Errorf("%s: tool missing", name)
		} else if got != w {
			t.Errorf("%s: annotation %s, want %s", name, got, w)
		}
	}
}

func TestAddCategoryAndDeleteCashAccountTools(t *testing.T) {
	cs, _ := connect(t)
	var a, b idOut
	call(t, cs, "add_category", map[string]any{"name": "Pet", "kind": "expense"}, &a, false)
	call(t, cs, "add_category", map[string]any{"name": "pet", "kind": "expense"}, &b, false)
	if a.ID == 0 || b.ID != a.ID {
		t.Fatalf("add twice: %+v %+v", a, b)
	}
	call(t, cs, "add_category", map[string]any{"name": "Pet", "kind": "nope"}, nil, true)
	var list categoriesOut
	call(t, cs, "list_categories", map[string]any{"kind": "expense"}, &list, false)
	found := false
	for _, c := range list.Categories {
		found = found || (c.ID == a.ID && c.Name == "Pet")
	}
	if !found {
		t.Fatalf("Pet not listed: %+v", list.Categories)
	}

	var acc idOut
	call(t, cs, "save_cash_account", map[string]any{"name": "Nubank", "cdi_pct": 100}, &acc, false)
	call(t, cs, "delete_cash_account", map[string]any{"id": acc.ID}, nil, false)
	var cash cashAccountsOut
	call(t, cs, "list_cash_accounts", nil, &cash, false)
	if len(cash.Accounts) != 0 {
		t.Fatalf("after delete: %+v", cash.Accounts)
	}
}

// iofOF is a card connection whose fatura refunds an IOF charged earlier.
type iofOF struct{ fakeOF }

func (iofOF) Accounts(context.Context, string) ([]app.OFAccount, error) {
	return []app.OFAccount{{ID: "card", Type: "CREDIT", Currency: "BRL"}}, nil
}
func (iofOF) Investments(context.Context, string) ([]app.OFInvestment, error) { return nil, nil }
func (iofOF) Transactions(context.Context, string, time.Time) ([]app.OFTransaction, error) {
	return []app.OFTransaction{{ID: "r1", Date: "2026-11-10T12:00:00Z", Type: "CREDIT", Amount: -3.86,
		Description: "Estorno de IOF de compra internacional", Status: "POSTED"}}, nil
}

func TestSyncReportsIOFRefund(t *testing.T) {
	cs, svc := connect(t)
	call(t, cs, "save_card", map[string]any{"name": "Nubank", "closing_day": 2, "due_day": 9}, nil, false)
	call(t, cs, "add_transactions", map[string]any{"items": []any{
		map[string]any{"kind": "expense", "date": "2026-10-19", "amount": 3.86, "category": "Impostos/Taxas", "create_category": true,
			"description": "IOF de compra internacional", "card": "Nubank"},
	}}, nil, false)
	svc.SetOpenFinance(iofOF{})
	if _, err := svc.LinkOpenFinance("item-0000001", time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	var res ofSyncOut
	call(t, cs, "sync_open_finance", nil, &res, false)
	if len(res.Items) != 1 || res.Items[0].IOFRefunded != 1 || res.Imported != 0 {
		t.Fatalf("sync: %+v", res)
	}
	var txs struct {
		Transactions []map[string]any `json:"transactions"`
	}
	call(t, cs, "list_transactions", map[string]any{"from": "2026-10", "to": "2026-12", "text": "IOF"}, &txs, false)
	if len(txs.Transactions) != 0 {
		t.Fatalf("IOF left: %+v", txs.Transactions)
	}
}
