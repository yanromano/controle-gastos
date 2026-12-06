package web

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"controle-gastos/internal/app"
	"controle-gastos/internal/db"
	"controle-gastos/internal/finance"
)

// shortMonth is "nov/26": short enough for chart axes, unambiguous across years.
func shortMonth(m finance.Month) string {
	l := m.Label()
	return l[:len(l)-4] + l[len(l)-2:]
}

// ---------- dashboard ----------

type catTotal struct {
	Name   string
	Bucket finance.Bucket // group holding most of the category's money (bar color)
	Total  int64
	Count  int
	groups map[finance.Bucket]int64
	// Avg is the category's average over the closed months before (0 = no
	// usual value); Delta is Total against it, set only for closed months.
	Avg   int64
	Delta float64
}

// catDeltaMin is the smallest change against the usual value worth flagging.
const catDeltaMin = 0.15

// Notable says the month differs enough from the usual value to flag it.
func (c catTotal) Notable() bool { return c.DeltaAbs() >= catDeltaMin }

func (c catTotal) DeltaAbs() float64 { return max(c.Delta, -c.Delta) }

// topCats is how many categories the home page lists before "Outras".
const topCats = 8

// withHistory sets each category's usual value: the same average as Gastos,
// the MCP and the forecast (app.MonthCategories: the closed months before).
// The delta is only meaningful for a closed month (a partial one is always
// "below").
func withHistory(cats []catTotal, cm app.CategoryMonth, sel, cur finance.Month) {
	avg := map[string]int64{}
	for _, c := range cm.Cats {
		avg[c.Name] = c.Avg
	}
	for i := range cats {
		c := &cats[i]
		c.Avg = avg[c.Name]
		if sel < cur && c.Avg > 0 {
			c.Delta = float64(c.Total-c.Avg) / float64(c.Avg)
		}
	}
}

// topCategories keeps the n largest and folds the rest into one "Outras" row.
func topCategories(cats []catTotal, n int) []catTotal {
	if len(cats) <= n+1 {
		return cats
	}
	rest := catTotal{Name: fmt.Sprintf("Outras (%d)", len(cats)-n), Bucket: "resto"} // neutral bar
	for _, c := range cats[n:] {
		rest.Total += c.Total
		rest.Count += c.Count
	}
	return append(cats[:n:n], rest)
}

// catMax is the longest bar: a category's total or usual value.
func catMax(cats []catTotal) int64 {
	var m int64
	for _, c := range cats {
		m = max(m, c.Total, c.Avg)
	}
	return m
}

