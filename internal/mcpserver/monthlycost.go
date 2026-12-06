package mcpserver

import (
	"context"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"controle-gastos/internal/app"
	"controle-gastos/internal/finance"
)

type monthlyCostIn struct {
	Month string `json:"month,omitempty" jsonschema:"mês AAAA-MM; padrão: mês atual"`
}

type costLineOut struct {
	Kind        string    `json:"kind" jsonschema:"recorrente (id de recorrência), parcela ou divida (id de lançamento), diluida (id da compra diluída)"`
	ID          int64     `json:"id"`
	Name        string    `json:"name"`
	Category    string    `json:"category,omitempty"`
	Amount      moneyOut  `json:"amount" jsonschema:"quanto pesa no mês"`
	Parcel      string    `json:"parcel,omitempty" jsonschema:"parcela n/N"`
	Until       string    `json:"until,omitempty" jsonschema:"último mês AAAA-MM em que pesa; vazio = sem fim"`
	Total       *moneyOut `json:"total,omitempty" jsonschema:"compra diluída: valor total em reais"`
	Months      int       `json:"months,omitempty" jsonschema:"compra diluída: em quantos meses"`
	Start       string    `json:"start,omitempty" jsonschema:"compra diluída: primeiro mês"`
	Transaction int64     `json:"transaction_id,omitempty" jsonschema:"compra diluída: o lançamento; ausente = paga fora do app"`
	Currency    string    `json:"currency,omitempty"`
	OrigAmount  float64   `json:"orig_amount,omitempty" jsonschema:"compra diluída em outra moeda: valor nela"`
}

type dailyOut struct {
	Average moneyOut   `json:"average"`
	Months  []string   `json:"months" jsonschema:"meses fechados amostrados"`
	Samples []moneyOut `json:"samples" jsonschema:"gasto do dia a dia de cada mês amostrado, mesma ordem"`
}

type monthlyCostOut struct {
	Month       string        `json:"month"`
	Total       moneyOut      `json:"total" jsonschema:"custo estimado do mês: fixos + parcelas + diluídas + dia a dia"`
	Fixed       moneyOut      `json:"fixed" jsonschema:"recorrências (equivalente mensal), parcelas marcadas como gasto fixo e pagamentos de dívida"`
	Parcels     moneyOut      `json:"parcels" jsonschema:"as outras parcelas que caem no mês"`
	Spread      moneyOut      `json:"spread" jsonschema:"parte do mês das compras diluídas"`
	Daily       *dailyOut     `json:"daily,omitempty" jsonschema:"média do gasto do dia a dia (sem parcelas, diluídas, fixos e cobranças com o nome de uma recorrência); ausente sem 3 meses de histórico"`
	Income      moneyOut      `json:"recurring_income" jsonschema:"receitas recorrentes do mês"`
	Left        moneyOut      `json:"left" jsonschema:"renda recorrente menos o custo"`
	FixedItems  []costLineOut `json:"fixed_items"`
	ParcelItems []costLineOut `json:"parcel_items"`
	SpreadItems []costLineOut `json:"spread_items"`
}

func costLine(l finance.CostLine) costLineOut {
	o := costLineOut{Kind: l.Kind, ID: l.ID, Name: l.Name, Category: l.Category, Amount: money(l.Amount)}
	if l.Of > 1 {
		o.Parcel = fmt.Sprintf("%d/%d", l.N, l.Of)
	}
	if l.Until != 0 {
		o.Until = l.Until.String()
	}
	if l.Kind == finance.CostSpread {
		sp := l.Spread
		o.Total, o.Months, o.Start, o.Transaction = ptr(money(sp.Amount)), sp.Months, sp.Start.String(), sp.TxID
		if sp.Foreign() {
			o.Currency, o.OrigAmount = sp.Currency, float64(sp.OrigAmount)/100
		}
	}
	return o
}

func (t *tools) getMonthlyCost(ctx context.Context, _ *mcp.CallToolRequest, in monthlyCostIn) (*mcp.CallToolResult, monthlyCostOut, error) {
	m, err := month(in.Month)
	if err != nil {
		return nil, monthlyCostOut{}, err
	}
	c, err := t.svcFor(ctx).MonthlyCost(m)
	if err != nil {
		return nil, monthlyCostOut{}, toolErr(err)
	}
	out := monthlyCostOut{Month: c.Month.String(), Total: money(c.Total), Fixed: money(c.FixedTotal), Parcels: money(c.ParcTotal),
		Spread: money(c.SpreadTot), Income: money(c.Income), Left: money(c.Left()),
		FixedItems: []costLineOut{}, ParcelItems: []costLineOut{}, SpreadItems: []costLineOut{}}
	if c.DailyOK {
		d := &dailyOut{Average: money(c.Daily.Average)}
		for i, mm := range c.Daily.Months {
			d.Months, d.Samples = append(d.Months, mm.String()), append(d.Samples, money(c.Daily.Samples[i]))
		}
		out.Daily = d
	}
	for _, l := range c.Fixed {
		out.FixedItems = append(out.FixedItems, costLine(l))
	}
	for _, l := range c.Parcels {
		out.ParcelItems = append(out.ParcelItems, costLine(l))
	}
	for _, l := range c.Spreads {
		out.SpreadItems = append(out.SpreadItems, costLine(l))
	}
	return nil, out, nil
}

