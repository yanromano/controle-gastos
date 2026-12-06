package mcpserver

import (
	"context"
	"fmt"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"controle-gastos/internal/app"
)

// Connecting a bank is web-only on purpose: it happens in the Pluggy widget
// and in the bank's own app, where the user gives consent. The assistant can
// list the connections and bring new transactions.

type ofItemOut struct {
	ID          int64  `json:"id"`
	Bank        string `json:"bank"`
	Status      string `json:"status" jsonschema:"situação na Pluggy: UPDATED (ok), LOGIN_ERROR ou OUTDATED (renovar o acesso no app, em Perfil → Open Finance)"`
	ImportFrom  string `json:"import_from,omitempty" jsonschema:"lançamentos anteriores a esta data não são importados; vazio = todo o histórico"`
	BankAccount bool   `json:"bank_account" jsonschema:"importa também a conta (pix, débito, boletos, receitas); false = só o cartão"`
	SyncedAt    string `json:"synced_at,omitempty" jsonschema:"última sincronização bem-sucedida (RFC 3339)"`
	Error       string `json:"error,omitempty" jsonschema:"erro da última tentativa"`
}

type ofItemsOut struct {
	Allowed   bool        `json:"allowed" jsonschema:"o administrador liberou o Open Finance para esta conta"`
	Account   bool        `json:"account" jsonschema:"a conta Pluggy (Meu Pluggy) da carteira está cadastrada; cadastrar é só no app, em Perfil → Open Finance"`
	Household []string    `json:"household" jsonschema:"pessoas da casa: transferências com elas não contam (além dos membros da carteira)"`
	Enabled   bool        `json:"enabled" jsonschema:"liberado e com conta cadastrada: pode conectar bancos e sincronizar"`
	Items     []ofItemOut `json:"items"`
}

func (t *tools) listOpenFinance(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, ofItemsOut, error) {
	svc := t.svcFor(ctx)
	out := ofItemsOut{Allowed: svc.OpenFinanceAllowed(), Enabled: svc.OpenFinanceEnabled(), Items: []ofItemOut{}, Household: svc.OpenFinanceHousehold()}
	if out.Household == nil {
		out.Household = []string{}
	}
	if acc, err := svc.OpenFinanceAccount(); err == nil {
		out.Account = acc.Configured
	}
	items, err := svc.OpenFinanceItems()
	if err != nil {
		return nil, out, toolErr(err)
	}
	for _, it := range items {
		o := ofItemOut{ID: it.ID, Bank: it.Connector, Status: it.Status, BankAccount: it.BankEnabled, Error: it.SyncError}
		if !it.ImportFrom.IsZero() {
			o.ImportFrom = it.ImportFrom.Format("2006-01-02")
		}
		if !it.SyncedAt.IsZero() {
			o.SyncedAt = it.SyncedAt.UTC().Format("2006-01-02T15:04:05Z")
		}
		out.Items = append(out.Items, o)
	}
	return nil, out, nil
}

type ofSyncItemOut struct {
	ID           int64    `json:"id"`
	Bank         string   `json:"bank"`
	Status       string   `json:"status"`
	Imported     int      `json:"imported"`
	Recurrence   int      `json:"recurrence" jsonschema:"dos importados, quantos confirmaram uma ocorrência prevista de recorrência"`
	Discarded    int      `json:"discarded,omitempty" jsonschema:"desconsiderados pelo usuário"`
	Skipped      int      `json:"skipped" jsonschema:"ignorados de propósito: pagamento da fatura pela conta, transferências entre contas próprias, estornos e pagamentos do cartão"`
	Duplicates   int      `json:"duplicates" jsonschema:"já estavam no app (lançados à mão ou por fatura)"`
	Error        string   `json:"error,omitempty"`
	IOFRefunded  int      `json:"iof_refunded,omitempty" jsonschema:"IOFs apagados porque o cartão os estornou depois (benefício)"`
	Refunded     int      `json:"refunded,omitempty" jsonschema:"cobranças apagadas porque um estorno de mesmo valor veio na mesma fatura (compra cancelada, juros perdoados)"`
	BalanceError string   `json:"balance_error,omitempty" jsonschema:"os saldos das contas e investimentos não foram lidos (as transações entraram)"`
	CardCreated  string   `json:"card_created,omitempty" jsonschema:"cartão que esta sincronização cadastrou sozinha, com o fechamento e o vencimento que o banco informou (carteira sem cartão): peça ao usuário para conferir os dias em list_cards"`
	CashLinked   []string `json:"cash_linked,omitempty" jsonschema:"contas do caixa criadas e ligadas ao saldo do banco (carteira sem caixa informado)"`
}