func byCategory(es []finance.Entry) []catTotal {
	idx := map[string]int{}
	var out []catTotal
	for _, e := range es {
		i, ok := idx[e.Category]
		if !ok {
			i = len(out)
			idx[e.Category] = i
			out = append(out, catTotal{Name: e.Category, groups: map[finance.Bucket]int64{}})
		}
		out[i].Total += e.Amount
		out[i].Count++
		out[i].groups[e.Group()] += e.Amount
	}
	for i := range out {
		for _, b := range []finance.Bucket{finance.Card, finance.Fixed, finance.Other} {
			if out[i].Bucket == "" || out[i].groups[b] > out[i].groups[out[i].Bucket] {
				out[i].Bucket = b
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Total > out[j].Total })
	return out
}

// payTotal is the month's spending paid one way (Análise tab).
type payTotal struct {
	Method finance.PaymentMethod
	Total  int64
	Pct    float64
}

func byPayment(es []finance.Entry, total int64) []payTotal {
	sums := map[finance.PaymentMethod]int64{}
	for _, e := range es {
		sums[e.Payment] += e.Amount
	}
	var out []payTotal
	for _, p := range finance.PaymentMethods {
		if sums[p] > 0 {
			out = append(out, payTotal{Method: p, Total: sums[p], Pct: ratioOf(sums[p], total)})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Total > out[j].Total })
	return out
}

func filter(es []finance.Entry, keep func(finance.Entry) bool) []finance.Entry {
	var out []finance.Entry
	for _, e := range es {
		if keep(e) {
			out = append(out, e)
		}
	}
	return out
}

func reais(c int64) float64 { return float64(c) / 100 }

func (s *Server) dashboard(w http.ResponseWriter, r *http.Request) {
	sel := s.monthParam(r)
	o, err := svcOf(r).Overview(sel)
	if err != nil {
		s.fail(w, err)
		return
	}
	_, hasData, _ := svcOf(r).Store().FirstTxDate()
	budget, err := svcOf(r).Budget(0) // the budget is always now: purchases, not the month on screen
	if err != nil {
		s.fail(w, err)
		return
	}
	var budHow page // how the budget is computed, with the categories that count
	if budget.Set {
		bd, err := svcOf(r).BudgetBreakdown(0)
		if err != nil {
			s.fail(w, err)
			return
		}
		cats, err := svcOf(r).CategoryList(finance.Expense)
		if err != nil {
			s.fail(w, err)
			return
		}
		budHow = page{"Rows": budgetRows(cats, bd), "Counted": bd.Counted(), "Left": bd.Left(), "Fixed": bd.Fixed, "Debt": bd.Debt}
	}
	today, cur := o.Today, finance.MonthOf(o.Today)
	selSum, flow, flowRows := o.Summary, o.Flow, o.FlowRows
	var pastRows, nextRows []finance.FlowMonth
	for _, fm := range flowRows {
		if fm.Past {
			pastRows = append(pastRows, fm)
		} else {
			nextRows = append(nextRows, fm)
		}
	}

	monthEntries := filter(o.Entries, func(e finance.Entry) bool { return e.Month() == sel })
	expCats := byCategory(filter(monthEntries, func(e finance.Entry) bool { return e.Kind == finance.Expense && !e.Transfer() }))
	catMonth, err := svcOf(r).MonthCategories(finance.Expense, sel)
	if err != nil {
		s.fail(w, err)
		return
	}
	withHistory(expCats, catMonth, sel, cur)
	expCats = topCategories(expCats, topCats)
	var projectedCount int
	for _, e := range monthEntries {
		if e.Projected {
			projectedCount++
		}
	}

	type chartData struct {
		FlowX []string  `json:"flowX"` // daily projected balance
		FlowY []float64 `json:"flowY"`
		// per month, history + committed future (Cartão / Fixos / Outros vs entradas)
		ComX    []string  `json:"comX"`
		ComPast []bool    `json:"comPast"`
		ComIn   []float64 `json:"comIn"`
		// with the forecast on, the bars are Fixos e dívidas / Dia a dia / Acima da média
		ComBars []comBar `json:"comBars"`
		// KPI sparklines: income and expenses of the months up to the one on screen
		KpiX   []string  `json:"kpiX"`
		KpiIn  []float64 `json:"kpiIn"`
		KpiOut []float64 `json:"kpiOut"`
		// budget pace: purchases per day of the month and of the week
		Bud *budChart `json:"bud,omitempty"`
	}
	var cd chartData
	if end := monthIndex(flowRows, sel); end >= 0 {
		for _, fm := range flowRows[max(0, end-kpiMonths+1) : end+1] {
			cd.KpiX = append(cd.KpiX, shortMonth(fm.Month))
			cd.KpiIn = append(cd.KpiIn, reais(fm.In))
			cd.KpiOut = append(cd.KpiOut, reais(fm.Out))
		}
	}
	if budget.Set {
		cd.Bud = newBudChart(budget.Budget)
	}
	for _, p := range flow.Points {
		cd.FlowX = append(cd.FlowX, p.Date.Format("2006-01-02"))
		cd.FlowY = append(cd.FlowY, reais(p.Balance))
	}
	avg := o.Forecast.Average()
	rows := make([]flowRow, len(flowRows))
	for i, fm := range flowRows {
		rows[i] = newFlowRow(fm, avg, o.Forecast.Active())
	}
	if o.Forecast.Active() {
		cd.ComBars = []comBar{{Label: "Fixos e dívidas", Color: "fixed"}, {Label: "Dia a dia", Color: "other"}, {Label: "Acima da média", Color: "expense"}}
	} else {
		cd.ComBars = []comBar{{Label: "Cartão", Color: "card"}, {Label: "Fixos", Color: "fixed"}, {Label: "Outros", Color: "other"}}
	}
	for i, fm := range flowRows {
		cd.ComX = append(cd.ComX, shortMonth(fm.Month))
		cd.ComPast = append(cd.ComPast, fm.Past)
		cd.ComIn = append(cd.ComIn, reais(fm.In))
		vals := []int64{fm.Card, fm.Fixed, fm.Other}
		if o.Forecast.Active() {
			r := rows[i]
			vals = []int64{r.Committed(), r.Daily, r.Above}
		}
		for k, v := range vals {
			cd.ComBars[k].Data = append(cd.ComBars[k].Data, reais(v))
		}
	}
	pastTot, nextTot := sumRows(rows, true), sumRows(rows, false)
	// the selected month's cash: start, after the salary, lowest, end
	var selFlow *finance.FlowMonth
	hasMoved := false
	for i := range flowRows {
		if flowRows[i].Month == sel {
			selFlow = &flowRows[i]
		}
		hasMoved = hasMoved || flowRows[i].Moved != 0
	}
	// crypto and other assets: shown with the cash as the net worth, never in it
	nonCash, err := svcOf(r).NonCashTotal()
	if err != nil {
		s.fail(w, err)
		return
	}

	s.render(w, r, "dashboard", page{
		"Title": "Início", "Month": sel, "Prev": sel.Add(-1), "Next": sel.Add(1), "Current": cur, "Welcome": !hasData, "Budget": budget, "BudHow": budHow,
		"Today": today, "Sum": selSum, "HasCards": svcOf(r).CardsEnabled(), "Snap": o.Snapshot, "Flow": flow, "Cash": o.Cash,
		"FlowRows": rows, "PastTot": pastTot, "NextTot": nextTot, "SelFlow": selFlow, "HasMoved": hasMoved,
		"PastN": len(pastRows), "NextN": len(nextRows),
		"ExpCats": expCats, "CatMax": catMax(expCats), "CatAvg": catMonth, "CatClosed": sel < cur, "ProjectedCount": projectedCount, "Chart": cd,
		"Fc": o.Forecast, "FcEnd": fcEnd(o.Forecast), "NonCash": nonCash, "Patrimony": flow.Current + nonCash,
	})
}

// kpiMonths is how many months the income and expense sparklines show.
const kpiMonths = 6

func monthIndex(rows []finance.FlowMonth, m finance.Month) int {
	for i, fm := range rows {
		if fm.Month == m {
			return i
		}
	}
	return -1
}

// budChart is the budget's pace for the charts, in reais.
type budChart struct {
	Days      int        `json:"days"`      // days in the month
	Daily     []float64  `json:"daily"`     // purchases per day, day 1 through today
	Target    float64    `json:"target"`    // monthly target
	Projected float64    `json:"projected"` // month-end estimate
	Week      [7]float64 `json:"week"`      // purchases per weekday, Monday first
	WeekQuota float64    `json:"weekQuota"`
	WeekToday int        `json:"weekToday"` // today's weekday, Monday = 0
	WeekStart string     `json:"weekStart"` // YYYY-MM-DD
}

func newBudChart(b finance.Budget) *budChart {
	c := &budChart{Days: b.Month.Last().Day(), Target: reais(b.Target), Projected: reais(b.Projected),
		WeekQuota: reais(b.WeekQuota), WeekToday: len(b.Daily) - 1}
	for _, v := range b.Daily {
		c.Daily = append(c.Daily, reais(v))
	}
	for i, v := range b.WeekDaily {
		c.Week[i] = reais(v)
	}
	if !b.WeekStart.IsZero() {
		c.WeekStart = b.WeekStart.Format("2006-01-02")
		c.WeekToday = int(b.Month.First().AddDate(0, 0, len(b.Daily)-1).Sub(b.WeekStart).Hours() / 24)
	}
	return c
}

// comBar is one stacked bar series of the monthly flow chart.
type comBar struct {
	Label string    `json:"label"`
	Color string    `json:"color"` // theme color key in dashboard.js
	Data  []float64 `json:"data"`
}

// flowRow is a month of the cash-flow table. With the forecast on it splits
// the expenses into fixed bills and debts (Committed), day-to-day spending
// shown as the average (Daily) and what is already launched above it.
type flowRow struct {
	finance.FlowMonth
	Daily int64
	Above int64
}

func newFlowRow(fm finance.FlowMonth, avg int64, forecast bool) flowRow {
	r := flowRow{FlowMonth: fm, Daily: fm.DayToDay()}
	if forecast && !fm.Past {
		r.Above = fm.AboveAverage(avg)
		r.Daily -= r.Above
	}
	return r
}

// sumRows adds up the past (or current and future) rows.
func sumRows(rows []flowRow, past bool) flowRow {
	var fms []finance.FlowMonth
	var t flowRow
	for _, r := range rows {
		if r.Past == past {
			fms = append(fms, r.FlowMonth)
			t.Daily += r.Daily
			t.Above += r.Above
		}
	}
	t.FlowMonth = finance.SumFlow(fms)
	return t
}

// fcEnd is the last month of the cash projected keeping the average.
func fcEnd(f app.ForecastView) *finance.FlowMonth {
	if n := len(f.Flow.Months); n > 0 {
		return &f.Flow.Months[n-1]
	}
	return nil
}

// saveForecast turns the spending forecast on or off.
func (s *Server) saveForecast(w http.ResponseWriter, r *http.Request) {
	on, err := app.ParseForecast(r.FormValue("mode"))
	if err != nil {
		s.fail(w, err)
		return
	}
	if err := svcOf(r).SetForecast(on); err != nil {
		s.fail(w, err)
		return
	}
	msg := "Previsão de gastos desativada"
	if on {
		msg = "Previsão de gastos ativada: cada mês conta a média do seu gasto do dia a dia"
	}
	to := "/?msg=" + url.QueryEscape(msg)
	if m, err := finance.ParseMonth(r.FormValue("mes")); err == nil {
		to = "/?mes=" + m.String() + "&msg=" + url.QueryEscape(msg)
	}
	http.Redirect(w, r, to+"#fluxo", http.StatusSeeOther)
}

func ratioOf(a, b int64) float64 {
	if b == 0 {
		return 0
	}
	return float64(a) / float64(b)
}

func (s *Server) saveCash(w http.ResponseWriter, r *http.Request) {
	date, _ := finance.ParseDate(r.FormValue("date")) // zero = today
	if err := r.ParseForm(); err != nil {
		badRequest(w, "formulário inválido")
		return
	}
	// with cash accounts the form sends one balance per account (acct_<id>)
	balances := map[int64]int64{}
	for k, vs := range r.PostForm {
		id, ok := strings.CutPrefix(k, "acct_")
		if !ok || len(vs) == 0 || strings.TrimSpace(vs[0]) == "" {
			continue
		}
		n, err := strconv.ParseInt(id, 10, 64)
		if err != nil {
			continue
		}
		v, err := finance.ParseMoney(vs[0])
		if err != nil {
			badRequest(w, "valor inválido")
			return
		}
		balances[n] = v
	}
	if len(balances) > 0 {
		if _, err := svcOf(r).SetCashBalances(date, balances, r.FormValue("note")); err != nil {
			s.fail(w, err)
			return
		}
	} else {
		amount, err := finance.ParseMoney(r.FormValue("amount"))
		if err != nil {
			badRequest(w, err.Error())
			return
		}
		if _, err := svcOf(r).SetCash(date, amount, r.FormValue("note")); err != nil {
			s.fail(w, err)
			return
		}
	}
	http.Redirect(w, r, "/?msg="+url.QueryEscape("Caixa atualizado"), http.StatusSeeOther)
}

func (s *Server) saveCashAccount(w http.ResponseWriter, r *http.Request) {
	pct, err := strconv.ParseFloat(strings.Replace(strings.TrimSpace(r.FormValue("cdi_pct")), ",", ".", 1), 64)
	if err != nil && strings.TrimSpace(r.FormValue("cdi_pct")) != "" {
		badRequest(w, "percentual do CDI inválido")
		return
	}
	in := app.CashAccountIn{Name: r.FormValue("name"), CDIPct: pct}
	if r.PathValue("id") != "" {
		if in.ID, err = pathID(r); err != nil {
			http.NotFound(w, r)
			return
		}
	}
	if _, err := svcOf(r).SaveCashAccount(in); err != nil {
		s.fail(w, err)
		return
	}
	profileDone(w, r, tabPrefs, "Conta "+strings.TrimSpace(in.Name)+" salva")
}

// cashAccountSources links a cash account to Open Finance balances.
func (s *Server) cashAccountSources(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		badRequest(w, "formulário inválido")
		return
	}
	srcs := r.PostForm["source"]
	if err := svcOf(r).SetCashAccountSources(id, srcs); err != nil {
		s.fail(w, err)
		return
	}
	msg := "A conta volta a ser informada à mão"
	if len(srcs) > 0 {
		msg = "A conta agora segue o saldo do Open Finance"
	}
	profileDone(w, r, tabPrefs, msg)
}

