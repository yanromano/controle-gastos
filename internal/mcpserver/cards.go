package mcpserver

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"controle-gastos/internal/app"
	"controle-gastos/internal/finance"
)

type statementOut struct {
	Card       string       `json:"card"`
	CardID     int64        `json:"card_id"`
	Month      string       `json:"month" jsonschema:"mês em que a fatura fecha (AAAA-MM)"`
	Closing    string       `json:"closing_date"`
	Due        string       `json:"due_date" jsonschema:"vencimento: quando a fatura sai do caixa"`
	Open       bool         `json:"open,omitempty" jsonschema:"ainda recebe compras"`
	Items      moneyOut     `json:"items" jsonschema:"soma das compras lançadas na fatura"`
	Count      int          `json:"items_count"`
	Declared   moneyOut     `json:"declared_total,omitempty" jsonschema:"valor cheio informado (set_statement_total)"`
	HasTotal   bool         `json:"has_declared_total,omitempty"`
	Undetailed moneyOut     `json:"undetailed" jsonschema:"parte do valor informado não coberta pelas compras"`
	Total      moneyOut     `json:"total" jsonschema:"o que a fatura cobra: o maior entre a soma das compras e o valor informado"`
	Bank       *bankBillOut `json:"bank,omitempty" jsonschema:"a fatura como o banco emitiu (Open Finance)"`
}

type bankBillOut struct {
	Total    moneyOut `json:"total" jsonschema:"valor cobrado pelo banco"`
	Paid     moneyOut `json:"paid" jsonschema:"pagamentos aplicados pelo banco"`
	PaidOn   string   `json:"paid_on,omitempty"`
	PaidFull bool     `json:"paid_in_full"`
	Gap      moneyOut `json:"gap" jsonschema:"total do banco - compras no app: o que o Open Finance não detalha (negativo: o app tem a mais, ex.: um estorno)"`
}

func statementOf(v app.StatementView) statementOut {
	o := statementOut{Card: v.Card.Name, CardID: v.Card.ID, Month: v.Month.String(), Closing: iso(v.Closing), Due: iso(v.Due),
		Open: v.Open, Items: money(v.Statement.Items), Count: v.Count, Undetailed: money(v.Rest()), Total: money(v.Total()), HasTotal: v.HasTotal}
	if v.HasTotal {
		o.Declared = money(v.Declared)
	}
	if v.HasBank {
		o.Bank = &bankBillOut{Total: money(v.BankTotal), Paid: money(v.Paid), PaidFull: v.PaidInFull(), Gap: money(v.BankGap())}
		if !v.PaidOn.IsZero() {
			o.Bank.PaidOn = iso(v.PaidOn)
		}
	}
	return o
}

type cardOut struct {
	ID         int64        `json:"id"`
	Name       string       `json:"name"`
	ClosingDay int          `json:"closing_day"`
	DueDay     int          `json:"due_day"`
	Active     bool         `json:"active"`
	Open       statementOut `json:"open_statement" jsonschema:"fatura aberta"`
	Limit      cardLimitOut `json:"limit" jsonschema:"limite de crédito: limite, usado e disponível"`
}

type cardsOut struct {
	Cards []cardOut `json:"cards"`
}

func (t *tools) listCards(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, cardsOut, error) {
	out := cardsOut{Cards: []cardOut{}}
	svc := t.svcFor(ctx)
	cards, err := svc.Cards()
	if err != nil {
		return nil, out, toolErr(err)
	}
	for _, c := range cards {
		v, err := svc.Statement(c.ID, 0)
		if err != nil {
			return nil, out, toolErr(err)
		}
		u, err := svc.CardLimitUse(c.ID)
		if err != nil {
			return nil, out, toolErr(err)
		}
		out.Cards = append(out.Cards, cardOut{ID: c.ID, Name: c.Name, ClosingDay: c.ClosingDay, DueDay: c.DueDay, Active: c.Active,
			Open: statementOf(v), Limit: limitOf(c, u)})
	}
	return nil, out, nil
}