type ofSyncOut struct {
	Imported    int             `json:"imported"`
	Items       []ofSyncItemOut `json:"items"`
	CashUpdated bool            `json:"cash_updated" jsonschema:"contas do caixa ligadas ao Open Finance receberam saldo novo"`
	Suggested   int             `json:"suggested_recurrences,omitempty" jsonschema:"recorrências sugeridas a partir do histórico importado (list_recurrences, pending=true): mostre ao usuário e use accept_recurrence ou dismiss_recurrence"`
}

func (t *tools) syncOpenFinance(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, ofSyncOut, error) {
	out := ofSyncOut{Items: []ofSyncItemOut{}}
	res, err := t.svcFor(ctx).SyncOpenFinance()
	if err != nil {
		return nil, out, toolErr(err)
	}
	out.Imported, out.CashUpdated, out.Suggested = res.Imported, res.CashUpdated, res.Suggested
	for _, it := range res.Items {
		out.Items = append(out.Items, syncItemOut(it))
	}
	return nil, out, nil
}

func syncItemOut(it app.OFItemSync) ofSyncItemOut {
	return ofSyncItemOut{ID: it.ID, Bank: it.Connector, Status: it.Status, Imported: it.Imported, Recurrence: it.Recurrence,
		Discarded: it.Discarded, Skipped: it.Skipped, Duplicates: it.Duplicates, Error: it.Error, BalanceError: it.BalanceError, IOFRefunded: it.IOFRefunded, Refunded: it.Refunded,
		CardCreated: it.CardCreated, CashLinked: it.CashLinked}
}

type ofReimportOut struct {
	Deleted int `json:"deleted" jsonschema:"lançamentos importados que foram apagados antes de ler tudo de novo"`
	ofSyncOut
}

func (t *tools) reimportOpenFinance(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, ofReimportOut, error) {
	out := ofReimportOut{ofSyncOut: ofSyncOut{Items: []ofSyncItemOut{}}}
	deleted, res, err := t.svcFor(ctx).ReimportOpenFinance()
	out.Deleted = deleted
	if err != nil {
		return nil, out, toolErr(err)
	}
	out.Imported, out.CashUpdated, out.Suggested = res.Imported, res.CashUpdated, res.Suggested
	for _, it := range res.Items {
		out.Items = append(out.Items, syncItemOut(it))
	}
	return nil, out, nil
}

type suggestOut struct {
	Suggested int    `json:"suggested"`
	Message   string `json:"message"`
}

func (t *tools) suggestRecurrences(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, suggestOut, error) {
	n, err := t.svcFor(ctx).SuggestRecurrences()
	if err != nil {
		return nil, suggestOut{}, toolErr(err)
	}
	msg := "nenhuma recorrência nova encontrada no histórico"
	if n > 0 {
		msg = fmt.Sprintf("%d recorrência(s) sugerida(s): veja em list_recurrences (pending=true), mostre ao usuário e use accept_recurrence ou dismiss_recurrence", n)
	}
	return nil, suggestOut{Suggested: n, Message: msg}, nil
}

type ofIDIn struct {
	ID int64 `json:"id" jsonschema:"conexão (list_open_finance)"`
}

type ofRowOut struct {
	ID          string   `json:"id" jsonschema:"identificador da transação no banco; passe em exclude de import_open_finance para desconsiderá-la"`
	Account     string   `json:"account" jsonschema:"cartao ou conta"`
	Date        string   `json:"date"`
	Kind        string   `json:"kind"`
	Description string   `json:"description"`
	Amount      moneyOut `json:"amount"`
	Payment     string   `json:"payment_method,omitempty"`
	Category    string   `json:"category,omitempty"`
	Status      string   `json:"status" jsonschema:"novo | confirma recorrência | já lançado | não entra"`
	Note        string   `json:"note,omitempty"`
}

type ofPreviewOut struct {
	ID         int64      `json:"id"`
	Bank       string     `json:"bank"`
	New        int        `json:"new"`
	Recurrence int        `json:"recurrence"`
	Duplicates int        `json:"duplicates"`
	Skipped    int        `json:"skipped"`
	Rows       []ofRowOut `json:"rows"`
}