func (s *Server) deleteCashAccount(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	a, err := svcOf(r).DeleteCashAccount(id)
	if err != nil {
		s.fail(w, err)
		return
	}
	profileDone(w, r, tabPrefs, "Conta "+a.Name+" excluída")
}

// ---------- receitas / gastos ----------

func kindPath(k finance.Kind) string {
	if k == finance.Income {
		return "/receitas"
	}
	return "/gastos"
}

func (s *Server) list(kind finance.Kind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		today := s.today()
		mes := s.monthParam(r)
		entries, skipped, err := svcOf(r).Store().Entries(mes.Add(-1), mes)
		if err != nil {
			s.fail(w, err)
			return
		}
		ofKind := func(e finance.Entry) bool { return e.Kind == kind }
		cur := filter(entries, func(e finance.Entry) bool { return ofKind(e) && e.Month() == mes })
		prev := filter(entries, func(e finance.Entry) bool { return ofKind(e) && e.Month() == mes.Add(-1) })
		skipped = filter(skipped, func(e finance.Entry) bool { return ofKind(e) && e.Month() == mes })

		var total, prevTotal, projected, moved int64
		buckets := map[finance.Bucket]int64{}
		for _, e := range cur {
			if e.Transfer() { // between own accounts: listed, not in the totals
				moved += e.Amount
				continue
			}
			total += e.Amount
			buckets[e.Group()] += e.Amount
			if e.Projected {
				projected += e.Amount
			}
		}
		type bucketRow struct {
			Key   finance.Bucket
			Label string
			Total int64
			Pct   float64
		}
		var split []bucketRow
		for _, b := range []struct {
			k finance.Bucket
			l string
		}{{finance.Card, "Cartão de crédito"}, {finance.Fixed, "Fixos"}, {finance.Other, "Outros"}} {
			split = append(split, bucketRow{Key: b.k, Label: b.l, Total: buckets[b.k], Pct: ratioOf(buckets[b.k], total)})
		}
		for _, e := range prev {
			if !e.Transfer() {
				prevTotal += e.Amount
			}
		}
		cats, err := svcOf(r).Store().Categories(kind)
		if err != nil {
			s.fail(w, err)
			return
		}
		var debts []db.Debt
		if kind == finance.Expense {
			if debts, err = svcOf(r).Store().Debts(today); err != nil {
				s.fail(w, err)
				return
			}
		}
		defDate := mes.First()
		if finance.MonthOf(today) == mes {
			defDate = today
		}
		title := "Gastos"
		if kind == finance.Income {
			title = "Receitas"
		}
		// the list opens on the entries; the charts live on the "Análise" tab
		analysis := r.URL.Query().Get("ver") == "analise"
		var chart app.CategoryChart
		if analysis {
			if chart, err = svcOf(r).CategoryReport(kind, mes); err != nil {
				s.fail(w, err)
				return
			}
		}

		cats6, err := svcOf(r).MonthCategories(kind, mes)
		if err != nil {
			s.fail(w, err)
			return
		}
		// ?cat= narrows the list to one category (the bars link to it)
		catSel := r.URL.Query().Get("cat")
		shown := cur
		var shownTotal int64
		if catSel != "" {
			shown = filter(cur, func(e finance.Entry) bool { return e.Category == catSel })
		}
		for _, e := range shown {
			if !e.Transfer() || catSel != "" {
				shownTotal += e.Amount
			}
		}
		back, nav := kindPath(kind)+"?mes="+mes.String(), kindPath(kind)
		if analysis {
			nav += "?ver=analise"
		} else if catSel != "" { // the month arrows keep the category
			back += "&cat=" + url.QueryEscape(catSel)
			nav += "?cat=" + url.QueryEscape(catSel)
		}
		s.render(w, r, "list", page{
			"Title": title, "Kind": string(kind), "IsIncome": kind == finance.Income, "Path": kindPath(kind),
			"Month": mes, "Prev": mes.Add(-1), "Next": mes.Add(1), "Today": today, "Current": finance.MonthOf(today),
			"Entries": cur, "Skipped": skipped, "Total": total, "PrevTotal": prevTotal, "Diff": total - prevTotal, "Moved": moved,
			"Projected": projected, "Real": total - projected, "ByCat": cats6.Cats, "MaxCat": cats6.Max(), "CatMonth": cats6, "Split": split,
			"ByPayment": byPayment(cur, total), "Rows": catRows(shown, catSel != ""),
			"Cat": catSel, "Shown": len(shown), "ShownTotal": shownTotal, "Base": kindPath(kind) + "?mes=" + mes.String(), "NavBase": nav,
			"Categories": cats, "Debts": debts, "DefaultDate": defDate, "Cards": activeCards(r),
			"NewRec": finance.Recurrence{Interval: 1, EndMode: finance.EndNever},
			"Back":   back,
			"Chart":  chart, "Analysis": analysis,
		})
	}
}

