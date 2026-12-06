// Package web serves the server-rendered UI.
package web

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"controle-gastos/internal/app"
	"controle-gastos/internal/db"
	"controle-gastos/internal/finance"
	"controle-gastos/internal/metrics"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

// Server is the web UI. Each request gets the Service of the signed-in
// user's ledger (svcOf); views may read through its Store, writes go through
// the Service.
type Server struct {
	app     *app.App
	cfg     Config
	google  *googleAuth // nil when only DevLogin is enabled
	tpl     map[string]*template.Template
	tplBase map[string]*template.Template // unexecuted originals of tpl (withDisplay)
	mcp     http.Handler                  // MCP endpoint served at /mcp/{token}; nil = disabled

	healthMu  sync.Mutex // guards the cached /healthz result
	healthAt  time.Time
	healthErr error

	authLimit *limiter // per client IP on /auth/*
	mcpLimit  *limiter // per MCP link
}

// Audit is app.Audit, for the web layer's security events.
var Audit = app.Audit

// assetVersion is a short hash of the embedded static files, appended to their
// URLs so browsers fetch new CSS/JS right after a deploy.
var assetVersion = func() string {
	h := sha256.New()
	fs.WalkDir(staticFS, "static", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := staticFS.ReadFile(p)
			h.Write(b)
		}
		return nil
	})
	return hex.EncodeToString(h.Sum(nil))[:10]
}()

