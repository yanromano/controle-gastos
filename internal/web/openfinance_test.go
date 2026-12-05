package web

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"controle-gastos/internal/app"
)

type fakeOF struct{ tokens []string }

func (f *fakeOF) ClientUserID(int64) string    { return "cg-test" }
func (f *fakeOF) Verify(context.Context) error { return nil }
func (f *fakeOF) ConnectToken(_ context.Context, cu, item string) (string, error) {
	f.tokens = append(f.tokens, cu+"|"+item)
	return "tok-123", nil
}
func (f *fakeOF) Item(_ context.Context, id string) (app.OFItem, error) {
	it := app.OFItem{ID: id, Status: "UPDATED", ClientUserID: "cg-test"}
	it.Connector.Name = "Itaú"
	return it, nil
}
func (f *fakeOF) Accounts(context.Context, string) ([]app.OFAccount, error) {
	return []app.OFAccount{{ID: "acc", Type: "BANK", Name: "Conta Itaú", Balance: 1500}}, nil
}
func (f *fakeOF) Investments(context.Context, string) ([]app.OFInvestment, error) {
	return []app.OFInvestment{{ID: "inv-cdb", Name: "CDB Itaú", Type: "FIXED_INCOME", Subtype: "CDB", Balance: 20000.5}}, nil
}
func (f *fakeOF) Transactions(context.Context, string, time.Time) ([]app.OFTransaction, error) {
	return []app.OFTransaction{{ID: "9", Date: "2026-11-12T12:00:00Z", Type: "DEBIT", Amount: -12.5, Description: "Café", Status: "POSTED"}}, nil
}
func (f *fakeOF) DeleteItem(context.Context, string) error { return nil }