// categoryFromForm reads the selected category, or "new_category" (created if missing).
func categoryFromForm(r *http.Request) app.CategoryRef {
	if name := strings.TrimSpace(r.FormValue("new_category")); name != "" {
		return app.CategoryRef{Name: name, Create: true}
	}
	return app.CategoryRef{ID: formID(r, "category_id")}
}

// txFromForm reads the fields shared by the create and edit forms.
func txFromForm(r *http.Request, kind finance.Kind) (app.TxIn, error) {
	in := app.TxIn{Kind: kind, Category: categoryFromForm(r), Description: r.FormValue("description"), DebtID: formID(r, "debt_id")}
	var err error
	if in.Payment, err = app.ParsePaymentMethod(r.FormValue("payment_method")); err != nil {
		return in, err
	}
	in.CardID = formID(r, "card_id")
	in.Installments = formInt(r, "installments", 0)
	if in.Date, err = finance.ParseDate(r.FormValue("date")); err != nil {
		return in, fmt.Errorf("data inválida")
	}
	if in.Amount, err = finance.ParseMoney(r.FormValue("amount")); err != nil {
		return in, fmt.Errorf("valor inválido")
	}
	in.Currency = r.FormValue("currency")
	if in.FXRate, err = parseFXRate(r.FormValue("fx_rate")); err != nil {
		return in, err
	}
	return in, nil
}

func (s *Server) createTx(w http.ResponseWriter, r *http.Request) {
	kind, err := app.ParseKind(r.FormValue("kind"))
	if err != nil {
		badRequest(w, err.Error())
		return
	}
	in, err := txFromForm(r, kind)
	if err != nil {
		badRequest(w, err.Error())
		return
	}
	// from the "+" pop-up on another page, stay on that page
	dest := localBack(r.FormValue("back"), kindPath(kind)+"?mes="+finance.MonthOf(in.Date).String())
	if r.FormValue("repeat") == "on" {
		sched, err := recurrenceFromForm(r)
		if err != nil {
			badRequest(w, err.Error())
			return
		}
		if _, err := svcOf(r).RecurrenceFromTx(in, sched); err != nil {
			s.fail(w, err)
			return
		}
		http.Redirect(w, r, withMsg(dest, "Recorrência criada — já aparece nos meses seguintes"), http.StatusSeeOther)
		return
	}
	if _, err := svcOf(r).AddTx(in); err != nil {
		s.fail(w, err)
		return
	}
	http.Redirect(w, r, withMsg(dest, "Lançamento salvo"), http.StatusSeeOther)
}