type cardIn struct {
	ID         int64    `json:"id,omitempty" jsonschema:"para alterar um cartão existente"`
	Name       string   `json:"name"`
	ClosingDay int      `json:"closing_day" jsonschema:"dia do fechamento, 1–31"`
	DueDay     int      `json:"due_day" jsonschema:"dia do vencimento, 1–31"`
	Limit      *float64 `json:"limit,omitempty" jsonschema:"limite de crédito do cartão em reais (ex. 31000); 0 = sem limite. Ao alterar, omitido mantém o atual"`
	Active     *bool    `json:"active,omitempty" jsonschema:"padrão true"`
}

func (t *tools) saveCard(ctx context.Context, _ *mcp.CallToolRequest, in cardIn) (*mcp.CallToolResult, idOut, error) {
	svc := t.svcFor(ctx)
	ci := app.CardIn{ID: in.ID, Name: in.Name, ClosingDay: in.ClosingDay, DueDay: in.DueDay, Active: in.Active == nil || *in.Active}
	if in.Limit != nil {
		ci.Limit = finance.FromReais(*in.Limit)
	} else if in.ID != 0 {
		old, err := svc.Card(in.ID)
		if err != nil {
			return nil, idOut{}, toolErr(err)
		}
		ci.Limit = old.Limit
	}
	id, err := svc.SaveCard(ci)
	if err != nil {
		return nil, idOut{}, toolErr(err)
	}
	return nil, idOut{ID: id, Message: "cartão salvo"}, nil
}

type cardRefIn struct {
	ID int64 `json:"id"`
}

func (t *tools) deleteCard(ctx context.Context, _ *mcp.CallToolRequest, in cardRefIn) (*mcp.CallToolResult, msgOut, error) {
	c, err := t.svcFor(ctx).DeleteCard(in.ID)
	if err != nil {
		return nil, msgOut{}, toolErr(err)
	}
	return nil, msgOut{Message: "cartão " + c.Name + " excluído"}, nil
}

type statementIn struct {
	Card  string `json:"card" jsonschema:"nome do cartão (list_cards)"`
	Month string `json:"month,omitempty" jsonschema:"mês em que a fatura fecha, AAAA-MM; padrão: a fatura aberta"`
}

type statementDetailOut struct {
	Statement statementOut `json:"statement"`
	Items     []txOut      `json:"items" jsonschema:"compras desta fatura (inclui recorrências previstas e parcelas)"`
	Warning   string       `json:"warning,omitempty"`
}

func (t *tools) statementView(ctx context.Context, card, mon string) (app.StatementView, error) {
	c, err := t.svcFor(ctx).CardByName(card)
	if err != nil {
		return app.StatementView{}, err
	}
	m, err := month(mon)
	if err != nil {
		return app.StatementView{}, err
	}
	return t.svcFor(ctx).Statement(c.ID, m)
}

func detailOf(v app.StatementView) statementDetailOut {
	out := statementDetailOut{Statement: statementOf(v), Items: []txOut{}}
	for _, e := range v.Items {
		out.Items = append(out.Items, txOf(e))
	}
	if len(v.Loose) > 0 {
		out.Warning = "o mês tem gastos no crédito sem cartão (ex.: \"Fatura cartão\" lançada como total); lançar os itens também contaria em dobro: pergunte ao usuário se exclui o total ou o vincula a este cartão (update_transaction com card)"
	}
	return out
}

func (t *tools) getStatement(ctx context.Context, _ *mcp.CallToolRequest, in statementIn) (*mcp.CallToolResult, statementDetailOut, error) {
	v, err := t.statementView(ctx, in.Card, in.Month)
	if err != nil {
		return nil, statementDetailOut{}, toolErr(err)
	}
	return nil, detailOf(v), nil
}

type statementTotalIn struct {
	Card  string  `json:"card" jsonschema:"nome do cartão"`
	Month string  `json:"month" jsonschema:"mês em que a fatura fecha, AAAA-MM"`
	Total float64 `json:"total" jsonschema:"valor total da fatura em reais; 0 remove"`
}

func (t *tools) setStatementTotal(ctx context.Context, _ *mcp.CallToolRequest, in statementTotalIn) (*mcp.CallToolResult, statementDetailOut, error) {
	c, err := t.svcFor(ctx).CardByName(in.Card)
	if err != nil {
		return nil, statementDetailOut{}, toolErr(err)
	}
	m, err := month(in.Month)
	if err != nil || m == 0 {
		return nil, statementDetailOut{}, &app.ValidationError{Msg: "mês da fatura inválido (use AAAA-MM)"}
	}
	v, err := t.svcFor(ctx).SetStatementTotal(c.ID, m, finance.FromReais(in.Total))
	if err != nil {
		return nil, statementDetailOut{}, toolErr(err)
	}
	return nil, detailOf(v), nil
}