// New builds the web server. mcp, when non-nil, is served at the secret URLs
// /mcp/{token}; it finds the link owner's Service with ServiceFrom.
func New(ctx context.Context, a *app.App, cfg Config, mcp http.Handler) (*Server, error) {
	if cfg.Google == nil && !cfg.DevLogin && !cfg.Password {
		return nil, errors.New("configure o login com Google ou APP_AUTH=password")
	}
	if cfg.Google != nil && cfg.Password {
		return nil, errors.New("escolha um só modo de login: Google ou senha")
	}
	if cfg.BaseURL == "" && cfg.Google != nil {
		cfg.BaseURL = cfg.Google.BaseURL
	}
	if len(cfg.Secret) < 32 {
		return nil, errors.New("segredo do servidor curto demais (mínimo 32 bytes)")
	}
	s := &Server{app: a, cfg: cfg, mcp: mcp, tpl: map[string]*template.Template{}, tplBase: map[string]*template.Template{},
		authLimit: newLimiter(30, 30), mcpLimit: newLimiter(120, 60)}
	if cfg.Google != nil {
		g, err := newGoogleAuth(ctx, cfg.Google)
		if err != nil {
			return nil, fmt.Errorf("login com Google: %w", err)
		}
		s.google = g
	}
	pages := []string{"dashboard", "list", "recurrences", "debts", "profile", "edit_tx", "login", "privacy", "terms", "pending", "admin", "guide", "cards", "statement", "trust", "investments", "networth", "monthly_cost"}
	for _, p := range pages {
		t, err := template.New("layout.html").Funcs(funcs).ParseFS(templateFS, "templates/layout.html", "templates/partials.html", "templates/"+p+".html")
		if err != nil {
			return nil, fmt.Errorf("template %s: %w", p, err)
		}
		// pages run a clone; the parsed original is never executed, so it can
		// be cloned per request with amounts in the display currency
		if s.tpl[p], err = t.Clone(); err != nil {
			return nil, err
		}
		s.tplBase[p] = t
	}
	return s, nil
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(staticFS, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", cacheStatic(http.FileServerFS(static))))
	mux.HandleFunc("GET /healthz", s.healthz)

	mux.HandleFunc("GET /login", s.loginPage)
	if s.google != nil {
		mux.HandleFunc("GET /auth/google", s.googleStart)
		mux.HandleFunc("GET /auth/google/callback", s.googleCallback)
	}
	if s.cfg.DevLogin {
		mux.HandleFunc("POST /auth/dev", s.devLogin)
	}
	if s.cfg.Password {
		mux.HandleFunc("POST /auth/password", s.passwordLogin)
	}
	mux.HandleFunc("POST /logout", s.logout)

	mux.HandleFunc("GET /{$}", s.dashboard)
	mux.HandleFunc("POST /caixa", s.saveCash)
	mux.HandleFunc("POST /previsao", s.saveForecast)

	mux.HandleFunc("GET /receitas", s.list(finance.Income))
	mux.HandleFunc("GET /gastos", s.list(finance.Expense))
	mux.HandleFunc("POST /lancamentos", s.createTx)
	mux.HandleFunc("GET /lancamentos/{id}/editar", s.editTxPage)
	mux.HandleFunc("POST /lancamentos/{id}", s.updateTx)
	mux.HandleFunc("POST /lancamentos/{id}/excluir", s.deleteTx)
	mux.HandleFunc("POST /previstos/confirmar", s.confirmOccurrence)
	mux.HandleFunc("POST /previstos/pular", s.skipOccurrence)
	mux.HandleFunc("POST /previstos/restaurar", s.unskipOccurrence)

	mux.HandleFunc("GET /recorrentes", s.recurrencesPage)
	mux.HandleFunc("POST /recorrentes", s.saveRecurrence)
	mux.HandleFunc("POST /recorrentes/{id}", s.saveRecurrence)
	mux.HandleFunc("POST /recorrentes/{id}/excluir", s.deleteRecurrence)
	mux.HandleFunc("POST /recorrentes/sugerir", s.suggestRecurrences)
	mux.HandleFunc("POST /recorrentes/{id}/aceitar", s.acceptRecurrence)
	mux.HandleFunc("POST /recorrentes/{id}/descartar", s.dismissRecurrence)

	mux.HandleFunc("GET /dividas", s.debtsPage)
	mux.HandleFunc("POST /dividas", s.saveDebt)
	mux.HandleFunc("POST /dividas/{id}", s.saveDebt)
	mux.HandleFunc("POST /dividas/{id}/excluir", s.deleteDebt)
	mux.HandleFunc("GET /cartoes", s.cardsPage)
	mux.HandleFunc("POST /cartoes", s.saveCard)
	mux.HandleFunc("POST /cartoes/{id}", s.saveCard)
	mux.HandleFunc("POST /cartoes/{id}/excluir", s.deleteCard)
	mux.HandleFunc("GET /cartoes/{id}/fatura", s.statementPage)
	mux.HandleFunc("POST /cartoes/{id}/fatura", s.setStatementTotal)
	mux.HandleFunc("POST /lancamentos/{id}/parcelas/excluir", s.deleteInstallments)
	mux.HandleFunc("POST /lancamentos/{id}/categoria", s.recategorize)
	mux.HandleFunc("POST /lancamentos/{id}/fixo", s.setFixed)
	mux.HandleFunc("GET /custo-mensal", s.monthlyCostPage)
	mux.HandleFunc("POST /custo-mensal/diluir", s.saveSpread)
	mux.HandleFunc("POST /custo-mensal/diluidas/{id}/excluir", s.deleteSpread)

	mux.HandleFunc("GET /perfil", s.profilePage(tabAccount))
	mux.HandleFunc("GET /perfil/preferencias", s.profilePage(tabPrefs))
	mux.HandleFunc("GET /perfil/categorias", s.profilePage(tabCategories))
	mux.HandleFunc("GET /perfil/agentes", s.profilePage(tabAgents))
	mux.HandleFunc("GET /perfil/compartilhar", s.profilePage(tabShare))
	mux.HandleFunc("GET /perfil/open-finance", s.openFinancePage)
	mux.HandleFunc("POST /config/open-finance/token", s.openFinanceToken)
	mux.HandleFunc("POST /config/pluggy", s.savePluggyAccount)
	mux.HandleFunc("POST /config/open-finance/pessoas", s.saveHousehold)
	mux.HandleFunc("POST /config/pluggy/remover", s.deletePluggyAccount)
	mux.HandleFunc("POST /config/open-finance", s.linkOpenFinance)
	mux.HandleFunc("POST /config/open-finance/sincronizar", s.syncOpenFinance)
	mux.HandleFunc("POST /config/open-finance/reimportar", s.reimportOpenFinance)
	mux.HandleFunc("POST /config/open-finance/{id}/remover", s.unlinkOpenFinance)
	mux.HandleFunc("GET /perfil/open-finance/{id}/revisar", s.reviewOpenFinance)
	mux.HandleFunc("GET /perfil/open-finance/{id}/fora", s.leftOutOpenFinance)
	mux.HandleFunc("POST /config/open-finance/{id}/importar", s.importOpenFinance)
	mux.HandleFunc("POST /config/open-finance/{id}/conta", s.setOpenFinanceBank)
	mux.HandleFunc("GET /investimentos", s.investmentsPage)
	mux.HandleFunc("POST /investimentos/bens", s.saveAsset)
	mux.HandleFunc("POST /investimentos/bens/{id}", s.saveAsset)
	mux.HandleFunc("POST /investimentos/bens/{id}/excluir", s.deleteAsset)
	mux.HandleFunc("POST /investimentos/cripto/ajuste", s.saveCryptoAdjust)
	mux.HandleFunc("POST /investimentos/cripto/atualizar", s.refreshCrypto)
	mux.HandleFunc("POST /investimentos/atualizar", s.refreshInvestments)
	mux.HandleFunc("GET /perfil/binance", s.binancePage)
	mux.HandleFunc("POST /config/investimentos", s.saveInvestmentsModule)
	mux.HandleFunc("POST /config/binance", s.saveBinanceKey)
	mux.HandleFunc("POST /config/binance/remover", s.deleteBinanceKey)
	// the old Config page lives in the profile now
	mux.Handle("GET /config", http.RedirectHandler("/perfil", http.StatusMovedPermanently))
	mux.HandleFunc("POST /config/orcamento", s.saveBudget)
	mux.HandleFunc("POST /config/cartoes", s.saveCardsModule)
	mux.HandleFunc("POST /config/moeda", s.saveDisplayCurrency)
	mux.HandleFunc("POST /config/memorias/apagar", s.forgetCategory)
	mux.HandleFunc("POST /config/contas", s.saveCashAccount)
	mux.HandleFunc("POST /config/contas/{id}", s.saveCashAccount)
	mux.HandleFunc("POST /config/contas/{id}/excluir", s.deleteCashAccount)
	mux.HandleFunc("POST /config/contas/{id}/open-finance", s.cashAccountSources)
	mux.HandleFunc("POST /config/categorias", s.addCategory)
	mux.HandleFunc("POST /config/categorias/{id}/renomear", s.renameCategory)
	mux.HandleFunc("POST /config/categorias/{id}/excluir", s.deleteCategory)
	mux.HandleFunc("POST /config/categorias/{id}/orcamento", s.categoryBudget)
	mux.HandleFunc("POST /orcamento/categorias", s.budgetCategories)
	mux.HandleFunc("GET /export/lancamentos.csv", s.exportCSV)
	mux.HandleFunc("GET /export/dados.json", s.exportJSON)
	mux.HandleFunc("POST /config/excluir-conta", s.deleteAccount)
	mux.HandleFunc("POST /config/compartilhar", s.inviteMember)
	mux.HandleFunc("POST /config/convites/{id}/cancelar", s.cancelInvite)
	mux.HandleFunc("POST /config/membros/{id}/remover", s.removeMember)
	mux.HandleFunc("POST /config/sair-da-carteira", s.leaveLedger)
	mux.HandleFunc("POST /convites/{id}/aceitar", s.acceptInvite)
	mux.HandleFunc("POST /convites/{id}/recusar", s.declineInvite)
	mux.HandleFunc("GET /privacidade", s.legalPage("privacy", "Política de Privacidade"))
	mux.HandleFunc("GET /como-usar", s.legalPage("guide", "Como usar"))
	mux.HandleFunc("GET /seguranca", s.trustPage)
	mux.HandleFunc("POST /seguranca", s.acceptTrust)
	mux.HandleFunc("GET /admin", s.adminPage)
	mux.HandleFunc("POST /admin/usuarios/{id}/{action}", s.adminAction)
	mux.HandleFunc("GET /termos", s.legalPage("terms", "Termos de Uso"))
	mux.HandleFunc("POST /config/mcp", s.createMCP)
	mux.HandleFunc("POST /config/mcp/{id}/revogar", s.revokeMCP)
	if s.mcp != nil {
		mux.Handle("/mcp/{token}", s.mcpGate(s.mcp))
	}

	return metrics.Instrument(s.middleware(metrics.Route(mux)))
}

// healthCacheTTL bounds how often a flood of /healthz (a public URL) can
// reach the database.
const healthCacheTTL = 2 * time.Second

// healthz answers 200 "ok" when the database responds within 2 s and 503
// otherwise; uptime monitors and the deploy check call it.
func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	s.healthMu.Lock()
	if time.Since(s.healthAt) > healthCacheTTL {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		s.healthErr = s.app.Ping(ctx)
		cancel()
		s.healthAt = time.Now()
		if s.healthErr != nil {
			logErr(fmt.Errorf("healthz: %w", s.healthErr))
		}
	}
	err := s.healthErr
	s.healthMu.Unlock()
	w.Header().Set("Cache-Control", "no-store")
	if err != nil {
		http.Error(w, "banco de dados indisponível", http.StatusServiceUnavailable)
		return
	}
	w.Write([]byte("ok"))
}