func (s *Server) editTxPage(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	tx, err := svcOf(r).Store().Tx(id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	cats, err := svcOf(r).Store().Categories(tx.Kind)
	if err != nil {
		s.fail(w, err)
		return
	}
	debts, _ := svcOf(r).Store().Debts(s.today())
	var rec *finance.Recurrence
	if tx.RecurrenceID != 0 {
		if rr, err := svcOf(r).Store().Recurrence(tx.RecurrenceID); err == nil {
			rec = &rr
		}
	}
	var spread *finance.Spread
	if spreads, err := svcOf(r).Spreads(); err == nil {
		for i := range spreads {
			if spreads[i].TxID == tx.ID {
				spread = &spreads[i]
			}
		}
	}
	s.render(w, r, "edit_tx", page{
		"Title": "Editar lançamento", "Tx": tx, "Categories": cats, "Debts": debts, "Rec": rec, "Cards": activeCards(r), "Spread": spread,
		"IsIncome": tx.Kind == finance.Income,
		"Back":     localBack(r.URL.Query().Get("back"), kindPath(tx.Kind)+"?mes="+finance.MonthOf(tx.Date).String()),
	})
}

func (s *Server) updateTx(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	in, err := txFromForm(r, "")
	if err != nil {
		badRequest(w, err.Error())
		return
	}
	tx, err := svcOf(r).UpdateTx(id, in)
	if err != nil {
		s.fail(w, err)
		return
	}
	http.Redirect(w, r, kindPath(tx.Kind)+"?mes="+finance.MonthOf(tx.Date).String()+"&msg="+url.QueryEscape("Lançamento atualizado"), http.StatusSeeOther)
}

func (s *Server) deleteTx(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if _, err := svcOf(r).DeleteTx(id); err != nil {
		s.fail(w, err)
		return
	}
	back(w, r, "/gastos")
}

func occurrenceFromForm(r *http.Request) (int64, finance.Month) {
	m, _ := finance.ParseMonth(r.FormValue("month")) // zero → validation error in the service
	return formID(r, "rec_id"), m
}

func (s *Server) confirmOccurrence(w http.ResponseWriter, r *http.Request) {
	id, m := occurrenceFromForm(r)
	var amount int64
	if v := r.FormValue("amount"); v != "" {
		var err error
		if amount, err = finance.ParseMoney(v); err != nil || amount <= 0 {
			badRequest(w, "valor inválido")
			return
		}
	}
	date, _ := finance.ParseDate(r.FormValue("date")) // zero = the recurrence's day
	if _, err := svcOf(r).ConfirmOccurrence(id, m, amount, date, app.SourceManual); err != nil {
		s.fail(w, err)
		return
	}
	rec, _ := svcOf(r).Recurrence(id)
	back(w, r, kindPath(rec.Kind))
}

func (s *Server) skipOccurrence(w http.ResponseWriter, r *http.Request) {
	rec, err := svcOf(r).SkipOccurrence(occurrenceFromForm(r))
	if err != nil {
		s.fail(w, err)
		return
	}
	back(w, r, kindPath(rec.Kind))
}

func (s *Server) unskipOccurrence(w http.ResponseWriter, r *http.Request) {
	rec, err := svcOf(r).UnskipOccurrence(occurrenceFromForm(r))
	if err != nil {
		s.fail(w, err)
		return
	}
	back(w, r, kindPath(rec.Kind))
}

// ---------- recorrentes ----------

// recurrenceFromForm reads the periodicity / duration fields; the service validates them.
func recurrenceFromForm(r *http.Request) (app.RecIn, error) {
	rec := app.RecIn{Interval: formInt(r, "interval", 1), EndMode: r.FormValue("end_mode")}
	switch rec.EndMode {
	case finance.EndCount:
		rec.Count = formInt(r, "count", 0)
	case finance.EndUntil:
		end, err := finance.ParseMonth(r.FormValue("end"))
		if err != nil {
			return rec, fmt.Errorf("mês final inválido")
		}
		rec.End = end
	default:
		rec.EndMode = finance.EndNever
	}
	return rec, nil
}

type recRow struct {
	Rec     finance.Recurrence
	Next    []finance.Month
	Ended   bool
	ThisMon bool
	Editing bool
}

func (s *Server) recurrencesPage(w http.ResponseWriter, r *http.Request) {
	kind := finance.Expense
	if r.URL.Query().Get("tipo") == string(finance.Income) {
		kind = finance.Income
	}
	today := s.today()
	cur := finance.MonthOf(today)
	recs, err := svcOf(r).Store().Recurrences()
	if err != nil {
		s.fail(w, err)
		return
	}
	sel := s.monthParam(r)
	editID := formID(r, "editar")
	form := finance.Recurrence{Kind: kind, Interval: 1, Start: cur, Day: today.Day(), EndMode: finance.EndNever, Active: true, Payment: finance.OtherPay}
	var rows []recRow
	var thisMonth, monthlyEq int64
	for _, rc := range recs {
		if rc.Kind != kind || rc.Pending {
			continue
		}
		last, bounded := rc.LastMonth()
		row := recRow{Rec: rc, Next: rc.Next(cur, 3), Ended: bounded && last < cur, Editing: rc.ID == editID}
		row.ThisMon = len(rc.Months(sel, sel)) > 0
		if row.ThisMon {
			thisMonth += rc.Amount
		}
		if rc.Active && !row.Ended {
			monthlyEq += rc.MonthlyEquivalent()
		}
		if rc.ID == editID {
			form = rc
		}
		rows = append(rows, row)
	}
	cats, err := svcOf(r).Store().Categories(kind)
	if err != nil {
		s.fail(w, err)
		return
	}
	debts, err := svcOf(r).Store().Debts(today)
	if err != nil {
		s.fail(w, err)
		return
	}
	debtNames := map[int64]string{}
	for _, d := range debts {
		debtNames[d.ID] = d.Name
	}
	suggestions, err := svcOf(r).Suggestions()
	if err != nil {
		s.fail(w, err)
		return
	}
	s.render(w, r, "recurrences", page{
		"Suggestions": suggestions,
		"Title":       "Recorrentes", "Kind": string(kind), "IsIncome": kind == finance.Income,
		"Rows": rows, "ThisMonth": thisMonth, "MonthlyEq": monthlyEq, "Current": cur, "Month": sel,
		"Form": form, "Editing": editID != 0 && form.ID == editID, "Categories": cats,
		"Debts": debts, "DebtNames": debtNames, "Cards": activeCards(r),
	})
}

func (s *Server) saveRecurrence(w http.ResponseWriter, r *http.Request) {
	kind, err := app.ParseKind(r.FormValue("kind"))
	if err != nil {
		badRequest(w, err.Error())
		return
	}
	in, err := recurrenceFromForm(r)
	if err != nil {
		badRequest(w, err.Error())
		return
	}
	if r.PathValue("id") != "" {
		if in.ID, err = pathID(r); err != nil {
			http.NotFound(w, r)
			return
		}
	}
	in.Kind, in.Category = kind, categoryFromForm(r)
	in.Description = r.FormValue("description")
	if in.Amount, err = finance.ParseMoney(r.FormValue("amount")); err != nil {
		badRequest(w, "valor inválido")
		return
	}
	in.Day = formInt(r, "day", 1)
	if in.Start, err = finance.ParseMonth(r.FormValue("start")); err != nil {
		badRequest(w, "mês inicial inválido")
		return
	}
	in.Active = in.ID == 0 || r.FormValue("active") == "on"
	if kind == finance.Expense {
		in.DebtID = formID(r, "debt_id")
		if in.Payment, err = app.ParsePaymentMethod(r.FormValue("payment_method")); err != nil {
			s.fail(w, err)
			return
		}
		in.CardID = formID(r, "card_id")
	}
	if _, err := svcOf(r).SaveRecurrence(in); err != nil {
		s.fail(w, err)
		return
	}
	http.Redirect(w, r, "/recorrentes?tipo="+string(kind)+"&msg="+url.QueryEscape("Recorrência salva — meses atualizados"), http.StatusSeeOther)
}

func (s *Server) acceptRecurrence(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	rec, err := svcOf(r).AcceptRecurrence(id)
	if err != nil {
		s.fail(w, err)
		return
	}
	http.Redirect(w, r, "/recorrentes?tipo="+string(rec.Kind)+"&msg="+url.QueryEscape(rec.Description+" adicionado aos recorrentes — as próximas ocorrências já aparecem como previstas"), http.StatusSeeOther)
}

// suggestRecurrences proposes recurrences from what the history shows every
// month; they wait on this page for the person to add or dismiss.
func (s *Server) suggestRecurrences(w http.ResponseWriter, r *http.Request) {
	n, err := svcOf(r).SuggestRecurrences()
	if err != nil {
		s.fail(w, err)
		return
	}
	msg := "Nada novo que se repita todo mês no histórico"
	if n > 0 {
		msg = fmt.Sprintf("%d sugestão(ões) a partir do histórico: adicione ou descarte cada uma", n)
	}
	kind := r.FormValue("tipo")
	if kind != string(finance.Income) {
		kind = string(finance.Expense)
	}
	http.Redirect(w, r, "/recorrentes?tipo="+kind+"&msg="+url.QueryEscape(msg), http.StatusSeeOther)
}

func (s *Server) dismissRecurrence(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	rec, err := svcOf(r).DismissRecurrence(id)
	if err != nil {
		s.fail(w, err)
		return
	}
	http.Redirect(w, r, "/recorrentes?tipo="+string(rec.Kind)+"&msg="+url.QueryEscape("Sugestão descartada"), http.StatusSeeOther)
}

func (s *Server) deleteRecurrence(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	rec, err := svcOf(r).DeleteRecurrence(id)
	if err != nil {
		s.fail(w, err)
		return
	}
	http.Redirect(w, r, "/recorrentes?tipo="+string(rec.Kind)+"&msg="+url.QueryEscape("Recorrência excluída"), http.StatusSeeOther)
}

// ---------- dívidas ----------

// debtView adds the upcoming installments of a loan for the template.
type debtView struct {
	db.Debt
	Upcoming []finance.Installment
	Yearly   []yearPoint
}

type yearPoint struct {
	Year    int
	Balance int64
	BarPct  int
}

func (s *Server) debtsPage(w http.ResponseWriter, r *http.Request) {
	today := s.today()
	debts, err := svcOf(r).Store().Debts(today)
	if err != nil {
		s.fail(w, err)
		return
	}
	all, err := svcOf(r).Store().AllTransactions()
	if err != nil {
		s.fail(w, err)
		return
	}
	payments := map[int64][]finance.Entry{}
	for _, e := range all {
		if e.DebtID != 0 {
			payments[e.DebtID] = append(payments[e.DebtID], e)
		}
	}
	var totalInitial, totalCurrent, totalInterestLeft int64
	views := make([]debtView, 0, len(debts))
	for _, d := range debts {
		totalInitial += d.Initial
		totalCurrent += d.Current()
		v := debtView{Debt: d}
		if d.HasInterest() {
			totalInterestLeft += d.Status.InterestLeft
			sched := d.Loan.Schedule()
			for i := d.Status.Paid; i < len(sched) && len(v.Upcoming) < 12; i++ {
				v.Upcoming = append(v.Upcoming, sched[i])
			}
			// balance at the end of each year, for the long-term view
			for _, in := range sched {
				if in.Due.Month() == time.December || in.N == len(sched) {
					v.Yearly = append(v.Yearly, yearPoint{Year: in.Due.Year(), Balance: in.Balance, BarPct: barPct(in.Balance, d.Initial)})
				}
			}
		}
		views = append(views, v)
	}
	s.render(w, r, "debts", page{
		"Title": "Dívidas", "Debts": views, "Payments": payments, "Today": today,
		"TotalInitial": totalInitial, "TotalCurrent": totalCurrent, "TotalPaidOff": totalInitial - totalCurrent,
		"TotalInterestLeft": totalInterestLeft, "EditID": formID(r, "editar"),
	})
}

// parseRate accepts "0,9631393" or "0.9631393" (% ao mês).
func parseRate(v string) (float64, error) {
	v = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(v), "%"))
	v = strings.Replace(v, ",", ".", 1)
	return strconv.ParseFloat(v, 64)
}