type importItemIn struct {
	Date           string  `json:"date" jsonschema:"data da compra AAAA-MM-DD"`
	Description    string  `json:"description"`
	Amount         float64 `json:"amount" jsonschema:"valor em reais; em parcelas, o valor de uma parcela"`
	Category       string  `json:"category" jsonschema:"nome da categoria (list_categories)"`
	CreateCategory bool    `json:"create_category,omitempty"`
	InstallmentN   int     `json:"installment_n,omitempty" jsonschema:"parcela desta fatura (o 3 de 3/10)"`
	Installments   int     `json:"installments,omitempty" jsonschema:"total de parcelas (o 10 de 3/10)"`
}

type importIn struct {
	Card  string         `json:"card" jsonschema:"nome do cartão"`
	Month string         `json:"month" jsonschema:"mês em que a fatura fecha, AAAA-MM"`
	Items []importItemIn `json:"items"`
}

func (t *tools) importStatement(ctx context.Context, _ *mcp.CallToolRequest, in importIn) (*mcp.CallToolResult, addTxOut, error) {
	var out addTxOut
	c, err := t.svcFor(ctx).CardByName(in.Card)
	if err != nil {
		return nil, out, toolErr(err)
	}
	m, err := month(in.Month)
	if err != nil || m == 0 {
		return nil, out, &app.ValidationError{Msg: "mês da fatura inválido (use AAAA-MM)"}
	}
	items := make([]app.ImportItem, len(in.Items))
	var total int64
	for i, it := range in.Items {
		d, err := date(it.Date)
		if err != nil || d.IsZero() {
			return nil, out, &app.ValidationError{Msg: "item " + itoa(i+1) + ": data inválida (use AAAA-MM-DD)"}
		}
		items[i] = app.ImportItem{Date: d, Description: it.Description, Amount: finance.FromReais(it.Amount),
			Category:     app.CategoryRef{Name: it.Category, Create: it.CreateCategory},
			InstallmentN: it.InstallmentN, Installments: it.Installments}
		total += items[i].Amount
	}
	ids, err := t.svcFor(ctx).ImportStatement(c.ID, m, items, app.SourceMCP)
	if err != nil {
		return nil, out, toolErr(err)
	}
	msg := itoa(len(items)) + " compra(s) lançada(s) na fatura " + c.Name + " " + m.Label() + ", total " + finance.BRL(total)
	if extra := len(ids) - len(items); extra > 0 {
		msg += ", mais " + itoa(extra) + " parcela(s) nas próximas faturas"
	}
	return nil, addTxOut{IDs: ids, Message: msg}, nil
}

type checkLineIn struct {
	Date         string  `json:"date" jsonschema:"data da compra AAAA-MM-DD"`
	Description  string  `json:"description" jsonschema:"descrição sem o sufixo de parcela"`
	Amount       float64 `json:"amount" jsonschema:"valor em reais (positivo); em parcelas, o valor de uma parcela"`
	InstallmentN int     `json:"installment_n,omitempty" jsonschema:"parcela desta fatura (o 3 de 3/10)"`
	Installments int     `json:"installments,omitempty" jsonschema:"total de parcelas (o 10 de 3/10)"`
}

type checkStatementIn struct {
	Card  string        `json:"card" jsonschema:"nome do cartão"`
	Month string        `json:"month" jsonschema:"mês em que a fatura fecha, AAAA-MM"`
	Lines []checkLineIn `json:"lines" jsonschema:"compras lidas da fatura (sem pagamentos, estornos e créditos)"`
}