func TestOpenFinanceWeb(t *testing.T) {
	ts, client, env := newTestServer(t)
	env.mustLogin(t, client, anaUser)

	// off: no tab, no page
	if p := string(mustGet(t, client, ts.URL+"/perfil")); strings.Contains(p, "/perfil/open-finance") {
		t.Fatal("tab shown without Pluggy configured")
	}
	if res, _ := client.Get(ts.URL + "/perfil/open-finance"); res.StatusCode != http.StatusNotFound {
		t.Fatalf("page when off: %d", res.StatusCode)
	}

	f := &fakeOF{}
	sealer, _ := app.NewSealer(strings.Repeat("ab", 32))
	env.app.Sealer = sealer
	env.app.OpenFinanceFactory = func(string, string) app.OpenFinance { return f }
	// an admin (here Ana herself) turns the module on for her account
	u, err := env.app.SetRole(context.Background(), "ana@x.com", "admin")
	if err != nil {
		t.Fatal(err)
	}
	if res, _ := client.PostForm(fmt.Sprintf("%s/admin/usuarios/%d/open-finance-ligar", ts.URL, u.ID), nil); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("admin turns it on: %d", res.StatusCode)
	}
	if adm := string(mustGet(t, client, ts.URL+"/admin")); !strings.Contains(adm, "Liberado · desligar") {
		t.Fatal("admin list doesn't show the module on")
	}
	// allowed, but the connect button only after her own Pluggy account
	pg := string(mustGet(t, client, ts.URL+"/perfil/open-finance"))
	if !strings.Contains(pg, "Conecte sua conta Pluggy") || strings.Contains(pg, "Conectar banco") {
		t.Fatal("asks for the Pluggy account first")
	}
	res, _ := client.PostForm(ts.URL+"/config/pluggy", url.Values{"client_id": {"client-0001"}, "client_secret": {"sk-secret"}})
	if res.StatusCode != http.StatusSeeOther {
		t.Fatalf("save account: %d", res.StatusCode)
	}
	res, err = client.Get(ts.URL + "/perfil/open-finance")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("page: %v %v", res.StatusCode, err)
	}
	body, _ := io.ReadAll(res.Body)
	if !strings.Contains(string(body), "ativa · …0001") || strings.Contains(string(body), "sk-secret") || !strings.Contains(string(body), "Conectar banco") {
		t.Fatal("account shown as configured, without the secret, with the connect button")
	}
	csp := res.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "script-src 'self' https://cdn.pluggy.ai") || !strings.Contains(csp, "frame-src https://connect.pluggy.ai") || !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Fatalf("csp: %s", csp)
	}
	// other pages keep the strict policy
	if r2, _ := client.Get(ts.URL + "/perfil"); strings.Contains(r2.Header.Get("Content-Security-Policy"), "pluggy") {
		t.Fatal("Pluggy allowed outside the Open Finance tab")
	}

	res, err = client.PostForm(ts.URL+"/config/open-finance/token", nil)
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("token: %v %v", res.StatusCode, err)
	}
	var tok map[string]string
	json.NewDecoder(res.Body).Decode(&tok)
	if tok["token"] != "tok-123" || f.tokens[0] != "cg-test|" {
		t.Fatalf("token: %v %v", tok, f.tokens)
	}

	// no date: all history; connecting imports right away (cards only: nothing here)
	res, _ = client.PostForm(ts.URL+"/config/open-finance", url.Values{"item_id": {"item-0000001"}, "import_from": {""}})
	if res.StatusCode != http.StatusSeeOther || !strings.Contains(res.Header.Get("Location"), url.QueryEscape("nenhum lançamento novo")) {
		t.Fatalf("link: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	p := string(mustGet(t, client, ts.URL+"/perfil/open-finance"))
	if !strings.Contains(p, "Itaú") || !strings.Contains(p, "O que vem a seguir") ||
		!strings.Contains(p, `data-of-item="item-0000001"`) || !strings.Contains(p, "só cartão") || !strings.Contains(p, "Incluir conta corrente") {
		t.Fatal("connection not listed, cards only")
	}
	// the preview shows what the account would bring, with a discard box
	rv := string(mustGet(t, client, ts.URL+"/perfil/open-finance/1/revisar"))
	if !strings.Contains(rv, "Revisar importação") || strings.Contains(rv, "Café") {
		t.Fatal("preview with the account off")
	}
	// including the account imports its history right away
	res, _ = client.PostForm(ts.URL+"/config/open-finance/1/conta", url.Values{"on": {"1"}})
	if res.StatusCode != http.StatusSeeOther || !strings.Contains(res.Header.Get("Location"), url.QueryEscape("1 lançamento novo")) {
		t.Fatalf("include account: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	if g := string(mustGet(t, client, ts.URL+"/gastos?m=2026-11")); !strings.Contains(g, "Café") {
		t.Fatal("imported transaction missing from Gastos")
	}
	res, _ = client.PostForm(ts.URL+"/config/open-finance/sincronizar", nil)
	if !strings.Contains(res.Header.Get("Location"), url.QueryEscape("nenhum lançamento novo")) {
		t.Fatalf("resync: %s", res.Header.Get("Location"))
	}
	// what the rules kept out of a month, without anything to import
	fo := string(mustGet(t, client, ts.URL+"/perfil/open-finance/1/fora?mes=2026-11"))
	if !strings.Contains(fo, "Fora dos lançamentos") || !strings.Contains(fo, "Novembro de 2026") || strings.Contains(fo, `id="of-import"`) {
		t.Fatal("left-out page")
	}
	if res, _ = client.Get(ts.URL + "/perfil/open-finance/1/fora?mes=nov"); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad month: %d", res.StatusCode)
	}
	// a cash account follows the balances the sync read
	if res, _ = client.PostForm(ts.URL+"/config/contas", url.Values{"name": {"Itaú"}, "cdi_pct": {"100"}}); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("cash account: %d", res.StatusCode)
	}
	if p := string(mustGet(t, client, ts.URL+"/perfil/preferencias")); !strings.Contains(p, "Atualizar Itaú pelo Open Finance") || !strings.Contains(p, `value="inv-cdb"`) || !strings.Contains(p, "CDB Itaú") {
		t.Fatal("Open Finance balances not offered in Contas do caixa")
	}
	res, _ = client.PostForm(ts.URL+"/config/contas/1/open-finance", url.Values{"source": {"acc", "inv-cdb"}})
	if res.StatusCode != http.StatusSeeOther {
		t.Fatalf("link: %d", res.StatusCode)
	}
	if p := string(mustGet(t, client, ts.URL+"/perfil/preferencias")); !strings.Contains(p, "21.500,50") || !strings.Contains(p, "pelo Open Finance") || !strings.Contains(p, `value="inv-cdb" checked`) {
		t.Fatal("linked balance not shown")
	}
	if res, _ = client.PostForm(ts.URL+"/config/contas/1/open-finance", url.Values{"source": {"nope"}}); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown source: %d", res.StatusCode)
	}
	if res, _ = client.PostForm(ts.URL+"/config/open-finance", url.Values{"item_id": {"x"}}); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad item: %d", res.StatusCode)
	}
	res, _ = client.PostForm(ts.URL+"/config/open-finance/1/remover", nil)
	if res.StatusCode != http.StatusSeeOther {
		t.Fatalf("unlink: %d", res.StatusCode)
	}
	if p := string(mustGet(t, client, ts.URL+"/perfil/open-finance")); strings.Contains(p, "Itaú") {
		t.Fatal("still listed after unlink")
	}
}