func cacheStatic(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=3600")
		h.ServeHTTP(w, r)
	})
}

// today is the current calendar date in the configured timezone, as UTC midnight.
func (s *Server) today() time.Time { return s.app.Today() }

type page map[string]any

func (s *Server) render(w http.ResponseWriter, r *http.Request, name string, data page) {
	data["Nav"] = name
	data["Now"] = s.app.Now()
	data["Contact"] = s.cfg.ContactEmail
	data["Controller"] = s.cfg.ControllerName
	if svc := svcOf(r); svc != nil {
		a := actorOf(r)
		data["User"] = a.User
		data["PendingRecs"] = svc.Store().PendingRecurrences()
		data["CardsOn"] = svc.CardsEnabled()
		data["InvestOn"] = svc.InvestmentsEnabled()
		data["Section"] = sectionOf(name, data["IsIncome"] == true)
		data["Quick"] = s.quickAdd(r, data)
		data["Shared"] = s.app.IsShared(r.Context(), a)
		if app.IsAdmin(a) {
			data["IsAdmin"] = true
			data["PendingUsers"] = s.app.PendingCount(r.Context(), a)
		}
	} else {
		data["Google"] = s.google != nil
		data["DevLogin"] = s.cfg.DevLogin
		data["PasswordLogin"] = s.cfg.Password
	}
	if _, ok := data["Flash"]; !ok {
		data["Flash"] = r.URL.Query().Get("msg")
	}
	t := s.tpl[name]
	if svc := svcOf(r); svc != nil {
		disp := svc.Display()
		data["Display"] = disp
		var err error
		if t, err = withDisplay(t, s.tplBase[name], disp); err != nil {
			s.fail(w, err)
			return
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := t.Execute(w, data); err != nil {
		log.Printf("render %s: %v", name, err)
	}
}

// sectionOf is the header tab a page belongs to: recurrences and cards live
// inside Gastos (or Receitas), debts keep their own tab.
func sectionOf(name string, income bool) string {
	switch name {
	case "dashboard":
		return "inicio"
	case "debts":
		return "dividas"
	case "monthly_cost":
		return "custo"
	case "investments", "networth":
		return "investimentos"
	case "list", "recurrences", "edit_tx":
		if income {
			return "receitas"
		}
		return "gastos"
	case "cards", "statement":
		return "gastos"
	}
	return ""
}

// quickAdd feeds the header's "+" pop-up, which adds a gasto or a receita
// from any page.
type quickAddData struct {
	Kind             string
	Date             time.Time
	ExpCats, IncCats []db.Category
	Cards            []finance.CreditCard
	Debts            []db.Debt
	NewRec           finance.Recurrence
}

func (s *Server) quickAdd(r *http.Request, data page) quickAddData {
	st := svcOf(r).Store()
	q := quickAddData{Kind: string(finance.Expense), Date: s.today(), Cards: activeCards(r),
		NewRec: finance.Recurrence{Interval: 1, EndMode: finance.EndNever}}
	if data["Section"] == "receitas" {
		q.Kind = string(finance.Income)
	}
	if d, ok := data["DefaultDate"].(time.Time); ok {
		q.Date = d
	}
	q.ExpCats, _ = st.Categories(finance.Expense)
	q.IncCats, _ = st.Categories(finance.Income)
	q.Debts, _ = st.Debts(s.today())
	return q
}

// fail answers 400 with the message for invalid input, 500 otherwise.
func (s *Server) fail(w http.ResponseWriter, err error) {
	if app.IsValidation(err) {
		badRequest(w, err.Error())
		return
	}
	logErr(err)
	http.Error(w, "Erro interno. Tente de novo; se continuar, avise o responsável.", http.StatusInternalServerError)
}

func logErr(err error) { log.Printf("error: %v", err) }

func badRequest(w http.ResponseWriter, msg string) { http.Error(w, msg, http.StatusBadRequest) }

// back redirects to a local path supplied by the form, or fallback.
func back(w http.ResponseWriter, r *http.Request, fallback string) {
	to := r.FormValue("back")
	if !strings.HasPrefix(to, "/") || strings.HasPrefix(to, "//") || strings.Contains(to, "\\") {
		to = fallback
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

func (s *Server) monthParam(r *http.Request) finance.Month {
	if m, err := finance.ParseMonth(r.URL.Query().Get("mes")); err == nil {
		return m
	}
	return finance.MonthOf(s.today())
}

func pathID(r *http.Request) (int64, error) { return strconv.ParseInt(r.PathValue("id"), 10, 64) }

func formID(r *http.Request, key string) int64 {
	n, _ := strconv.ParseInt(r.FormValue(key), 10, 64)
	return n
}

func formInt(r *http.Request, key string, def int) int {
	n, err := strconv.Atoi(r.FormValue(key))
	if err != nil {
		return def
	}
	return n
}

// ---------- template helpers ----------

// moneyInput formats cents for an <input>, e.g. "1234,56".
func moneyInput(cents int64) string {
	if cents == 0 {
		return ""
	}
	return strings.Replace(fmt.Sprintf("%.2f", float64(cents)/100), ".", ",", 1)
}

func pct(f float64) string { return fmt.Sprintf("%.0f%%", f*100) }

// barPct is a/b as an integer percentage clamped to [0, 100] for CSS widths.
func barPct(a, b int64) int {
	if b <= 0 || a <= 0 {
		return 0
	}
	p := int(a * 100 / b)
	if p > 100 {
		return 100
	}
	return p
}

// ago says how long before now t was, in pt-BR ("há 3 dias"); zero = never.
// Last use is recorded every few minutes, so anything under 5 min is "agora".
func ago(t, now time.Time) string {
	if t.IsZero() {
		return "nunca"
	}
	d := now.Sub(t)
	plural := func(n int, one, many string) string {
		if n == 1 {
			return "há 1 " + one
		}
		return fmt.Sprintf("há %d %s", n, many)
	}
	switch {
	case d < 5*time.Minute:
		return "agora há pouco"
	case d < time.Hour:
		return fmt.Sprintf("há %d min", int(d.Minutes()))
	case d < 24*time.Hour:
		return plural(int(d.Hours()), "hora", "horas")
	case d < 30*24*time.Hour:
		return plural(int(d.Hours()/24), "dia", "dias")
	case d < 365*24*time.Hour:
		return plural(int(d.Hours()/24/30), "mês", "meses")
	}
	return plural(int(d.Hours()/24/365), "ano", "anos")
}

type option struct {
	V int
	L string
}

var intervalOptions = []option{{1, "Mensal"}, {2, "Bimestral"}, {3, "Trimestral"}, {6, "Semestral"}, {12, "Anual"}}

var weekdays = [...]string{"dom", "seg", "ter", "qua", "qui", "sex", "sáb"}

// brl formats cents as "R$ 1.234,56" wrapped in the money marker that the
// "Ocultar valores" toggle masks (app.css, privacy.js). In attributes
// html/template strips the tags; use brlText there to make that explicit.
func brl(cents int64) template.HTML { return moneySpan(finance.BRL(cents)) }

// moneySpan wraps a formatted amount in the "Ocultar valores" marker.
func moneySpan(s string) template.HTML {
	return template.HTML(`<span class="money"><span>` + template.HTMLEscapeString(s) + `</span></span>`)
}

// monthURL is base (a path, maybe with a query) showing month m.
func monthURL(base string, m finance.Month) string {
	sep := "?"
	if strings.Contains(base, "?") {
		sep = "&"
	}
	return base + sep + "mes=" + m.String()
}

var funcs = template.FuncMap{
	"brl":     brl,
	"brlText": finance.BRL,
	"money":   moneyInput,
	"pct":     pct,
	"barPct":  barPct,
	"ratio": func(a, b int64) float64 {
		if b == 0 {
			return 0
		}
		return float64(a) / float64(b)
	},
	"dm":      func(t time.Time) string { return t.Format("02/01") },
	"inList":  func(v string, list []string) bool { return slices.Contains(list, v) },
	"dmy":     func(t time.Time) string { return t.Format("02/01/2006") },
	"iso":     func(t time.Time) string { return t.Format("2006-01-02") },
	"weekday": func(t time.Time) string { return weekdays[t.Weekday()] },
	"neg":     func(v int64) bool { return v < 0 },
	"abs": func(v int64) int64 {
		if v < 0 {
			return -v
		}
		return v
	},
	"json": func(v any) (template.JS, error) { b, err := json.Marshal(v); return template.JS(b), err },
	"add":  func(a, b int) int { return a + b },
	"sub":  func(a, b int64) int64 { return a - b },
	// pctNum prints a percentage without trailing zeros, with a comma: 120 / 12,5
	"pctNum": func(f float64) string {
		return strings.Replace(strconv.FormatFloat(math.Round(f*10)/10, 'f', -1, 64), ".", ",", 1)
	},
	"pct2":       func(f float64) string { return strings.Replace(strconv.FormatFloat(f, 'f', 2, 64), ".", ",", 1) },
	"isZeroTime": func(t time.Time) bool { return t.IsZero() },
	"ago":        ago,
	"cryptoQty":  cryptoQty,
	"walletName": walletName,
	"intervals":  func() []option { return intervalOptions },
	"newDebt":    func() db.Debt { return db.Debt{} },
	"newAsset":   func(today time.Time) db.Asset { return db.Asset{ValueDate: today} },
	// signed is a money amount with its sign: "+R$ 1.234,56" / "-R$ 12,00"
	"signed": func(cents int64) template.HTML {
		if cents > 0 {
			return moneySpan("+" + finance.BRL(cents))
		}
		return moneySpan(finance.BRL(cents))
	},
	// gainPct is a gain already in percent with its sign: "+12,3%"
	// (template.HTML: a bare "+" would be escaped; the text is only digits and signs)
	"gainPct": func(p float64) template.HTML {
		s := strings.Replace(fmt.Sprintf("%.1f%%", p), ".", ",", 1)
		if p > 0 {
			s = "+" + s
		}
		return template.HTML(s)
	},
	"newCard":  func() finance.CreditCard { return finance.CreditCard{} },
	"monthURL": monthURL,
	"useText":  app.UseText,
	"dict": func(kv ...any) map[string]any {
		m := map[string]any{}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1]
		}
		return m
	},
	"isLocal": func(u db.User) bool { return strings.HasPrefix(u.GoogleSub, db.LocalSubPrefix) },
	"initial": func(u db.User) string {
		for _, r := range strings.TrimSpace(u.Name + u.Email) {
			return strings.ToUpper(string(r))
		}
		return "?"
	},
	"asset": func(name string) string { return "/static/" + name + "?v=" + assetVersion },
	// rate prints a % rate with a comma and no trailing zeros: 0,9631393
	"rate": func(f float64) string {
		return strings.Replace(strconv.FormatFloat(f, 'f', -1, 64), ".", ",", 1)
	},
	"pctDec": func(f float64) string { return strings.Replace(fmt.Sprintf("%.1f%%", f*100), ".", ",", 1) },
	// pctWidth is a CSS width (0..100) with one decimal so small progress still shows
	"pctWidth": func(f float64) string { return fmt.Sprintf("%.1f", math.Max(0, math.Min(100, f*100))) },
	"kindLabel": func(k finance.Kind) string {
		if k == finance.Income {
			return "Receita"
		}
		return "Gasto"
	},
	"payMethods": func() []finance.PaymentMethod { return finance.PaymentMethods },
	"currencies": func() []finance.Currency { return finance.Currencies },
	"origMoney":  origMoney,
	"reais":      brl, // always in reais, whatever the display currency
	"rateText":   rateText,
	"bucketLabel": func(b finance.Bucket) string {
		switch b {
		case finance.Card:
			return "Cartão"
		case finance.Fixed:
			return "Fixos"
		}
		return "Outros"
	},
}