type checkLineOut struct {
	Line              int       `json:"line" jsonschema:"posição em lines, a partir de 1"`
	Status            string    `json:"status" jsonschema:"novo ou duplicado (já está no app: não importar)"`
	Note              string    `json:"note,omitempty"`
	SuggestedCategory string    `json:"suggested_category,omitempty" jsonschema:"categoria usada antes para essa descrição; confira antes de usar"`
	SuggestedFrom     string    `json:"suggested_from,omitempty" jsonschema:"a compra anterior de onde veio a sugestão"`
	NeedsResearch     bool      `json:"needs_research,omitempty" jsonschema:"sem histórico: se o nome não for óbvio (razão social, nome de pessoa, CNPJ), pesquise na web antes de categorizar"`
	ExistingID        int64     `json:"existing_id,omitempty" jsonschema:"lançamento que esta linha repete (duplicado)"`
	ExistingAmount    *moneyOut `json:"existing_amount,omitempty" jsonschema:"valor do lançamento existente, se diferente do cobrado: corrija com update_transaction"`
	Amount            moneyOut  `json:"amount"`
}

type checkStatementOut struct {
	Statement statementOut   `json:"statement" jsonschema:"a fatura como está hoje, antes de importar"`
	Lines     []checkLineOut `json:"lines"`
	New       moneyOut       `json:"new_total" jsonschema:"soma das linhas novas"`
	NewCount  int            `json:"new_count"`
	Warning   string         `json:"warning,omitempty"`
}

func (t *tools) checkStatement(ctx context.Context, _ *mcp.CallToolRequest, in checkStatementIn) (*mcp.CallToolResult, checkStatementOut, error) {
	out := checkStatementOut{Lines: []checkLineOut{}}
	svc := t.svcFor(ctx)
	c, err := svc.CardByName(in.Card)
	if err != nil {
		return nil, out, toolErr(err)
	}
	m, err := month(in.Month)
	if err != nil || m == 0 {
		return nil, out, &app.ValidationError{Msg: "mês da fatura inválido (use AAAA-MM)"}
	}
	lines := make([]app.StatementLine, len(in.Lines))
	for i, l := range in.Lines {
		d, err := date(l.Date)
		if err != nil || d.IsZero() {
			return nil, out, &app.ValidationError{Msg: "linha " + itoa(i+1) + ": data inválida (use AAAA-MM-DD)"}
		}
		lines[i] = app.StatementLine{Date: d, Description: l.Description, Amount: finance.FromReais(l.Amount),
			InstallmentN: l.InstallmentN, Installments: l.Installments}
	}
	p, err := svc.PreviewStatement(c.ID, m, lines)
	if err != nil {
		return nil, out, toolErr(err)
	}
	v, err := svc.Statement(c.ID, m)
	if err != nil {
		return nil, out, toolErr(err)
	}
	d := detailOf(v)
	out.Statement, out.Warning = d.Statement, d.Warning
	for i, r := range p.Rows {
		o := checkLineOut{Line: i + 1, Status: r.Status, Note: r.Note, SuggestedCategory: r.Category, SuggestedFrom: r.SuggestedFrom,
			NeedsResearch: r.NeedsResearch && r.Status == app.ImportNew, ExistingID: r.ExistingID, Amount: money(r.Amount)}
		if r.ExistingID != 0 && r.ExistingAmount != r.Amount {
			m := money(r.ExistingAmount)
			o.ExistingAmount = &m
		}
		out.Lines = append(out.Lines, o)
	}
	out.New, out.NewCount = money(p.New), p.NewCount
	return nil, out, nil
}

type cardsModuleIn struct {
	Enabled bool `json:"enabled" jsonschema:"true liga, false desliga"`
}

func (t *tools) setCardsModule(ctx context.Context, _ *mcp.CallToolRequest, in cardsModuleIn) (*mcp.CallToolResult, msgOut, error) {
	if err := t.svcFor(ctx).SetCardsEnabled(in.Enabled); err != nil {
		return nil, msgOut{}, toolErr(err)
	}
	if in.Enabled {
		return nil, msgOut{Message: "módulo de cartões ligado"}, nil
	}
	return nil, msgOut{Message: "módulo de cartões desligado"}, nil
}

type ruleOut struct {
	Merchant    string `json:"merchant" jsonschema:"estabelecimento como apareceu na fatura"`
	MerchantKey string `json:"merchant_key" jsonschema:"chave normalizada usada para reconhecer o estabelecimento"`
	Category    string `json:"category"`
	UpdatedAt   string `json:"updated_at"`
}

type rulesOut struct {
	Rules []ruleOut `json:"rules"`
}