func TestBudgetWeb(t *testing.T) {
	ts, client, env := newTestServer(t)
	env.mustLogin(t, client, anaUser)
	if res, _ := client.PostForm(ts.URL+"/config/orcamento", url.Values{"budget": {"7.000,00"}}); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("save budget: %d", res.StatusCode)
	}
	if p := string(mustGet(t, client, ts.URL+"/perfil/preferencias")); !strings.Contains(p, `name="budget" value="7000,00"`) {
		t.Fatal("budget not shown in preferences")
	}
	if res, _ := client.PostForm(ts.URL+"/config/orcamento", url.Values{"budget": {"abc"}}); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad budget: %d", res.StatusCode)
	}
}

func TestHomeBudgetAndNav(t *testing.T) {
	ts, client, env := newTestServer(t)
	env.mustLogin(t, client, anaUser)
	home := string(mustGet(t, client, ts.URL+"/"))
	// no target: a call to set one (dialog, with a no-JS fallback link)
	if !strings.Contains(home, "Definir meta") || !strings.Contains(home, `data-dialog-open="dlg-meta"`) || !strings.Contains(home, `<dialog id="dlg-meta"`) {
		t.Fatal("budget call to action or dialog missing")
	}
	// the cash update is a dialog, not an inline form
	if !strings.Contains(home, `<dialog id="dlg-caixa"`) || !strings.Contains(home, `data-dialog-open="dlg-caixa"`) {
		t.Fatal("cash dialog missing")
	}
	// short nav: Início, Gastos, Receitas, Dívidas and the "+" pop-up
	for _, want := range []string{">Início<", `href="/gastos"`, `href="/receitas"`, `href="/dividas"`, `popovertarget="quick-add"`, `id="quick-add"`} {
		if !strings.Contains(home, want) {
			t.Errorf("nav: missing %s", want)
		}
	}
	// recurrences live inside Gastos and Receitas
	if g := string(mustGet(t, client, ts.URL+"/gastos?mes=2026-10")); !strings.Contains(g, `href="/recorrentes?tipo=expense&mes=2026-10"`) {
		t.Error("Gastos has no Recorrentes tab keeping the month")
	}
	if r := string(mustGet(t, client, ts.URL+"/recorrentes?tipo=expense&mes=2026-10")); !strings.Contains(r, "Outubro de 2026") || !strings.Contains(r, `href="/gastos?mes=2026-10"`) {
		t.Error("Recorrentes lost the month")
	}
	if g := string(mustGet(t, client, ts.URL+"/receitas")); !strings.Contains(g, `href="/recorrentes?tipo=income&mes=`) {
		t.Error("Receitas has no Recorrentes tab")
	}
	// the dialog's form saves the target and comes back home
	res, _ := client.PostForm(ts.URL+"/config/orcamento", url.Values{"budget": {"7000"}, "back": {"/"}})
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/" {
		t.Fatalf("save from home: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	home = string(mustGet(t, client, ts.URL+"/"))
	for _, want := range []string{"Orçamento", "· compras", "Semana", "16/11–22/11", "meta " + string(brl(700000)), "Projeção", "Caixa", "Saídas"} {
		if !strings.Contains(home, want) {
			t.Errorf("home: missing %q", want)
		}
	}
	// the month selector moves the cash block only: the budget stays on now
	sep := string(mustGet(t, client, ts.URL+"/?mes=2026-09"))
	if !strings.Contains(sep, "16/11–22/11") || !strings.Contains(strings.ToLower(sep), "compras de novembro") {
		t.Error("the budget followed the month selector")
	}
}
