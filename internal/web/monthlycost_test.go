package web

import (
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

func TestMonthlyCostPage(t *testing.T) {
	ts, client, env := newTestServer(t)
	env.mustLogin(t, client, anaUser)
	post := func(path string, v url.Values) string {
		t.Helper()
		res, err := client.PostForm(ts.URL+path, v)
		if err != nil || res.StatusCode != http.StatusSeeOther {
			body := ""
			if res != nil {
				b, _ := io.ReadAll(res.Body)
				body = string(b)
			}
			t.Fatalf("POST %s: %v %v %s", path, res.StatusCode, err, body)
		}
		return res.Header.Get("Location")
	}
	get := func(path string) string {
		t.Helper()
		res, err := client.Get(ts.URL + path)
		if err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: %v %v", path, res.StatusCode, err)
		}
		b, _ := io.ReadAll(res.Body)
		return string(b)
	}
	post("/lancamentos", url.Values{"kind": {"expense"}, "date": {"2026-11-10"}, "amount": {"1.200,00"}, "new_category": {"Saúde"}, "description": {"Pulseira anual"}})
	post("/lancamentos", url.Values{"kind": {"expense"}, "date": {"2026-11-12"}, "amount": {"600,00"}, "new_category": {"Lazer"},
		"description": {"Clube"}, "installments": {"3"}})
	list := get("/gastos?mes=2026-11")
	ids := regexp.MustCompile(`/lancamentos/(\d+)/editar`).FindAllStringSubmatch(list, -1)
	byDesc := map[string]string{}
	for _, id := range ids {
		edit := get("/lancamentos/" + id[1] + "/editar")
		switch {
		case strings.Contains(edit, `value="Pulseira anual"`):
			byDesc["pulseira"] = id[1]
			if !strings.Contains(edit, "Diluir no custo mensal") || !strings.Contains(edit, "Marcar como gasto fixo") {
				t.Errorf("edit page without the monthly cost actions")
			}
		case strings.Contains(edit, `value="Clube"`):
			byDesc["clube"] = id[1]
			if !strings.Contains(edit, "(todas as parcelas)") || strings.Contains(edit, "Diluir no custo mensal") {
				t.Errorf("a parcel is marked fixed with its siblings, and is not spread")
			}
		}
	}
	if byDesc["pulseira"] == "" || byDesc["clube"] == "" {
		t.Fatalf("transactions not found: %v", byDesc)
	}
	to := post("/custo-mensal/diluir", url.Values{"tx_id": {byDesc["pulseira"]}, "months": {"12"}})
	if !strings.HasPrefix(to, "/custo-mensal?mes=2026-11") {
		t.Errorf("after spreading: %s", to)
	}
	post("/custo-mensal/diluir", url.Values{"description": {"Curso online"}, "amount": {"700,00"}, "currency": {"USD"}, "fx_rate": {"5,50"},
		"months": {"24"}, "start": {"2026-12"}})
	to = post("/lancamentos/"+byDesc["clube"]+"/fixo", url.Values{"fixed": {"1"}, "back": {"/custo-mensal?mes=2026-12"}})
	if !strings.Contains(to, "3+lan%C3%A7amento") && !strings.Contains(to, "msg=3") {
		t.Errorf("fixed redirect: %s", to)
	}
	page := get("/custo-mensal?mes=2026-12")
	for _, want := range []string{"Custo mensal", "Custo de dez/2026", "Pulseira anual", "Curso online", "USD 700,00", "R$ 3.850,00",
		"Clube", "gasto fixo", "Não é fixo", "Dia a dia", "Diluir uma compra feita fora do app", `href="/custo-mensal" class="on"`} {
		if !strings.Contains(page, want) {
			t.Errorf("monthly cost page without %q", want)
		}
	}
	// stop spreading the course
	re := regexp.MustCompile(`/custo-mensal/diluidas/(\d+)/excluir`)
	all := re.FindAllStringSubmatch(page, -1)
	if len(all) != 2 {
		t.Fatalf("spread rows: %d", len(all))
	}
	post("/custo-mensal/diluidas/"+all[0][1]+"/excluir", url.Values{"back": {"/custo-mensal?mes=2026-12"}})
	if n := len(re.FindAllString(get("/custo-mensal?mes=2026-12"), -1)); n != 1 {
		t.Errorf("after removing one: %d", n)
	}
	res, _ := client.PostForm(ts.URL+"/custo-mensal/diluir", url.Values{"description": {"X"}, "amount": {"10"}, "months": {"1"}})
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("1 month accepted: %d", res.StatusCode)
	}
}