// debtFromForm parses the debt form; ranges are validated by the service.
func debtFromForm(r *http.Request) (db.DebtInput, error) {
	in := db.DebtInput{Name: r.FormValue("name"), System: r.FormValue("system")}
	var err error
	if in.Initial, err = finance.ParseMoney(r.FormValue("initial")); err != nil {
		return in, fmt.Errorf("nome e valor inicial são obrigatórios")
	}
	if in.System != finance.LoanSAC && in.System != finance.LoanPrice {
		return in, nil
	}
	if in.MonthlyRate, err = parseRate(r.FormValue("rate")); err != nil {
		return in, fmt.Errorf("taxa mensal inválida")
	}
	in.Term = formInt(r, "term", 0)
	if in.FirstDue, err = finance.ParseDate(r.FormValue("first_due")); err != nil {
		return in, fmt.Errorf("data da 1ª parcela inválida")
	}
	if v := r.FormValue("fees"); v != "" {
		if in.Fees, err = finance.ParseMoney(v); err != nil {
			return in, fmt.Errorf("seguros/taxas inválidos")
		}
	}
	in.AnchorN = formInt(r, "anchor_n", 0)
	if in.AnchorN > 0 {
		if in.AnchorBalance, err = finance.ParseMoney(r.FormValue("anchor_balance")); err != nil {
			return in, fmt.Errorf("saldo devedor informado inválido")
		}
	}
	return in, nil
}

