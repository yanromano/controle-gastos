package web

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"controle-gastos/internal/app"
	"controle-gastos/internal/finance"
)

// monthlyCostPage shows what a month costs: fixed bills, parcels, spread
// purchases and the day-to-day average.
func (s *Server) monthlyCostPage(w http.ResponseWriter, r *http.Request) {
	sel := s.monthParam(r)
	cost, err := svcOf(r).MonthlyCost(sel)
	if err != nil {
		s.fail(w, err)
		return
	}
	spreads, err := svcOf(r).Spreads()
	if err != nil {
		s.fail(w, err)
		return
	}
	s.render(w, r, "monthly_cost", page{
		"Title": "Custo mensal", "Cost": cost, "Month": sel, "Current": finance.MonthOf(s.today()),
		"Spreads": spreads, "Back": "/custo-mensal?mes=" + sel.String(),
	})
}

// saveSpread spreads a purchase (a transaction, or one paid outside the
// app) over the months it covers.
func (s *Server) saveSpread(w http.ResponseWriter, r *http.Request) {
	in := app.SpreadIn{ID: formID(r, "id"), TxID: formID(r, "tx_id"), Description: r.FormValue("description"), Currency: r.FormValue("currency")}
	in.Months, _ = strconv.Atoi(r.FormValue("months"))
	var err error
	if v := r.FormValue("amount"); v != "" {
		if in.Amount, err = finance.ParseMoney(v); err != nil {
			badRequest(w, "valor inválido")
			return
		}
	}
	if in.FXRate, err = parseFXRate(r.FormValue("fx_rate")); err != nil {
		badRequest(w, err.Error())
		return
	}
	if v := r.FormValue("start"); v != "" {
		if in.Start, err = finance.ParseMonth(v); err != nil {
			badRequest(w, "mês inválido")
			return
		}
	}
	sp, err := svcOf(r).SaveSpread(in)
	if err != nil {
		s.fail(w, err)
		return
	}
	msg := fmt.Sprintf("%s diluída em %d meses (%s por mês, de %s a %s)", sp.Description, sp.Months, finance.BRL(sp.Monthly()), sp.Start.Label(), sp.Last().Label())
	http.Redirect(w, r, "/custo-mensal?mes="+sp.Start.String()+"&msg="+url.QueryEscape(msg)+"#diluidas", http.StatusSeeOther)
}

func (s *Server) deleteSpread(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := svcOf(r).DeleteSpread(id); err != nil {
		s.fail(w, err)
		return
	}
	to := localBack(r.FormValue("back"), "/custo-mensal")
	http.Redirect(w, r, withMsg(to, "Compra não é mais diluída"), http.StatusSeeOther)
}

// setFixed marks an expense (every parcel of it) as a fixed bill, or not.
func (s *Server) setFixed(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	fixed := r.FormValue("fixed") == "1"
	n, err := svcOf(r).SetFixed(id, fixed)
	if err != nil {
		s.fail(w, err)
		return
	}
	msg := fmt.Sprintf("%d lançamento(s) agora são gasto fixo", n)
	if !fixed {
		msg = fmt.Sprintf("%d lançamento(s) deixaram de ser gasto fixo", n)
	}
	to := localBack(r.FormValue("back"), "/custo-mensal")
	http.Redirect(w, r, withMsg(to, msg), http.StatusSeeOther)
}
