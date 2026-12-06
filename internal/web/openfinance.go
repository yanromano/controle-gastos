package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"controle-gastos/internal/app"
	"controle-gastos/internal/finance"
)

// ofSyncTimeout bounds a sync started from the screen. It runs detached from
// the request: leaving the page does not cut it in the middle.
const ofSyncTimeout = 3 * time.Minute

// tabBanks is the profile tab with the Open Finance (Pluggy) connections.
const tabBanks = "open-finance"

// pluggyConnectJS is the Pluggy Connect widget, pinned with its SRI hash
// (cdn.pluggy.ai/pluggy-connect/v2.8.2). The page loads it only when the user
// clicks "Conectar banco"; it opens connect.pluggy.ai in an iframe.
const (
	pluggyConnectJS  = "https://cdn.pluggy.ai/pluggy-connect/v2.8.2/pluggy-connect.js"
	pluggyConnectSRI = "sha384-TiENJGtPLgAoIa1MVo8Euy1JSwDECMBKmbxMFz5b+nMo/A6DdIwvMk1JnYnkM2pv"
)

// openFinanceCSP widens the default policy just for the Open Finance tab:
// the widget script from cdn.pluggy.ai and its iframe on connect.pluggy.ai.
const openFinanceCSP = "default-src 'self'; img-src 'self' data: https://*.googleusercontent.com https://*.pluggy.ai; " +
	"style-src 'self' 'unsafe-inline'; script-src 'self' https://cdn.pluggy.ai; frame-src https://connect.pluggy.ai; " +
	"connect-src 'self' https://*.pluggy.ai; frame-ancestors 'none'; form-action 'self'; base-uri 'none'; object-src 'none'"

func (s *Server) openFinancePage(w http.ResponseWriter, r *http.Request) {
	if !svcOf(r).OpenFinanceAllowed() {
		http.NotFound(w, r)
		return
	}
	data, err := s.profileData(r, tabBanks)
	if err != nil {
		s.fail(w, err)
		return
	}
	w.Header().Set("Content-Security-Policy", openFinanceCSP)
	s.render(w, r, "profile", data)
}

// openFinanceToken answers {"token": "..."} for the widget. id (optional)
// reopens an existing connection to renew it.
func (s *Server) openFinanceToken(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.FormValue("id"), 10, 64)
	tok, err := svcOf(r).OpenFinanceConnectToken(id)
	if err != nil {
		s.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"token": tok})
}

// linkOpenFinance saves the connection the widget created (item_id from its
// onSuccess) and imports right away; it then syncs on its own.
func (s *Server) linkOpenFinance(w http.ResponseWriter, r *http.Request) {
	var from time.Time
	if v := strings.TrimSpace(r.FormValue("import_from")); v != "" {
		t, err := time.Parse("2006-01-02", v)
		if err != nil {
			badRequest(w, "data inicial inválida")
			return
		}
		from = t
	}
	svc, cancel := svcOf(r).Detached(ofSyncTimeout)
	defer cancel()
	it, err := svc.LinkOpenFinance(r.FormValue("item_id"), from)
	if err != nil {
		s.fail(w, err)
		return
	}
	msg := "Banco " + it.Connector + " conectado"
	if res, err := svc.ImportOpenFinance(it.ID, nil); err != nil {
		logErr(err)
		msg += ". A primeira importação falhou (" + app.ErrMessage(err) + "); o app tenta de novo sozinho"
	} else {
		msg += importSummary(res)
	}
	profileDone(w, r, tabBanks, msg)
}

// importSummary describes what an import did, for the flash message.
func importSummary(res app.OFItemSync) string {
	msg := syncSummary(res.Imported)
	if res.Recurrence > 0 {
		msg += fmt.Sprintf(" (%d confirmando recorrências)", res.Recurrence)
	}
	if res.Duplicates > 0 {
		msg += fmt.Sprintf("; %d já estavam no app", res.Duplicates)
	}
	if res.Discarded > 0 {
		msg += fmt.Sprintf("; %d desconsiderado(s)", res.Discarded)
	}
	return msg + iofSummary(res.IOFRefunded) + refundSummary(res.Refunded) + setupSummary(res)
}

