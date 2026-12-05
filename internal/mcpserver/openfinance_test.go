package mcpserver

import (
	"context"
	"strings"
	"testing"
	"time"

	"controle-gastos/internal/app"
)

type fakeOF struct{}

func (fakeOF) ClientUserID(int64) string                                    { return "cg-test" }
func (fakeOF) Verify(context.Context) error                                 { return nil }
func (fakeOF) ConnectToken(context.Context, string, string) (string, error) { return "tok", nil }
func (fakeOF) Item(_ context.Context, id string) (app.OFItem, error) {
	it := app.OFItem{ID: id, Status: "UPDATED", ClientUserID: "cg-test"}
	it.Connector.Name = "Inter"
	return it, nil
}
func (fakeOF) Accounts(context.Context, string) ([]app.OFAccount, error) {
	return []app.OFAccount{{ID: "acc", Type: "BANK", Name: "Conta Inter", Balance: 250}}, nil
}
func (fakeOF) Investments(context.Context, string) ([]app.OFInvestment, error) {
	return []app.OFInvestment{{ID: "inv", Name: "CDB Inter", Type: "FIXED_INCOME", Subtype: "CDB", Balance: 10000}}, nil
}
func (fakeOF) Transactions(context.Context, string, time.Time) ([]app.OFTransaction, error) {
	return []app.OFTransaction{
		{ID: "1", Date: "2026-11-10T12:00:00Z", Type: "DEBIT", Amount: -25, Description: "Padaria", Status: "POSTED"},
		{ID: "2", Date: "2026-11-11T12:00:00Z", Type: "DEBIT", Amount: -900, Description: "Pagamento fatura cartão", Status: "POSTED"},
	}, nil
}
func (fakeOF) DeleteItem(context.Context, string) error { return nil }
func (fakeOF) Bills(context.Context, string) ([]app.OFBill, error) {
	return []app.OFBill{{ID: "b1", DueDate: "2026-11-10T00:00:00Z", TotalAmount: 900}}, nil
}