func (t *tools) listCategoryRules(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, rulesOut, error) {
	out := rulesOut{Rules: []ruleOut{}}
	rs, err := t.svcFor(ctx).CategoryRules()
	if err != nil {
		return nil, out, toolErr(err)
	}
	for _, r := range rs {
		out.Rules = append(out.Rules, ruleOut{Merchant: r.Example, MerchantKey: r.MerchantKey, Category: r.Category, UpdatedAt: iso(r.UpdatedAt)})
	}
	return nil, out, nil
}

type recategorizeIn struct {
	ID             int64  `json:"id" jsonschema:"lançamento (gasto)"`
	Category       string `json:"category"`
	CreateCategory bool   `json:"create_category,omitempty"`
	Remember       *bool  `json:"remember,omitempty" jsonschema:"padrão true: muda junto as outras compras do mesmo estabelecimento que estavam na categoria antiga e lembra para as próximas"`
}

type recategorizeOut struct {
	Transaction txOut  `json:"transaction"`
	Others      int    `json:"others_moved" jsonschema:"outras compras do mesmo estabelecimento que mudaram junto"`
	Remembered  bool   `json:"remembered"`
	Message     string `json:"message"`
}

func (t *tools) recategorize(ctx context.Context, _ *mcp.CallToolRequest, in recategorizeIn) (*mcp.CallToolResult, recategorizeOut, error) {
	res, err := t.svcFor(ctx).Recategorize(in.ID, app.CategoryRef{Name: in.Category, Create: in.CreateCategory}, in.Remember == nil || *in.Remember)
	if err != nil {
		return nil, recategorizeOut{}, toolErr(err)
	}
	msg := res.Merchant + " → " + res.Category
	if res.Others > 0 {
		msg += "; mais " + itoa(res.Others) + " compra(s) iguais"
	}
	return nil, recategorizeOut{Transaction: txOf(res.Tx), Others: res.Others, Remembered: res.Remembered, Message: msg}, nil
}

type rememberIn struct {
	Merchant       string `json:"merchant" jsonschema:"estabelecimento como aparece na fatura (ex.: Vmt*Shelf)"`
	Category       string `json:"category"`
	CreateCategory bool   `json:"create_category,omitempty"`
}

func (t *tools) rememberCategory(ctx context.Context, _ *mcp.CallToolRequest, in rememberIn) (*mcp.CallToolResult, ruleOut, error) {
	r, err := t.svcFor(ctx).RememberCategory(in.Merchant, app.CategoryRef{Name: in.Category, Create: in.CreateCategory})
	if err != nil {
		return nil, ruleOut{}, toolErr(err)
	}
	return nil, ruleOut{Merchant: r.Example, MerchantKey: r.MerchantKey, Category: r.Category}, nil
}

type forgetIn struct {
	Merchant string `json:"merchant" jsonschema:"merchant ou merchant_key de list_category_rules"`
}

func (t *tools) forgetCategory(ctx context.Context, _ *mcp.CallToolRequest, in forgetIn) (*mcp.CallToolResult, msgOut, error) {
	if err := t.svcFor(ctx).ForgetCategory(in.Merchant); err != nil {
		return nil, msgOut{}, toolErr(err)
	}
	return nil, msgOut{Message: "memória apagada"}, nil
}

type cashAccountOut struct {
	ID          int64    `json:"id"`
	Name        string   `json:"name"`
	CDIPct      float64  `json:"cdi_pct" jsonschema:"% do CDI que rende, bruto"`
	Balance     moneyOut `json:"balance" jsonschema:"último saldo informado"`
	BalanceDate string   `json:"balance_date,omitempty"`
	OFSources   []string `json:"open_finance_sources,omitempty" jsonschema:"ids dos saldos do Open Finance que a conta segue (o saldo se atualiza sozinho a cada sincronização)"`
}

type ofBalanceOut struct {
	ID      string   `json:"id"`
	Kind    string   `json:"kind" jsonschema:"account (conta) ou investment (CDB, caixinha, fundo...)"`
	Name    string   `json:"name"`
	Bank    string   `json:"bank"`
	Subtype string   `json:"subtype,omitempty"`
	Balance moneyOut `json:"balance"`
}