func (t *tools) previewOpenFinance(ctx context.Context, _ *mcp.CallToolRequest, in ofIDIn) (*mcp.CallToolResult, ofPreviewOut, error) {
	out := ofPreviewOut{ID: in.ID, Rows: []ofRowOut{}}
	p, err := t.svcFor(ctx).PreviewOpenFinance(in.ID)
	if err != nil {
		return nil, out, toolErr(err)
	}
	out.Bank, out.New, out.Recurrence, out.Duplicates, out.Skipped = p.Item.Connector, p.New, p.Recurrence, p.Duplicates, p.Skipped
	for _, r := range p.Rows {
		acc := "conta"
		if r.Card {
			acc = "cartao"
		}
		out.Rows = append(out.Rows, ofRowOut{ID: r.ID, Account: acc, Date: r.Date.Format("2006-01-02"), Kind: string(r.Kind), Description: r.Description,
			Amount: money(r.Amount), Payment: string(r.Payment), Category: r.Category, Status: r.Status, Note: r.Note})
	}
	return nil, out, nil
}

type ofLeftOutIn struct {
	ID    int64  `json:"id" jsonschema:"conexão (list_open_finance)"`
	Month string `json:"month,omitempty" jsonschema:"mês AAAA-MM; vazio = todo o histórico importado"`
}

type ofLeftOutOut struct {
	ID           int64      `json:"id"`
	Bank         string     `json:"bank"`
	Month        string     `json:"month,omitempty"`
	Count        int        `json:"count"`
	IncomeTotal  moneyOut   `json:"income_total" jsonschema:"soma das entradas deixadas de fora"`
	ExpenseTotal moneyOut   `json:"expense_total" jsonschema:"soma das saídas deixadas de fora"`
	Rows         []ofRowOut `json:"rows"`
}

func (t *tools) listOpenFinanceLeftOut(ctx context.Context, _ *mcp.CallToolRequest, in ofLeftOutIn) (*mcp.CallToolResult, ofLeftOutOut, error) {
	out := ofLeftOutOut{ID: in.ID, Month: in.Month, Rows: []ofRowOut{}}
	m, err := month(in.Month)
	if err != nil {
		return nil, out, toolErr(err)
	}
	p, err := t.svcFor(ctx).OpenFinanceLeftOut(in.ID, m)
	if err != nil {
		return nil, out, toolErr(err)
	}
	out.Bank, out.Count, out.IncomeTotal, out.ExpenseTotal = p.Item.Connector, p.Skipped, money(p.IncomeTotal), money(p.NewTotal)
	for _, r := range p.Rows {
		acc := "conta"
		if r.Card {
			acc = "cartao"
		}
		out.Rows = append(out.Rows, ofRowOut{ID: r.ID, Account: acc, Date: r.Date.Format("2006-01-02"), Kind: string(r.Kind), Description: r.Description,
			Amount: money(r.Amount), Payment: string(r.Payment), Status: r.Status, Note: r.Note})
	}
	return nil, out, nil
}

type cardBillOut struct {
	Account      string   `json:"account" jsonschema:"cartão no banco"`
	BillID       string   `json:"bill_id" jsonschema:"fatura no banco (list_card_bill_items)"`
	Month        string   `json:"month" jsonschema:"fatura no app (AAAA-MM, o mês em que fechou)"`
	Close        string   `json:"close,omitempty" jsonschema:"fechamento informado pelo banco"`
	Due          string   `json:"due"`
	BankTotal    moneyOut `json:"bank_total" jsonschema:"valor da fatura no banco"`
	MinPayment   moneyOut `json:"minimum_payment"`
	Paid         moneyOut `json:"paid" jsonschema:"pagamentos que o banco aplicou nesta fatura"`
	PaidOn       string   `json:"paid_on,omitempty"`
	Charges      moneyOut `json:"finance_charges" jsonschema:"juros, multas e IOF listados pelo banco (informativo: também vêm como lançamentos)"`
	LinkedCount  int      `json:"linked_count" jsonschema:"transações do cartão que o banco liga a esta fatura"`
	LinkedDebit  moneyOut `json:"linked_debit" jsonschema:"compras e cobranças dessas transações"`
	LinkedCredit moneyOut `json:"linked_credit" jsonschema:"créditos dessas transações (estornos, IOF de volta, pagamentos)"`
	AppTotal     moneyOut `json:"app_total" jsonschema:"soma dos lançamentos da fatura do mesmo mês no app"`
	AppCount     int      `json:"app_count"`
	Difference   moneyOut `json:"difference" jsonschema:"bank_total - app_total"`
}

type cardBillsOut struct {
	Bills []cardBillOut `json:"bills"`
}