func TestOpenFinanceTools(t *testing.T) {
	cs, svc := connect(t)
	var list ofItemsOut
	call(t, cs, "list_open_finance", nil, &list, false)
	if list.Enabled || len(list.Items) != 0 {
		t.Fatalf("off: %+v", list)
	}
	if msg := call(t, cs, "sync_open_finance", nil, nil, true); !strings.Contains(msg, "não está liberado") {
		t.Fatalf("off sync: %s", msg)
	}

	svc.SetOpenFinance(fakeOF{})
	it, err := svc.LinkOpenFinance("item-0000001", time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	var ok okOut
	call(t, cs, "set_open_finance_bank", map[string]any{"id": it.ID, "enabled": true}, &ok, false)
	var res ofSyncOut
	var p ofPreviewOut
	call(t, cs, "preview_open_finance", map[string]any{"id": it.ID}, &p, false)
	if p.New != 1 || p.Skipped != 1 || len(p.Rows) != 2 || p.Bank != "Inter" || p.Rows[0].ID == "" || p.Rows[0].Account != "conta" {
		t.Fatalf("preview: %+v", p)
	}
	var imp ofSyncItemOut
	call(t, cs, "import_open_finance", map[string]any{"id": it.ID, "exclude": []string{"pluggy:none"}}, &imp, false)
	if imp.Imported != 1 || imp.Skipped != 1 {
		t.Fatalf("import: %+v", imp)
	}
	call(t, cs, "sync_open_finance", nil, &res, false)
	if res.Imported != 0 {
		t.Fatalf("again: %+v", res)
	}
	call(t, cs, "list_open_finance", nil, &list, false)
	if !list.Enabled || len(list.Items) != 1 || list.Items[0].SyncedAt == "" || list.Items[0].ImportFrom != "2026-11-01" || !list.Items[0].BankAccount {
		t.Fatalf("list: %+v", list)
	}

	// the first sync already made the cash follow the bank account (a wallet
	// with no cash); the person adds the CDB to that account
	var cash cashAccountsOut
	call(t, cs, "list_cash_accounts", nil, &cash, false)
	if len(cash.Accounts) != 1 || cash.Accounts[0].Name != "Conta Inter" || cash.Accounts[0].Balance.Cents != 25_000 || len(cash.Accounts[0].OFSources) != 1 {
		t.Fatalf("cash linked by the sync: %+v", cash.Accounts)
	}
	if len(imp.CashLinked) != 1 || imp.CashLinked[0] != "Conta Inter" {
		t.Fatalf("import told what it set up: %+v", imp)
	}
	acc := idOut{ID: cash.Accounts[0].ID}
	if len(cash.OFBalances) != 2 || cash.OFBalances[1].ID != "inv" || cash.OFBalances[1].Kind != "investment" || cash.OFBalances[1].Balance.Cents != 1_000_000 || cash.OFBalances[1].Bank != "Inter" {
		t.Fatalf("balances: %+v", cash.OFBalances)
	}
	var m msgOut
	call(t, cs, "link_cash_account_open_finance", map[string]any{"id": acc.ID, "sources": []string{"acc", "inv"}}, &m, false)
	cash = cashAccountsOut{}
	call(t, cs, "list_cash_accounts", nil, &cash, false)
	if a := cash.Accounts[0]; a.Balance.Cents != 1_025_000 || len(a.OFSources) != 2 || a.BalanceDate != "2026-11-16" {
		t.Fatalf("linked: %+v", a)
	}
	call(t, cs, "link_cash_account_open_finance", map[string]any{"id": acc.ID, "sources": []string{"nope"}}, nil, true)

	// the card payment stayed out of the lançamentos, and is listed with why
	var lo ofLeftOutOut
	call(t, cs, "list_open_finance_left_out", map[string]any{"id": it.ID, "month": "2026-11"}, &lo, false)
	if lo.Count != 1 || lo.ExpenseTotal.Cents != 90000 || lo.Rows[0].Note == "" || lo.Rows[0].Status != "não entra" {
		t.Fatalf("left out: %+v", lo)
	}
	call(t, cs, "list_open_finance_left_out", map[string]any{"id": it.ID, "month": "11/2026"}, nil, true)

	// the connection has no card: no bills to compare
	var bills cardBillsOut
	call(t, cs, "list_card_bills", map[string]any{"id": it.ID}, &bills, false)
	if len(bills.Bills) != 0 {
		t.Fatalf("bills: %+v", bills)
	}

	// nothing repeats monthly in two days of history
	var sug suggestOut
	call(t, cs, "suggest_recurrences", nil, &sug, false)
	if sug.Suggested != 0 || sug.Message == "" {
		t.Fatalf("suggest: %+v", sug)
	}
	// starting over: the import is deleted and read again
	var re ofReimportOut
	call(t, cs, "reimport_open_finance", nil, &re, false)
	if re.Deleted != 1 || re.Imported != 1 || len(re.Items) != 1 {
		t.Fatalf("reimport: %+v", re)
	}
}

func TestBudgetTools(t *testing.T) {
	cs, _ := connect(t)
	var b budgetOut
	call(t, cs, "get_budget", nil, &b, false)
	if b.Set {
		t.Fatalf("no target yet: %+v", b)
	}
	call(t, cs, "set_budget", map[string]any{"monthly_amount": 7000}, &b, false)
	if !b.Set || b.Target.Cents != 700000 || b.WeekStart != "2026-11-16" || b.WeekEnd != "2026-11-22" || b.WeekLimit.Cents != 700000*12/52 || b.WeekOver || len(b.Daily) < 16 || len(b.Daily) > 22 {
		t.Fatalf("budget: %+v", b)
	}
	call(t, cs, "set_budget", map[string]any{"monthly_amount": -1}, nil, true)
}