// setupSummary tells what the sync set up by itself for a wallet that had
// nothing: the bank's card and the cash following the bank's balance.
func setupSummary(res app.OFItemSync) string {
	msg := ""
	if res.CardCreated != "" {
		msg += ". Cartão " + res.CardCreated + " cadastrado com o fechamento e o vencimento que o banco informou: confira em Gastos → Cartões"
	}
	if len(res.CashLinked) > 0 {
		msg += ". O caixa agora acompanha o saldo de " + strings.Join(res.CashLinked, ", ")
	}
	return msg
}

// reimportOpenFinance throws the imported transactions away and reads the
// banks' history again.
func (s *Server) reimportOpenFinance(w http.ResponseWriter, r *http.Request) {
	svc, cancel := svcOf(r).Detached(ofSyncTimeout)
	defer cancel()
	deleted, res, err := svc.ReimportOpenFinance()
	if err != nil {
		s.fail(w, err)
		return
	}
	msg := fmt.Sprintf("Reimportado: %d lançamento(s) apagado(s)", deleted) + syncSummary(res.Imported)
	for _, it := range res.Items {
		msg += setupSummary(it)
		if it.Error != "" {
			msg += ". " + it.Connector + ": " + it.Error
		}
	}
	if res.Suggested > 0 {
		msg += fmt.Sprintf(". %d recorrência(s) sugerida(s) em Recorrentes", res.Suggested)
	}
	profileDone(w, r, tabBanks, msg)
}

// reviewOpenFinance shows what importing a connection would do, before
// anything is saved.
func (s *Server) reviewOpenFinance(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || !svcOf(r).OpenFinanceEnabled() {
		http.NotFound(w, r)
		return
	}
	p, err := svcOf(r).PreviewOpenFinance(id)
	if err != nil {
		s.fail(w, err)
		return
	}
	data, err := s.profileData(r, tabBanks)
	if err != nil {
		s.fail(w, err)
		return
	}
	data["OFPreview"] = p
	s.render(w, r, "profile", data)
}

// leftOutOpenFinance shows what the import rules kept out of a month: where
// the money of a month that spent more than it earned came from.
func (s *Server) leftOutOpenFinance(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || !svcOf(r).OpenFinanceEnabled() {
		http.NotFound(w, r)
		return
	}
	m := finance.MonthOf(svcOf(r).Today())
	if v := r.URL.Query().Get("mes"); v != "" {
		if m, err = finance.ParseMonth(v); err != nil {
			badRequest(w, "mês inválido")
			return
		}
	}
	p, err := svcOf(r).OpenFinanceLeftOut(id, m)
	if err != nil {
		s.fail(w, err)
		return
	}
	data, err := s.profileData(r, tabBanks)
	if err != nil {
		s.fail(w, err)
		return
	}
	data["OFPreview"], data["OFLeftOut"] = p, true
	data["OFMonth"], data["OFPrev"], data["OFNext"] = m, m.Add(-1), m.Add(1)
	s.render(w, r, "profile", data)
}

func (s *Server) importOpenFinance(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	r.ParseForm()
	svc, cancel := svcOf(r).Detached(ofSyncTimeout)
	defer cancel()
	res, err := svc.ImportOpenFinance(id, r.PostForm["exclude"])
	if err != nil {
		s.fail(w, err)
		return
	}
	profileDone(w, r, tabBanks, "Importado"+importSummary(res))
}