func (s *Server) saveDebt(w http.ResponseWriter, r *http.Request) {
	in, err := debtFromForm(r)
	if err != nil {
		badRequest(w, err.Error())
		return
	}
	var id int64
	if r.PathValue("id") != "" {
		if id, err = pathID(r); err != nil {
			http.NotFound(w, r)
			return
		}
	}
	res, err := svcOf(r).SaveDebt(id, in)
	if err != nil {
		s.fail(w, err)
		return
	}
	if res.SuggestedID != 0 {
		http.Redirect(w, r, "/recorrentes?msg="+url.QueryEscape("Dívida salva. Confira as parcelas sugeridas abaixo e adicione-as aos gastos recorrentes.")+"#sugestoes", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/dividas?msg="+url.QueryEscape("Dívida salva"), http.StatusSeeOther)
}

func (s *Server) deleteDebt(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if _, err := svcOf(r).DeleteDebt(id); err != nil {
		s.fail(w, err)
		return
	}
	http.Redirect(w, r, "/dividas", http.StatusSeeOther)
}

// ---------- profile (Config) ----------

// Profile tabs: Conta, Preferências, Agentes de IA, Compartilhar (plus Open
// Finance and Binance, in their own files).
const (
	tabAccount = "conta"
	tabPrefs   = "preferencias"
	tabAgents  = "agentes"
	tabShare   = "compartilhar"
)

// profileURL is where each tab lives.
func profileURL(tab string) string {
	if tab == tabAccount {
		return "/perfil"
	}
	return "/perfil/" + tab
}

// profileDone redirects back to a profile tab with a message.
func profileDone(w http.ResponseWriter, r *http.Request, tab, msg string) {
	http.Redirect(w, r, profileURL(tab)+"?msg="+url.QueryEscape(msg), http.StatusSeeOther)
}

func (s *Server) profilePage(tab string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if tab == tabAgents && s.mcp == nil {
			http.NotFound(w, r)
			return
		}
		data, err := s.profileData(r, tab)
		if err != nil {
			s.fail(w, err)
			return
		}
		s.render(w, r, "profile", data)
	}
}

// profileData loads only what the tab shows.
func (s *Server) profileData(r *http.Request, tab string) (page, error) {
	st := svcOf(r).Store()
	data := page{"Title": "Perfil", "Tab": tab, "MCPEnabled": s.mcp != nil, "OFEnabled": svcOf(r).OpenFinanceEnabled(), "OFAllowed": svcOf(r).OpenFinanceAllowed(), "OFOrphanMsg": app.OFOrphanMsg}
	switch tab {
	case tabAccount:
		snap, _ := st.LatestSnapshot()
		data["Snap"] = snap
	case tabPrefs:
		cats, err := st.Categories("")
		if err != nil {
			return nil, err
		}
		var inc, exp []db.Category
		for _, c := range cats {
			if c.Kind == finance.Income {
				inc = append(inc, c)
			} else {
				exp = append(exp, c)
			}
		}
		data["IncomeCats"], data["ExpenseCats"] = inc, exp
		data["BudgetTarget"] = svcOf(r).BudgetTarget()
		rules, err := st.CategoryRules()
		if err != nil {
			return nil, err
		}
		data["Rules"] = rules
		cash, err := svcOf(r).Cash()
		if err != nil {
			return nil, err
		}
		data["Cash"] = cash
		if data["OFBalances"], err = svcOf(r).OpenFinanceBalances(); err != nil {
			return nil, err
		}
		data["DisplayCode"] = svcOf(r).DisplayCurrency().Code
	case tabCategories:
		if err := s.categoriesData(r, data); err != nil {
			return nil, err
		}
	case tabAgents:
		tokens, err := s.app.MCPTokens(r.Context(), actorOf(r))
		if err != nil {
			return nil, err
		}
		data["MCPTokens"] = tokens
	case tabBanks:
		items, err := svcOf(r).OpenFinanceItems()
		if err != nil {
			return nil, err
		}
		acc, err := svcOf(r).OpenFinanceAccount()
		if err != nil {
			return nil, err
		}
		data["OFAccount"] = acc
		data["OFHousehold"] = strings.Join(svcOf(r).OpenFinanceHousehold(), "\n")
		data["OFItems"] = items
		data["OFToday"] = svcOf(r).Today().Format("2006-01-02")
		data["PluggyJS"], data["PluggySRI"] = pluggyConnectJS, pluggyConnectSRI
		// local dev login: offer just Meu Pluggy (200) and Pluggy's Open
		// Finance sandbox (600), whose test CPF the page shows
		if s.cfg.DevLogin {
			data["OFSandbox"] = "200,600"
		}
	case tabBinance:
		info, err := svcOf(r).Binance()
		if err != nil {
			return nil, err
		}
		data["BN"] = info
		data["BNEnabled"] = svcOf(r).BinanceEnabled()
	case tabShare:
		sh, err := s.app.Sharing(r.Context(), actorOf(r))
		if err != nil {
			return nil, err
		}
		data["Sharing"] = sh
	}
	return data, nil
}

func (s *Server) saveBudget(w http.ResponseWriter, r *http.Request) {
	v := strings.TrimSpace(r.FormValue("budget"))
	var cents int64
	if v != "" {
		c, err := finance.ParseMoney(v)
		if err != nil {
			badRequest(w, "meta inválida")
			return
		}
		cents = c
	}
	if err := svcOf(r).SetBudget(cents); err != nil {
		s.fail(w, err)
		return
	}
	if back := r.FormValue("back"); back == "/" {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	profileDone(w, r, tabPrefs, "Meta de gastos salva")
}

func (s *Server) addCategory(w http.ResponseWriter, r *http.Request) {
	kind, _ := app.ParseKind(r.FormValue("kind"))
	if _, err := svcOf(r).AddCategory(r.FormValue("name"), kind); err != nil {
		s.fail(w, err)
		return
	}
	profileDone(w, r, tabCategories, "Categoria adicionada")
}

func (s *Server) exportCSV(w http.ResponseWriter, r *http.Request) {
	all, err := svcOf(r).Store().AllTransactions()
	if err != nil {
		s.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="lancamentos.csv"`)
	w.Write([]byte("\xEF\xBB\xBF")) // BOM so Excel reads UTF-8
	cw := csv.NewWriter(w)
	cw.Comma = ';'
	cw.Write([]string{"data", "tipo", "categoria", "valor", "descricao", "recorrente", "lancado_por", "moeda", "valor_original", "cotacao"})
	for _, e := range all {
		rec := ""
		if e.RecurrenceID != 0 {
			rec = "sim"
		}
		cur, orig, rate := "", "", ""
		if e.Foreign() {
			cur, orig, rate = e.Currency, moneyInput(e.OrigAmount), strings.Replace(strconv.FormatFloat(e.FXRate, 'f', -1, 64), ".", ",", 1)
		}
		cw.Write([]string{e.Date.Format("2006-01-02"), string(e.Kind), csvText(e.Category), moneyInput(e.Amount), csvText(e.Description), rec, csvText(e.CreatedBy), cur, orig, rate})
	}
	cw.Flush()
	Audit("data_export", "user_id", actorOf(r).User.ID, "format", "csv")
}

// csvText neutralizes spreadsheet formulas (CSV injection): descriptions may
// come from pasted bank statements or from Claude, and Excel/Sheets execute
// cells starting with = + - @ (or a tab/CR). A leading ' makes them text.
func csvText(v string) string {
	if v != "" && strings.ContainsRune("=+-@\t\r", rune(v[0])) {
		return "'" + v
	}
	return v
}

// exportJSON downloads everything stored about the user (data portability).
func (s *Server) exportJSON(w http.ResponseWriter, r *http.Request) {
	data, err := svcOf(r).ExportData(actorOf(r).User)
	if err != nil {
		s.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="controle-gastos-dados.json"`)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(data); err != nil {
		logErr(err)
	}
	Audit("data_export", "user_id", actorOf(r).User.ID, "format", "json")
}

// deleteAccount erases the user's account and data, then signs them out.
// Web only on purpose: an MCP link is a bearer URL that an LLM uses, and
// irreversible account deletion must be a deliberate, confirmed human action.
func (s *Server) deleteAccount(w http.ResponseWriter, r *http.Request) {
	if err := s.app.DeleteAccount(r.Context(), actorOf(r), r.FormValue("confirm")); err != nil {
		s.fail(w, err)
		return
	}
	s.setCookie(w, s.sessionCookie(), "", -1)
	http.Redirect(w, r, "/login?msg="+url.QueryEscape("Sua conta e seus dados foram excluídos."), http.StatusSeeOther)
}

// legalPage serves the public pages (privacy, terms, guide). They need no
// session, but show the app's navigation to someone signed in.
func (s *Server) legalPage(name, title string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svcOf(r) == nil {
			if a, ok := s.currentActor(r); ok {
				r = s.withActor(r, a)
				w.Header().Set("Cache-Control", "no-store") // the nav shows who is signed in
			}
		}
		s.render(w, r, name, page{"Title": title})
	}
}

// ---------- sharing a ledger ----------

func (s *Server) sharingDone(w http.ResponseWriter, r *http.Request, err error, msg, to string) {
	if err != nil {
		s.fail(w, err)
		return
	}
	http.Redirect(w, r, to+"?msg="+url.QueryEscape(msg), http.StatusSeeOther)
}

func (s *Server) inviteMember(w http.ResponseWriter, r *http.Request) {
	err := s.app.InviteToLedger(r.Context(), actorOf(r), r.FormValue("email"))
	s.sharingDone(w, r, err, "Convite criado. Peça para a pessoa entrar no app com esse e-mail em até 7 dias.", profileURL(tabShare))
}

func (s *Server) cancelInvite(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	s.sharingDone(w, r, s.app.CancelInvite(r.Context(), actorOf(r), id), "Convite cancelado.", profileURL(tabShare))
}

func (s *Server) removeMember(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	s.sharingDone(w, r, s.app.RemoveMember(r.Context(), actorOf(r), id), "Pessoa removida da carteira.", profileURL(tabShare))
}

func (s *Server) leaveLedger(w http.ResponseWriter, r *http.Request) {
	if err := s.app.LeaveLedger(r.Context(), actorOf(r)); err != nil {
		s.fail(w, err)
		return
	}
	s.setCookie(w, s.sessionCookie(), "", -1)
	http.Redirect(w, r, "/login?msg="+url.QueryEscape("Você saiu da carteira compartilhada. Entre de novo para usar a sua."), http.StatusSeeOther)
}

func (s *Server) acceptInvite(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	s.sharingDone(w, r, s.app.AcceptInvite(r.Context(), actorOf(r), id), "Pronto: você agora usa a carteira compartilhada.", "/")
}

func (s *Server) declineInvite(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	s.sharingDone(w, r, s.app.DeclineInvite(r.Context(), actorOf(r), id), "Convite recusado.", profileURL(tabShare))
}

// activeCards lists the cards offered in expense forms.
func activeCards(r *http.Request) []finance.CreditCard {
	cards, _ := svcOf(r).Cards()
	out := cards[:0:0]
	for _, c := range cards {
		if c.Active {
			out = append(out, c)
		}
	}
	return out
}

// withMsg sets the flash message (msg=) on a local URL.
func withMsg(dest, msg string) string {
	u, err := url.Parse(dest)
	if err != nil {
		return dest
	}
	q := u.Query()
	q.Set("msg", msg)
	u.RawQuery = q.Encode()
	return u.String()
}

// localBack is to when it is a path on this site, otherwise fallback.
func localBack(to, fallback string) string {
	if !strings.HasPrefix(to, "/") || strings.HasPrefix(to, "//") || strings.Contains(to, "\\") {
		return fallback
	}
	return to
}

func (s *Server) saveCardsModule(w http.ResponseWriter, r *http.Request) {
	on := r.FormValue("enabled") == "on"
	if err := svcOf(r).SetCardsEnabled(on); err != nil {
		s.fail(w, err)
		return
	}
	msg := "Módulo de cartões desativado"
	if on {
		msg = "Módulo de cartões ativado: cadastre seus cartões em Cartões"
	}
	profileDone(w, r, tabPrefs, msg)
}

// faturaRow stands for every card purchase of one fatura in the expense list.
type faturaRow struct {
	CardID    int64
	Card      string
	Statement finance.Month
	Due       time.Time
	Total     int64
	Count     int
	Projected bool // includes card recurrences not confirmed yet
}

// listRow is one line of the entries list: an entry, or a whole fatura.
type listRow struct {
	Entry  *finance.Entry
	Fatura *faturaRow
}

// listRows folds card purchases into one row per fatura (the detail lives on
// the fatura page) and keeps everything else as it is, ordered by date.
// catRows lists the entries; filtered by a category, card purchases show one by
// one instead of folding into a fatura row that would hold only part of it.
func catRows(es []finance.Entry, filtered bool) []listRow {
	if !filtered {
		return listRows(es)
	}
	rows := make([]listRow, len(es))
	for i := range es {
		rows[i] = listRow{Entry: &es[i]}
	}
	return rows
}

func listRows(es []finance.Entry) []listRow {
	type key struct {
		card int64
		m    finance.Month
	}
	faturas := map[key]*faturaRow{}
	var rows []listRow
	for i := range es {
		e := &es[i]
		if e.CardID == 0 {
			rows = append(rows, listRow{Entry: e})
			continue
		}
		k := key{e.CardID, e.Statement}
		f, ok := faturas[k]
		if !ok {
			f = &faturaRow{CardID: e.CardID, Card: e.Card, Statement: e.Statement, Due: e.CashDay()}
			faturas[k] = f
			rows = append(rows, listRow{Fatura: f})
		}
		f.Total += e.Amount
		f.Count++
		f.Projected = f.Projected || e.Projected
	}
	day := func(r listRow) time.Time {
		if r.Fatura != nil {
			return r.Fatura.Due
		}
		return r.Entry.Date
	}
	sort.SliceStable(rows, func(i, j int) bool { return day(rows[i]).Before(day(rows[j])) })
	return rows
}

func (s *Server) forgetCategory(w http.ResponseWriter, r *http.Request) {
	if err := svcOf(r).ForgetCategory(r.FormValue("merchant")); err != nil {
		s.fail(w, err)
		return
	}
	profileDone(w, r, tabPrefs, "Memória apagada: as próximas compras desse estabelecimento voltam a seguir o histórico")
}