type cashAccountsOut struct {
	Accounts   []cashAccountOut `json:"accounts"`
	CDI        float64          `json:"cdi_pct_year,omitempty" jsonschema:"CDI atual, % a.a. (Banco Central)"`
	CDIAsOf    string           `json:"cdi_as_of,omitempty"`
	PctOfCDI   float64          `json:"cash_pct_of_cdi" jsonschema:"rendimento médio do caixa em % do CDI, ponderado pelos saldos"`
	YearlyPct  float64          `json:"cash_yield_pct_year" jsonschema:"rendimento bruto do caixa, % a.a., usado na projeção"`
	Monthly    moneyOut         `json:"monthly_yield" jsonschema:"rendimento bruto estimado em 30 dias sobre os últimos saldos"`
	OFBalances []ofBalanceOut   `json:"open_finance_balances,omitempty" jsonschema:"saldos lidos do Open Finance na última sincronização, que uma conta pode seguir (link_cash_account_open_finance)"`
}

func (t *tools) listCashAccounts(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, cashAccountsOut, error) {
	out := cashAccountsOut{Accounts: []cashAccountOut{}}
	c, err := t.svcFor(ctx).Cash()
	if err != nil {
		return nil, out, toolErr(err)
	}
	for _, a := range c.Accounts {
		out.Accounts = append(out.Accounts, cashAccountOut{ID: a.ID, Name: a.Name, CDIPct: a.CDIPct, Balance: money(a.Balance), BalanceDate: iso(a.BalanceDate), OFSources: a.OFSources})
	}
	bs, err := t.svcFor(ctx).OpenFinanceBalances()
	if err != nil {
		return nil, out, toolErr(err)
	}
	for _, b := range bs {
		out.OFBalances = append(out.OFBalances, ofBalanceOut{ID: b.ID, Kind: b.Kind, Name: b.Name, Bank: b.Connector, Subtype: b.Subtype, Balance: money(b.Balance)})
	}
	if c.HasCDI {
		out.CDI, out.CDIAsOf = c.CDI, iso(c.CDIAsOf)
	}
	out.PctOfCDI, out.YearlyPct, out.Monthly = c.PctOfCDI, c.Annual, money(c.Monthly)
	return nil, out, nil
}

type cashAccountIn struct {
	ID     int64   `json:"id,omitempty" jsonschema:"para alterar uma conta existente"`
	Name   string  `json:"name"`
	CDIPct float64 `json:"cdi_pct" jsonschema:"% do CDI que rende, bruto (0 = não rende, 100, 120...)"`
}

func (t *tools) saveCashAccount(ctx context.Context, _ *mcp.CallToolRequest, in cashAccountIn) (*mcp.CallToolResult, idOut, error) {
	id, err := t.svcFor(ctx).SaveCashAccount(app.CashAccountIn{ID: in.ID, Name: in.Name, CDIPct: in.CDIPct})
	if err != nil {
		return nil, idOut{}, toolErr(err)
	}
	return nil, idOut{ID: id, Message: "conta salva"}, nil
}

type cashSourcesIn struct {
	ID      int64    `json:"id" jsonschema:"conta do caixa (list_cash_accounts)"`
	Sources []string `json:"sources" jsonschema:"ids de open_finance_balances cuja soma vira o saldo da conta; vazio = o saldo volta a ser informado à mão"`
}

func (t *tools) linkCashAccountOpenFinance(ctx context.Context, _ *mcp.CallToolRequest, in cashSourcesIn) (*mcp.CallToolResult, msgOut, error) {
	if err := t.svcFor(ctx).SetCashAccountSources(in.ID, in.Sources); err != nil {
		return nil, msgOut{}, toolErr(err)
	}
	if len(in.Sources) == 0 {
		return nil, msgOut{Message: "a conta volta a ser informada à mão"}, nil
	}
	return nil, msgOut{Message: "a conta agora segue o saldo do Open Finance"}, nil
}

func (t *tools) deleteCashAccount(ctx context.Context, _ *mcp.CallToolRequest, in cardRefIn) (*mcp.CallToolResult, msgOut, error) {
	a, err := t.svcFor(ctx).DeleteCashAccount(in.ID)
	if err != nil {
		return nil, msgOut{}, toolErr(err)
	}
	return nil, msgOut{Message: "conta " + a.Name + " excluída"}, nil
}