func (s *Server) syncOpenFinance(w http.ResponseWriter, r *http.Request) {
	svc, cancel := svcOf(r).Detached(ofSyncTimeout)
	defer cancel()
	res, err := svc.SyncOpenFinance()
	if err != nil {
		s.fail(w, err)
		return
	}
	msg := "Sincronizado" + syncSummary(res.Imported)
	iof, refunded := 0, 0
	for _, it := range res.Items {
		iof += it.IOFRefunded
		refunded += it.Refunded
	}
	msg += iofSummary(iof) + refundSummary(refunded)
	for _, it := range res.Items {
		msg += setupSummary(it)
		if it.Error != "" {
			msg += ". " + it.Connector + ": " + it.Error
		}
	}
	if res.Suggested > 0 {
		msg += fmt.Sprintf(". %d recorrência(s) sugerida(s) em Recorrentes", res.Suggested)
	}
	profileDone(w, r, tabBanks, msg)
}

// iofSummary tells how many IOFs came out because the card refunded them.
func iofSummary(n int) string {
	switch n {
	case 0:
		return ""
	case 1:
		return "; 1 IOF estornado saiu do cartão"
	}
	return fmt.Sprintf("; %d IOFs estornados saíram do cartão", n)
}

func refundSummary(n int) string {
	switch n {
	case 0:
		return ""
	case 1:
		return "; 1 cobrança estornada na mesma fatura saiu do cartão"
	}
	return fmt.Sprintf("; %d cobranças estornadas na mesma fatura saíram do cartão", n)
}

func syncSummary(n int) string {
	switch n {
	case 0:
		return ": nenhum lançamento novo"
	case 1:
		return ": 1 lançamento novo"
	}
	return fmt.Sprintf(": %d lançamentos novos", n)
}

func (s *Server) unlinkOpenFinance(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := svcOf(r).UnlinkOpenFinance(id); err != nil {
		s.fail(w, err)
		return
	}
	profileDone(w, r, tabBanks, "Conexão removida (os lançamentos importados ficam)")
}

// setOpenFinanceBank turns importing the bank account on (and imports its
// history right away) or off.
func (s *Server) setOpenFinanceBank(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	on := r.FormValue("on") == "1"
	if err := svcOf(r).SetOpenFinanceBank(id, on); err != nil {
		s.fail(w, err)
		return
	}
	if on {
		msg := "Conta incluída"
		svc, cancel := svcOf(r).Detached(ofSyncTimeout)
		defer cancel()
		if res, err := svc.ImportOpenFinance(id, nil); err != nil {
			logErr(err)
			msg += ". A importação falhou (" + app.ErrMessage(err) + "); o app tenta de novo sozinho"
		} else {
			msg += importSummary(res)
		}
		profileDone(w, r, tabBanks, msg)
		return
	}
	profileDone(w, r, tabBanks, "Conta desligada: só o cartão entra")
}

// savePluggyAccount stores the wallet's own Pluggy credentials (Meu Pluggy).
func (s *Server) savePluggyAccount(w http.ResponseWriter, r *http.Request) {
	orphans, err := svcOf(r).SaveOpenFinanceCredentials(r.FormValue("client_id"), r.FormValue("client_secret"))
	if err != nil {
		s.fail(w, err)
		return
	}
	msg := "Conta Pluggy salva. Agora conecte o banco."
	if orphans > 0 {
		msg = fmt.Sprintf("Conta Pluggy salva. %d conexão(ões) foram criadas por outra conta Pluggy: desconecte e conecte o banco de novo.", orphans)
	}
	profileDone(w, r, tabBanks, msg)
}

func (s *Server) deletePluggyAccount(w http.ResponseWriter, r *http.Request) {
	if err := svcOf(r).DeleteOpenFinanceCredentials(); err != nil {
		s.fail(w, err)
		return
	}
	profileDone(w, r, tabBanks, "Conta Pluggy removida")
}

// saveHousehold stores the people of the house (one per line).
func (s *Server) saveHousehold(w http.ResponseWriter, r *http.Request) {
	if err := svcOf(r).SetOpenFinanceHousehold(strings.Split(r.FormValue("people"), "\n")); err != nil {
		s.fail(w, err)
		return
	}
	profileDone(w, r, tabBanks, "Pessoas da casa salvas: as transferências com elas não contam")
}