type spreadIn struct {
	ID            int64   `json:"id,omitempty" jsonschema:"para alterar uma compra diluída (spread_items[].id)"`
	TransactionID int64   `json:"transaction_id,omitempty" jsonschema:"o gasto lançado a diluir (o valor vem dele); diluir de novo o mesmo lançamento altera a diluição"`
	Description   string  `json:"description,omitempty" jsonschema:"obrigatória sem transaction_id; padrão: a do lançamento"`
	Amount        float64 `json:"amount,omitempty" jsonschema:"sem transaction_id: valor da compra na moeda dela"`
	Currency      string  `json:"currency,omitempty" jsonschema:"sem transaction_id: moeda (USD, EUR...); padrão reais"`
	FXRate        float64 `json:"fx_rate,omitempty" jsonschema:"reais por unidade; padrão: PTAX de hoje"`
	Months        int     `json:"months" jsonschema:"em quantos meses diluir (2 a 120): 12 para um ano, 24 para dois"`
	Start         string  `json:"start,omitempty" jsonschema:"primeiro mês AAAA-MM; padrão: o mês da compra (ou o atual, sem transaction_id)"`
}

type spreadOut struct {
	ID      int64    `json:"id"`
	Total   moneyOut `json:"total"`
	Monthly moneyOut `json:"monthly"`
	Start   string   `json:"start"`
	Last    string   `json:"last"`
	Message string   `json:"message"`
}

func (t *tools) spreadPurchase(ctx context.Context, _ *mcp.CallToolRequest, in spreadIn) (*mcp.CallToolResult, spreadOut, error) {
	start, err := month(in.Start)
	if err != nil {
		return nil, spreadOut{}, err
	}
	sp, err := t.svcFor(ctx).SaveSpread(app.SpreadIn{ID: in.ID, TxID: in.TransactionID, Description: in.Description,
		Amount: finance.FromReais(in.Amount), Currency: in.Currency, FXRate: in.FXRate, Months: in.Months, Start: start})
	if err != nil {
		return nil, spreadOut{}, toolErr(err)
	}
	return nil, spreadOut{ID: sp.ID, Total: money(sp.Amount), Monthly: money(sp.Monthly()), Start: sp.Start.String(), Last: sp.Last().String(),
		Message: fmt.Sprintf("%s diluída em %d meses, de %s a %s", sp.Description, sp.Months, sp.Start.Label(), sp.Last().Label())}, nil
}

func (t *tools) deleteSpread(ctx context.Context, _ *mcp.CallToolRequest, in idIn) (*mcp.CallToolResult, msgOut, error) {
	if err := t.svcFor(ctx).DeleteSpread(in.ID); err != nil {
		return nil, msgOut{}, toolErr(err)
	}
	return nil, msgOut{Message: "a compra não é mais diluída (o lançamento, se houver, continua)"}, nil
}

type setFixedIn struct {
	ID    int64 `json:"id" jsonschema:"id do gasto (uma parcela marca todas as parcelas da mesma compra)"`
	Fixed bool  `json:"fixed" jsonschema:"true = gasto fixo; false = volta a ser do dia a dia"`
}

type setFixedOut struct {
	Changed int    `json:"changed" jsonschema:"lançamentos alterados"`
	Message string `json:"message"`
}

func (t *tools) setFixedExpense(ctx context.Context, _ *mcp.CallToolRequest, in setFixedIn) (*mcp.CallToolResult, setFixedOut, error) {
	n, err := t.svcFor(ctx).SetFixed(in.ID, in.Fixed)
	if err != nil {
		return nil, setFixedOut{}, toolErr(err)
	}
	msg := fmt.Sprintf("%d lançamento(s) agora são gasto fixo", n)
	if !in.Fixed {
		msg = fmt.Sprintf("%d lançamento(s) deixaram de ser gasto fixo", n)
	}
	return nil, setFixedOut{Changed: n, Message: msg}, nil
}