func (t *tools) listCardBills(ctx context.Context, _ *mcp.CallToolRequest, in ofIDIn) (*mcp.CallToolResult, cardBillsOut, error) {
	out := cardBillsOut{Bills: []cardBillOut{}}
	bills, err := t.svcFor(ctx).CardBills(in.ID)
	if err != nil {
		return nil, out, toolErr(err)
	}
	day := func(d time.Time) string {
		if d.IsZero() {
			return ""
		}
		return d.Format("2006-01-02")
	}
	for _, b := range bills {
		out.Bills = append(out.Bills, cardBillOut{Account: b.Account, BillID: b.BillID, Month: b.Month.String(), Close: day(b.Close), Due: day(b.Due),
			BankTotal: money(b.BankTotal), MinPayment: money(b.MinPayment), Paid: money(b.Paid), PaidOn: day(b.PaidOn), Charges: money(b.Charges),
			LinkedCount: b.LinkedCount, LinkedDebit: money(b.LinkedDebit), LinkedCredit: money(b.LinkedCred),
			AppTotal: money(b.AppTotal), AppCount: b.AppCount, Difference: money(b.Diff())})
	}
	return nil, out, nil
}

type cardBillItemsIn struct {
	ID     int64  `json:"id" jsonschema:"conexão (list_open_finance)"`
	BillID string `json:"bill_id" jsonschema:"fatura do banco (bill_id em list_card_bills)"`
}

type cardBillItemOut struct {
	Date        string   `json:"date"`
	Description string   `json:"description"`
	Amount      moneyOut `json:"amount" jsonschema:"positivo: cobrança; negativo: crédito"`
	Parcel      string   `json:"parcel,omitempty" jsonschema:"n/total de uma compra parcelada"`
	Status      string   `json:"status" jsonschema:"novo = entra (ou já entrou) como lançamento; não entra = fica de fora"`
	Note        string   `json:"note,omitempty"`
}

type cardBillItemsOut struct {
	Items []cardBillItemOut `json:"items"`
}

func (t *tools) listCardBillItems(ctx context.Context, _ *mcp.CallToolRequest, in cardBillItemsIn) (*mcp.CallToolResult, cardBillItemsOut, error) {
	out := cardBillItemsOut{Items: []cardBillItemOut{}}
	items, err := t.svcFor(ctx).CardBillItems(in.ID, in.BillID)
	if err != nil {
		return nil, out, toolErr(err)
	}
	for _, r := range items {
		o := cardBillItemOut{Date: r.Date.Format("2006-01-02"), Description: r.Description, Amount: money(r.Amount), Status: r.Status, Note: r.Note}
		if r.Total > 0 {
			o.Parcel = fmt.Sprintf("%d/%d", r.N, r.Total)
		}
		out.Items = append(out.Items, o)
	}
	return nil, out, nil
}

type ofImportIn struct {
	ID      int64    `json:"id" jsonschema:"conexão (list_open_finance)"`
	Exclude []string `json:"exclude,omitempty" jsonschema:"ids das linhas do preview que o usuário quer desconsiderar (nunca entram)"`
}

func (t *tools) importOpenFinance(ctx context.Context, _ *mcp.CallToolRequest, in ofImportIn) (*mcp.CallToolResult, ofSyncItemOut, error) {
	r, err := t.svcFor(ctx).ImportOpenFinance(in.ID, in.Exclude)
	if err != nil {
		return nil, ofSyncItemOut{}, toolErr(err)
	}
	return nil, syncItemOut(r), nil
}

type ofBankIn struct {
	ID      int64 `json:"id" jsonschema:"conexão (list_open_finance)"`
	Enabled bool  `json:"enabled" jsonschema:"true importa também a conta; false volta a só o cartão"`
}

type okOut struct {
	OK bool `json:"ok"`
}

func (t *tools) setOpenFinanceBank(ctx context.Context, _ *mcp.CallToolRequest, in ofBankIn) (*mcp.CallToolResult, okOut, error) {
	if err := t.svcFor(ctx).SetOpenFinanceBank(in.ID, in.Enabled); err != nil {
		return nil, okOut{}, toolErr(err)
	}
	return nil, okOut{OK: true}, nil
}

type householdIn struct {
	People []string `json:"people" jsonschema:"nomes completos ou CPF/CNPJ; substitui a lista (vazia apaga)"`
}

func (t *tools) setOpenFinanceHousehold(ctx context.Context, req *mcp.CallToolRequest, in householdIn) (*mcp.CallToolResult, ofItemsOut, error) {
	if err := t.svcFor(ctx).SetOpenFinanceHousehold(in.People); err != nil {
		return nil, ofItemsOut{}, toolErr(err)
	}
	return t.listOpenFinance(ctx, req, struct{}{})
}
