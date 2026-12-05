package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"controle-gastos/internal/db"
	"controle-gastos/internal/db/dbtest"
	"controle-gastos/internal/finance"
)

// fakeOF is an in-memory Pluggy: items by id, accounts by item,
// transactions by account.
type fakeOF struct {
	items    map[string]OFItem
	accounts map[string][]OFAccount
	txs      map[string][]OFTransaction
	invs     map[string][]OFInvestment
	invErr   error
	deleted  []string
	froms    []time.Time
	badCreds bool
	bills    map[string][]OFBill
}

func (f *fakeOF) Bills(_ context.Context, acc string) ([]OFBill, error) { return f.bills[acc], nil }

func newFakeOF() *fakeOF {
	return &fakeOF{items: map[string]OFItem{}, accounts: map[string][]OFAccount{}, txs: map[string][]OFTransaction{}, invs: map[string][]OFInvestment{}, bills: map[string][]OFBill{}}
}

func (f *fakeOF) Verify(context.Context) error {
	if f.badCreds {
		return invalid("a Pluggy recusou o client id e o secret: confira em dashboard.pluggy.ai")
	}
	return nil
}
func (f *fakeOF) ClientUserID(ledgerID int64) string {
	return "cg-" + string(rune('a'+ledgerID%26)) + "-test"
}
func (f *fakeOF) ConnectToken(_ context.Context, cu, itemID string) (string, error) {
	return "tok:" + cu + ":" + itemID, nil
}
func (f *fakeOF) Item(_ context.Context, id string) (OFItem, error) {
	it, ok := f.items[id]
	if !ok {
		return it, &httpError{status: http.StatusNotFound}
	}
	return it, nil
}
func (f *fakeOF) Accounts(_ context.Context, id string) ([]OFAccount, error) {
	return f.accounts[id], nil
}
func (f *fakeOF) Investments(_ context.Context, id string) ([]OFInvestment, error) {
	if f.invErr != nil {
		return nil, f.invErr
	}
	return f.invs[id], nil
}
func (f *fakeOF) Transactions(_ context.Context, acc string, from time.Time) ([]OFTransaction, error) {
	f.froms = append(f.froms, from)
	var out []OFTransaction
	for _, t := range f.txs[acc] {
		if ofDate(t.Date, time.UTC).Before(from) {
			continue
		}
		out = append(out, t)
	}
	return out, nil
}
func (f *fakeOF) DeleteItem(_ context.Context, id string) error {
	f.deleted = append(f.deleted, id)
	return nil
}

func (f *fakeOF) addItem(s *Service, id string) {
	it := OFItem{ID: id, Status: "UPDATED", ClientUserID: f.ClientUserID(s.st.LedgerID())}
	it.Connector.Name = "Nubank"
	f.items[id] = it
}

func ofTx(id, date, typ string, amount float64, desc string) OFTransaction {
	return OFTransaction{ID: id, Date: date + "T12:00:00.000Z", Type: typ, Amount: amount, Description: desc, Status: "POSTED", Currency: "BRL"}
}

func TestOpenFinanceLink(t *testing.T) {
	// two ledgers in one database: an item belongs to one of them only
	pool := dbtest.Open(t)
	l1, err := pool.CreateLedger(context.Background(), "A")
	if err != nil {
		t.Fatal(err)
	}
	l2, err := pool.CreateLedger(context.Background(), "B")
	if err != nil {
		t.Fatal(err)
	}
	clock := func() time.Time { return d("2026-11-16") }
	s := New(pool.Ledger(l1), time.UTC).withClock(clock)
	other := New(pool.Ledger(l2), time.UTC).withClock(clock)
	if _, err := s.LinkOpenFinance("item-00000001", time.Time{}); err == nil || !strings.Contains(err.Error(), "não está liberado") {
		t.Fatalf("off: %v", err)
	}
	f := newFakeOF()
	s.SetOpenFinance(f)
	f.addItem(s, "item-00000001")

	mustInvalid(t, func() error { _, err := s.LinkOpenFinance("x y", time.Time{}); return err }(), "conexão inválida")
	mustInvalid(t, func() error { _, err := s.LinkOpenFinance("item-99999999", time.Time{}); return err }(), "não encontrada")
	mustInvalid(t, func() error { _, err := s.LinkOpenFinance("item-00000001", d("2026-12-01")); return err }(), "futuro")

	it, err := s.LinkOpenFinance("item-00000001", time.Time{})
	if err != nil || it.Connector != "Nubank" || !it.ImportFrom.IsZero() {
		t.Fatalf("link: %+v %v", it, err)
	}
	// linking again keeps one connection
	if _, err := s.LinkOpenFinance("item-00000001", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if items, _ := s.OpenFinanceItems(); len(items) != 1 {
		t.Fatalf("items: %+v", items)
	}
	tok, err := s.OpenFinanceConnectToken(it.ID)
	if err != nil || !strings.HasSuffix(tok, ":item-00000001") {
		t.Fatalf("token for update: %q %v", tok, err)
	}

	// an item created for another ledger (another clientUserId) is refused,
	// and so is one already linked to another ledger
	other.SetOpenFinance(f)
	mustInvalid(t, func() error { _, err := other.LinkOpenFinance("item-00000001", time.Time{}); return err }(), "não foi criada por esta carteira")
	// even if the provider said it was theirs: already linked to the first ledger
	stolen := f.items["item-00000001"]
	stolen.ClientUserID = f.ClientUserID(l2)
	f.items["item-00000001"] = stolen
	mustInvalid(t, func() error { _, err := other.LinkOpenFinance("item-00000001", time.Time{}); return err }(), "não foi criada por esta carteira")
	if items, _ := other.OpenFinanceItems(); len(items) != 0 {
		t.Fatalf("other ledger sees %+v", items)
	}
	f.addItem(s, "item-00000001")

	// the daily job syncs the ledger with a connection and its own Pluggy
	// account, while the person who saved it still has the module
	ctx := context.Background()
	u, err := pool.UpsertGoogleUser(ctx, db.GoogleUser{Sub: "g-ana", Email: "ana@x.com", Name: "Ana", EmailVerified: true}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := pool.SetOpenFinance(ctx, u.ID, true); err != nil {
		t.Fatal(err)
	}
	sealer := testSealer(t)
	owner := New(pool.Ledger(l1).WithUser(u.ID), time.UTC).withClock(clock)
	owner.SetOpenFinanceAccess(true, func(string, string) OpenFinance { return f }, sealer)
	if _, err := owner.SaveOpenFinanceCredentials("client-0001", "sk-secret"); err != nil {
		t.Fatal(err)
	}
	a := NewApp(pool, time.UTC)
	a.SetClock(clock)
	a.Sealer = sealer
	a.OpenFinanceFactory = func(string, string) OpenFinance { return f }
	if n, _, err := a.SyncAllOpenFinance(ctx); err != nil || n != 1 {
		t.Fatalf("sync all: %d %v", n, err)
	}
	if err := pool.SetOpenFinance(ctx, u.ID, false); err != nil {
		t.Fatal(err)
	}
	if n, _, err := a.SyncAllOpenFinance(ctx); err != nil || n != 0 {
		t.Fatalf("module turned off: %d %v", n, err)
	}

	if err := s.UnlinkOpenFinance(it.ID); err != nil || len(f.deleted) != 1 {
		t.Fatalf("unlink: %v %v", err, f.deleted)
	}
	if items, _ := s.OpenFinanceItems(); len(items) != 0 {
		t.Fatalf("after unlink: %+v", items)
	}
	if ids, _ := pool.OpenFinanceLedgers(context.Background()); len(ids) != 0 {
		t.Fatalf("ledgers after unlink: %v", ids)
	}
}

func TestOpenFinanceSync(t *testing.T) {
	s := newSvc(t)
	f := newFakeOF()
	s.SetOpenFinance(f)
	f.addItem(s, "item-00000001")
	f.accounts["item-00000001"] = []OFAccount{{ID: "acc-bank", Type: "BANK", Currency: "BRL"}, {ID: "acc-card", Type: "CREDIT", Currency: "BRL"}}
	pix := ofTx("t2", "2026-11-05", "DEBIT", -30, "Pix enviado padaria")
	pix.PaymentData = &OFPaymentData{PaymentMethod: "PIX"}
	pending := ofTx("t6", "2026-11-12", "DEBIT", -10, "Compra pendente")
	pending.Status = "PENDING"
	parcel := ofTx("c2", "2026-11-08", "DEBIT", 100, "Loja X")
	parcel.CreditCardMetadata = &OFCardMetadata{InstallmentNumber: 2, TotalInstallments: 5, PurchaseDate: "2026-11-07T10:00:00.000Z"}
	f.txs["acc-bank"] = []OFTransaction{
		ofTx("t0", "2026-10-20", "CREDIT", 900, "antes da data inicial"),
		ofTx("t1", "2026-11-03", "CREDIT", 5000, "Salário ACME"),
		pix,
		ofTx("t3", "2026-11-10", "DEBIT", -1200, "Pagamento de fatura Nubank"),
		ofTx("t4", "2026-11-11", "DEBIT", -42.5, "Mercado Bom"),
		ofTx("t5", "2026-11-11", "DEBIT", -77, "Farmácia"), // already entered by hand
		pending,
	}
	f.txs["acc-card"] = []OFTransaction{
		ofTx("c1", "2026-11-06", "DEBIT", 59.9, "Ifd*Pizzaria"),
		parcel,
		ofTx("c3", "2026-11-09", "CREDIT", -1200, "Pagamento recebido"),
	}
	// history: Mercado Bom was Alimentação; the pharmacy was entered by hand
	if _, err := s.AddTx(TxIn{Kind: finance.Expense, Date: d("2026-10-02"), Amount: 1000, Category: CategoryRef{Name: "Alimentação"}, Description: "Mercado Bom", Payment: finance.Debit}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddTx(TxIn{Kind: finance.Expense, Date: d("2026-11-12"), Amount: 7700, Category: CategoryRef{Name: "Saúde"}, Description: "farmacia", Payment: finance.Debit}); err != nil {
		t.Fatal(err)
	}
	it, err := s.LinkOpenFinance("item-00000001", d("2026-11-01"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetOpenFinanceBank(it.ID, true); err != nil {
		t.Fatal(err)
	}

	// the preview saves nothing
	p, err := s.PreviewOpenFinance(it.ID)
	if err != nil || p.New != 5 || p.Skipped != 2 || p.Duplicates != 1 || p.Recurrence != 0 {
		t.Fatalf("preview: %+v %v", p, err)
	}
	for _, row := range p.Rows {
		if row.Description == "Farmácia" && !strings.Contains(row.Note, "12/11/2026") {
			t.Errorf("duplicate note: %+v", row)
		}
	}
	if txs, _ := s.st.Transactions(d("2026-11-01"), d("2026-12-31")); len(txs) != 1 {
		t.Fatalf("preview saved something: %d", len(txs))
	}
	r, err := s.ImportOpenFinance(it.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	// t1, t2, t4, c1, c2 imported; t3 (bill payment) and c3 (card payment) skipped; t5 duplicate
	if r.Imported != 5 || r.Skipped != 2 || r.Duplicates != 1 || r.Error != "" {
		t.Fatalf("result: %+v", r)
	}
	txs, _ := s.st.Transactions(d("2026-11-01"), d("2026-12-31"))
	got := map[string]finance.Entry{}
	for _, e := range txs {
		got[e.Description] = e
	}
	// the description says it is pay: Salário, even without the bank's category
	if e := got["Salário ACME"]; e.Kind != finance.Income || e.Amount != 500000 || e.Category != "Salário" {
		t.Fatalf("income: %+v", e)
	}
	if e := got["Pix enviado padaria"]; e.Payment != finance.Pix || e.Amount != 3000 {
		t.Fatalf("pix: %+v", e)
	}
	if e := got["Mercado Bom"]; e.Category != "Alimentação" || e.Payment != finance.Debit || e.Amount != 4250 {
		t.Fatalf("category from history: %+v", e)
	}
	// parcel 2 is dated a month after the purchase, like the app's own parcels
	if e := got["Loja X 2/5"]; e.Payment != finance.Credit || !e.Date.Equal(d("2026-12-07")) || e.InstallmentN != 2 || e.InstallmentOf != 5 {
		t.Fatalf("card parcel: %+v", e)
	}
	if _, ok := got["Pagamento de fatura Nubank"]; ok {
		t.Fatal("bill payment imported")
	}
	if src, _ := s.st.TxSource(got["Ifd*Pizzaria"].ID); src != SourceOpenFinance {
		t.Fatalf("source %q", src)
	}

	// a second sync imports nothing again, even after the user deletes one
	if _, err := s.DeleteTx(got["Mercado Bom"].ID); err != nil {
		t.Fatal(err)
	}
	res, err := s.SyncOpenFinance()
	if err != nil || res.Imported != 0 || res.Items[0].Duplicates != 0 {
		t.Fatalf("resync: %+v %v", res, err)
	}
	// it looks back 30 days from the last sync, never before the start date
	if last := f.froms[len(f.froms)-1]; !last.Equal(d("2026-11-01")) {
		t.Fatalf("from %v", last)
	}
	// the pending one is imported once it posts
	f.txs["acc-bank"][6].Status = "POSTED"
	if res, _ = s.SyncOpenFinance(); res.Imported != 1 {
		t.Fatalf("posted later: %+v", res)
	}
	items, _ := s.OpenFinanceItems()
	if items[0].SyncedAt.IsZero() || items[0].SyncError != "" {
		t.Fatalf("item after sync: %+v", items[0])
	}
}

func TestOpenFinanceSyncCard(t *testing.T) {
	s := newSvc(t)
	f := newFakeOF()
	s.SetOpenFinance(f)
	f.addItem(s, "item-00000001")
	f.accounts["item-00000001"] = []OFAccount{{ID: "acc-card", Type: "CREDIT", Currency: "BRL"}}
	f.txs["acc-card"] = []OFTransaction{ofTx("c1", "2026-11-06", "DEBIT", 59.9, "Livraria")}
	card, err := s.SaveCard(CardIn{Name: "Nubank", ClosingDay: 3, DueDay: 10, Active: true})
	if err != nil {
		t.Fatal(err)
	}
	it, err := s.LinkOpenFinance("item-00000001", d("2026-11-01"))
	if err != nil {
		t.Fatal(err)
	}
	if res, err := s.ImportOpenFinance(it.ID, nil); err != nil || res.Imported != 1 {
		t.Fatalf("sync: %+v %v", res, err)
	}
	txs, _ := s.st.Transactions(d("2026-11-01"), d("2026-12-31"))
	if len(txs) != 1 || txs[0].CardID != card || txs[0].Statement.String() != "2026-12" || !txs[0].CashDate.Equal(d("2026-12-10")) {
		t.Fatalf("on the only card: %+v", txs)
	}
}

func TestPluggyClient(t *testing.T) {
	var auths int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/auth":
			auths++
			var b map[string]string
			json.NewDecoder(r.Body).Decode(&b)
			if b["clientId"] != "id" || b["clientSecret"] != "secret" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			json.NewEncoder(w).Encode(map[string]string{"apiKey": "k1"})
		case r.Header.Get("X-API-KEY") != "k1":
			w.WriteHeader(http.StatusUnauthorized)
		case r.URL.Path == "/connect_token":
			var b map[string]any
			json.NewDecoder(r.Body).Decode(&b)
			opts, _ := b["options"].(map[string]any)
			json.NewEncoder(w).Encode(map[string]string{"accessToken": "ct-" + opts["clientUserId"].(string)})
		case r.URL.Path == "/v2/transactions":
			q := r.URL.Query()
			if q.Get("accountId") != "acc" || q.Get("dateFrom") != "2026-11-01" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			switch q.Get("after") {
			case "":
				next := "?accountId=acc&dateFrom=2026-11-01&after=abc%2B%3D"
				json.NewEncoder(w).Encode(map[string]any{"results": []OFTransaction{{ID: "1"}}, "next": next})
			case "abc+=":
				json.NewEncoder(w).Encode(map[string]any{"results": []OFTransaction{{ID: "2"}}, "next": nil})
			default:
				w.WriteHeader(http.StatusBadRequest)
			}
		case r.URL.Path == "/investments":
			q := r.URL.Query()
			if q.Get("itemId") != "it-1" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			res := []map[string]any{{"id": "i" + q.Get("page"), "name": "CDB", "balance": 1234.56, "type": "FIXED_INCOME", "subtype": "CDB"}}
			json.NewEncoder(w).Encode(map[string]any{"results": res, "page": q.Get("page"), "totalPages": 2})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	old := pluggyURL
	pluggyURL = srv.URL
	defer func() { pluggyURL = old }()

	p := NewPluggy("id", "secret")
	ctx := context.Background()
	// per ledger and per application; rotating the secret keeps it
	if p.ClientUserID(1) == p.ClientUserID(2) || p.ClientUserID(1) != NewPluggy("id", "rotated").ClientUserID(1) || p.ClientUserID(1) == NewPluggy("other", "secret").ClientUserID(1) {
		t.Fatal("client user id must be per ledger, per application and survive a secret rotation")
	}
	tok, err := p.ConnectToken(ctx, p.ClientUserID(7), "")
	if err != nil || tok != "ct-"+p.ClientUserID(7) {
		t.Fatalf("token: %q %v", tok, err)
	}
	txs, err := p.Transactions(ctx, "acc", d("2026-11-01"))
	if err != nil || len(txs) != 2 || txs[1].ID != "2" {
		t.Fatalf("pages: %+v %v", txs, err)
	}
	invs, err := p.Investments(ctx, "it-1")
	if err != nil || len(invs) != 2 || invs[1].ID != "i2" || invs[0].Balance != 1234.56 || invs[0].Subtype != "CDB" {
		t.Fatalf("investments: %+v %v", invs, err)
	}
	if auths != 1 {
		t.Fatalf("api key reused: %d auths", auths)
	}
	var he *httpError
	if _, err := p.Item(ctx, "nope"); err == nil || !errors.As(err, &he) || he.status != http.StatusNotFound {
		t.Fatalf("404: %v", err)
	}
	for in, want := range map[string]string{"?a=1&after=x": "x", "https://api.pluggy.ai/v2/transactions?after=y%3D": "y=", "Zm9v==": "Zm9v=="} {
		if got := cursorAfter(in); got != want {
			t.Errorf("cursorAfter(%q) = %q", in, got)
		}
	}
}

// With a wallet already filled in: existing parcels, a recurrence and a
// fatura entered as one total are not repeated.
func TestOpenFinanceExistingData(t *testing.T) {
	s := newSvc(t)
	f := newFakeOF()
	s.SetOpenFinance(f)
	f.addItem(s, "item-00000001")
	f.accounts["item-00000001"] = []OFAccount{{ID: "bank", Type: "BANK"}, {ID: "card", Type: "CREDIT"}}
	parcel := func(id string, n int, amount float64, posted string) OFTransaction {
		t := ofTx(id, posted, "DEBIT", amount, "Magazine")
		t.CreditCardMetadata = &OFCardMetadata{InstallmentNumber: n, TotalInstallments: 10, PurchaseDate: "2026-08-20T10:00:00Z"}
		return t
	}
	f.txs["bank"] = []OFTransaction{
		ofTx("rent", "2026-11-06", "DEBIT", -2010, "PIX ENVIADO IMOBILIARIA"), // the rent recurrence, a bit more this month
		ofTx("gym", "2026-11-08", "DEBIT", -120, "Academia"),
	}
	f.txs["card"] = []OFTransaction{
		parcel("p3", 3, 150.03, "2026-10-28"),               // entered by a statement import as 3/10, 3 cents apart
		ofTx("sept", "2026-09-10", "DEBIT", 80, "Livraria"), // september's fatura was entered as a total
	}
	// the statement "3/10" line created parcels 3..10 dated from its own date
	if _, err := s.AddTx(TxIn{Kind: finance.Expense, Date: d("2026-08-20"), Amount: 15000, Category: CategoryRef{Name: "Compras"},
		Description: "Magazine", Payment: finance.Credit, Installments: 10, InstallmentN: 3, ParcelAmount: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveRecurrence(RecIn{Kind: finance.Expense, Description: "Aluguel", Category: CategoryRef{Name: "Moradia"}, Amount: 200000,
		Day: 5, Interval: 1, Start: finance.MonthOf(d("2026-01-01")), EndMode: "never", Active: true, Payment: finance.Pix}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddTx(TxIn{Kind: finance.Expense, Date: d("2026-10-05"), Amount: 90000, Category: CategoryRef{Name: "Fatura cartão"},
		Description: "Fatura", Payment: finance.Credit}); err != nil {
		t.Fatal(err)
	}
	it, err := s.LinkOpenFinance("item-00000001", time.Time{}) // all history
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetOpenFinanceBank(it.ID, true); err != nil {
		t.Fatal(err)
	}
	p, err := s.PreviewOpenFinance(it.ID)
	if err != nil {
		t.Fatal(err)
	}
	status := map[string]OFRow{}
	for _, r := range p.Rows {
		status[r.ID] = r
	}
	if r := status["pluggy:p3"]; r.Status != OFDuplicate || !strings.Contains(r.Note, "Magazine") {
		t.Errorf("parcel: %+v", r)
	}
	if r := status["pluggy:rent"]; r.Status != OFRecurrence || r.Description != "Aluguel" || r.Category != "Moradia" {
		t.Errorf("rent: %+v", r)
	}
	if r := status["pluggy:sept"]; r.Status != OFDuplicate || !strings.Contains(r.Note, "valor total") {
		t.Errorf("loose fatura: %+v", r)
	}
	if r := status["pluggy:gym"]; r.Status != OFNew {
		t.Errorf("gym: %+v", r)
	}
	if _, err := s.ImportOpenFinance(it.ID, nil); err != nil {
		t.Fatal(err)
	}
	// the rent occurrence is confirmed with the bank's value: no projection left
	es, _ := s.ListTx(TxFilter{From: finance.MonthOf(d("2026-11-01")), To: finance.MonthOf(d("2026-11-01")), IncludeProjected: true, Text: "aluguel"})
	if len(es) != 1 || es[0].Projected || es[0].Amount != 201000 {
		t.Fatalf("rent in november: %+v", es)
	}
	// after deleting the total, the september purchase is imported on the next sync
	all, _ := s.st.AllTransactions()
	for _, e := range all {
		if e.Category == "Fatura cartão" {
			if _, err := s.DeleteTx(e.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	if res, err := s.SyncOpenFinance(); err != nil || res.Imported != 1 {
		t.Fatalf("after removing the total: %+v %v", res, err)
	}
}

func TestOpenFinanceRules(t *testing.T) {
	for desc, want := range map[string]bool{"Aplicação RDB": true, "Resgate RDB": true, "Aplicação em CDB": true,
		"Compra de criptomoedas": true, "Venda de criptomoedas": true, "Resgate de Cashback": false, "Compra no débito Mercado": false} {
		if got := isInvestment("", desc); got != want {
			t.Errorf("isInvestment(%q) = %v", desc, got)
		}
	}
	if !isInvestment("Fixed income", "x") || isInvestment("Groceries", "x") {
		t.Error("investment by category")
	}
	acc := OFAccount{Owner: "GABRIEL DE OLIVEIRA AGUIAR"}
	doc := func(v string) *OFParty {
		p := &OFParty{Name: "x"}
		p.DocumentNumber = &struct {
			Type  string `json:"type"`
			Value string `json:"value"`
		}{"CPF", v}
		return p
	}
	cases := []struct {
		name string
		tx   OFTransaction
		out  bool
		want bool
	}{
		{"pluggy says so", OFTransaction{Category: "Same person transfer"}, true, true},
		{"same document", OFTransaction{PaymentData: &OFPaymentData{Payer: doc("111.222.333-44"), Receiver: doc("11122233344")}}, true, true},
		{"own MEI by name", OFTransaction{Description: "Transferência enviada pelo Pix|53.847.782 GABRIEL DE OLIVEIRA AGUIAR"}, true, true},
		{"someone else", OFTransaction{Description: "Transferência enviada pelo Pix|LUCIANO FERST", PaymentData: &OFPaymentData{Payer: doc("1"), Receiver: doc("2")}}, true, false},
		{"income from employer", OFTransaction{Description: "Transferência Recebida|Tractian Tecnologia Ltda"}, false, false},
	}
	for _, c := range cases {
		if got := isOwnTransfer(acc, c.tx, c.tx.Description, c.out); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
	if isOwnTransfer(OFAccount{Owner: "Ana"}, OFTransaction{Description: "Pix|Ana Maria"}, "Pix|Ana Maria", true) {
		t.Error("a first name alone is not the holder")
	}
	s := newSvc(t)
	if c, ok := s.pluggyCategory(finance.Expense, "Taxi and ride-hailing"); !ok || c.Name != "Transporte" {
		t.Errorf("pluggy category: %+v %v", c, ok)
	}
	if _, ok := s.pluggyCategory(finance.Expense, "Something new"); ok {
		t.Error("unknown pluggy category")
	}
}

// By default only the cards come in; the account is opt-in and asks for a
// new review. Rows the user leaves out never come back.
func TestOpenFinanceCardsFirstAndDiscard(t *testing.T) {
	s := newSvc(t)
	f := newFakeOF()
	s.SetOpenFinance(f)
	f.addItem(s, "item-00000001")
	f.accounts["item-00000001"] = []OFAccount{{ID: "bank", Type: "BANK"}, {ID: "card", Type: "CREDIT"}}
	f.txs["bank"] = []OFTransaction{ofTx("b1", "2026-11-05", "DEBIT", -8, "Pix enviado|Fulano"), ofTx("b2", "2026-11-06", "DEBIT", -300, "Boleto escola")}
	f.txs["card"] = []OFTransaction{ofTx("c1", "2026-11-06", "DEBIT", 59.9, "Livraria"), ofTx("c2", "2026-11-07", "DEBIT", 12, "Padaria")}
	it, err := s.LinkOpenFinance("item-00000001", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.PreviewOpenFinance(it.ID)
	if err != nil || p.New != 2 {
		t.Fatalf("cards only: %+v %v", p, err)
	}
	for _, r := range p.Rows {
		if !r.Card || r.ID == "" {
			t.Fatalf("row: %+v", r)
		}
	}
	// the user leaves the bakery out
	r, err := s.ImportOpenFinance(it.ID, []string{"pluggy:c2"})
	if err != nil || r.Imported != 1 || r.Discarded != 1 {
		t.Fatalf("import: %+v %v", r, err)
	}
	// turning the account on brings its history on the next sync
	if err := s.SetOpenFinanceBank(it.ID, true); err != nil {
		t.Fatal(err)
	}
	p, _ = s.PreviewOpenFinance(it.ID)
	if p.New != 2 || p.Rows[0].Card {
		t.Fatalf("account rows (and not the discarded card row): %+v", p)
	}
	if r, err = s.ImportOpenFinance(it.ID, []string{"pluggy:b1"}); err != nil || r.Imported != 1 {
		t.Fatalf("import account: %+v %v", r, err)
	}
	txs, _ := s.st.Transactions(d("2026-11-01"), d("2026-12-31"))
	if len(txs) != 2 {
		t.Fatalf("want Livraria and Boleto escola, got %+v", txs)
	}
	if err := s.SetOpenFinanceBank(99, true); err == nil {
		t.Fatal("unknown connection")
	}
}

// Category: the user's corrections win, then Pluggy's category, then history.
func TestOpenFinanceCategoryPrecedence(t *testing.T) {
	s := newSvc(t)
	f := newFakeOF()
	s.SetOpenFinance(f)
	f.addItem(s, "item-00000001")
	f.accounts["item-00000001"] = []OFAccount{{ID: "card", Type: "CREDIT"}}
	book := func(id, date string) OFTransaction {
		t := ofTx(id, date, "DEBIT", 40, "Livraria Cultura")
		t.Category = "Bookstore"
		return t
	}
	f.txs["card"] = []OFTransaction{book("b1", "2026-11-03")}
	// history filed this merchant under Lazer; Pluggy says bookstore (Educação)
	if _, err := s.AddTx(TxIn{Kind: finance.Expense, Date: d("2026-10-01"), Amount: 100, Category: CategoryRef{Name: "Lazer"}, Description: "Livraria Cultura", Payment: finance.Credit}); err != nil {
		t.Fatal(err)
	}
	it, err := s.LinkOpenFinance("item-00000001", d("2026-11-01"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ImportOpenFinance(it.ID, nil); err != nil {
		t.Fatal(err)
	}
	imported := func(desc string) finance.Entry {
		txs, _ := s.st.Transactions(d("2026-11-01"), d("2026-12-31"))
		var last finance.Entry
		for _, e := range txs {
			if e.Description == desc {
				last = e
			}
		}
		return last
	}
	e := imported("Livraria Cultura")
	if e.Category != "Educação" {
		t.Fatalf("Pluggy's category over history: %+v", e)
	}
	// the user edits it: from then on the merchant goes where the user said
	if _, err := s.UpdateTx(e.ID, TxIn{Date: e.Date, Amount: e.Amount, Description: e.Description, Category: CategoryRef{Name: "Compras"}, Payment: finance.Credit}); err != nil {
		t.Fatal(err)
	}
	f.txs["card"] = append(f.txs["card"], book("b2", "2026-11-10"))
	if res, err := s.SyncOpenFinance(); err != nil || res.Imported != 1 {
		t.Fatalf("sync: %+v %v", res, err)
	}
	txs, _ := s.st.Transactions(d("2026-11-01"), d("2026-12-31"))
	for _, e := range txs {
		if e.Description == "Livraria Cultura" && e.Category != "Compras" {
			t.Fatalf("after the user's correction: %+v", e)
		}
	}
	// and the first one keeps what the user chose (a sync never rewrites it)
	if got, _ := s.st.Tx(e.ID); got.Category != "Compras" {
		t.Fatalf("edited row: %+v", got)
	}
}

// No click needed: the automatic sync imports a connection as soon as it exists.
func TestOpenFinanceSyncsWithoutReview(t *testing.T) {
	s := newSvc(t)
	f := newFakeOF()
	s.SetOpenFinance(f)
	f.addItem(s, "item-00000001")
	f.accounts["item-00000001"] = []OFAccount{{ID: "card", Type: "CREDIT"}}
	f.txs["card"] = []OFTransaction{ofTx("c1", "2026-11-06", "DEBIT", 59.9, "Livraria")}
	if _, err := s.LinkOpenFinance("item-00000001", time.Time{}); err != nil {
		t.Fatal(err)
	}
	res, err := s.SyncOpenFinance()
	if err != nil || res.Imported != 1 || res.Items[0].Error != "" {
		t.Fatalf("first automatic sync: %+v %v", res, err)
	}
}

// A fatura total of another bank ("Fatura Bradesco") does not hold back the
// purchases of the connected card; one of this card ("Fatura Nubank") does.
func TestOpenFinanceOtherBankTotal(t *testing.T) {
	s := newSvc(t)
	f := newFakeOF()
	s.SetOpenFinance(f)
	f.addItem(s, "item-00000001")
	f.accounts["item-00000001"] = []OFAccount{{ID: "card", Type: "CREDIT"}}
	f.txs["card"] = []OFTransaction{
		ofTx("oct", "2026-10-10", "DEBIT", 25, "Padaria"),  // near the Nubank total
		ofTx("sep", "2026-09-10", "DEBIT", 30, "Farmácia"), // near the Bradesco total only
	}
	if _, err := s.SaveCard(CardIn{Name: "Nubank", ClosingDay: 3, DueDay: 10, Active: true}); err != nil {
		t.Fatal(err)
	}
	for _, x := range []struct{ date, desc string }{{"2026-10-20", "Fatura Bradesco"}, {"2026-11-05", "Fatura Nubank Gabriel"}} {
		// as old data: totals entered without the card
		if _, err := s.st.InsertTx(dbTotal(t, s, x.date, x.desc)); err != nil {
			t.Fatal(err)
		}
	}
	it, err := s.LinkOpenFinance("item-00000001", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.PreviewOpenFinance(it.ID)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]OFRow{}
	for _, r := range p.Rows {
		got[r.ID] = r
	}
	if r := got["pluggy:sep"]; r.Status != OFNew {
		t.Errorf("held back by another bank's total: %+v", r)
	}
	if r := got["pluggy:oct"]; r.Status != OFDuplicate || !strings.Contains(r.Note, "valor total") {
		t.Errorf("this card's total: %+v", r)
	}
}

func dbTotal(t *testing.T, s *Service, date, desc string) db.TxInput {
	t.Helper()
	c, ok, err := s.findCategory(finance.Expense, "Fatura cartão")
	if err != nil || !ok {
		t.Fatalf("category: %v", err)
	}
	return db.TxInput{Kind: finance.Expense, Date: d(date), Amount: 90000, CategoryID: c.ID, Description: desc, Payment: finance.Credit}
}

func testSealer(t *testing.T) *Sealer {
	t.Helper()
	s, err := NewSealer("000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSealer(t *testing.T) {
	s := testSealer(t)
	a, b := s.Seal("sk-1"), s.Seal("sk-1")
	if string(a) == string(b) || strings.Contains(string(a), "sk-1") {
		t.Fatal("sealed values must be random and unreadable")
	}
	if v, err := s.Open(a); err != nil || v != "sk-1" {
		t.Fatalf("open: %q %v", v, err)
	}
	a[len(a)-1] ^= 1
	if _, err := s.Open(a); err == nil {
		t.Fatal("tampered value opened")
	}
	for _, k := range []string{"", "abc", strings.Repeat("0", 62)} {
		if _, err := NewSealer(k); err == nil {
			t.Errorf("key %q accepted", k)
		}
	}
}

// Each wallet uses its own Pluggy account, saved sealed, once an admin
// allowed the module; another wallet never reads it.
func TestOpenFinanceCredentials(t *testing.T) {
	pool := dbtest.Open(t)
	ctx := context.Background()
	l1, _ := pool.CreateLedger(ctx, "A")
	l2, _ := pool.CreateLedger(ctx, "B")
	clock := func() time.Time { return d("2026-11-16") }
	f := newFakeOF()
	var built []string
	factory := func(id, secret string) OpenFinance { built = append(built, id+"|"+secret); return f }
	sealer := testSealer(t)

	s := New(pool.Ledger(l1), time.UTC).withClock(clock)
	// not allowed: nothing works, with a message that says why
	s.SetOpenFinanceAccess(false, factory, sealer)
	mustInvalid(t, errOf(s.SaveOpenFinanceCredentials("client-0001", "sk")), "não está liberado")
	if s.OpenFinanceEnabled() {
		t.Fatal("enabled without permission")
	}
	// allowed, no credentials yet
	s.SetOpenFinanceAccess(true, factory, sealer)
	if s.OpenFinanceEnabled() {
		t.Fatal("enabled without credentials")
	}
	_, err := s.LinkOpenFinance("item-00000001", time.Time{})
	mustInvalid(t, err, "cadastre a sua conta Pluggy")
	mustInvalid(t, errOf(s.SaveOpenFinanceCredentials("x", "sk")), "client id inválido")
	f.badCreds = true
	mustInvalid(t, errOf(s.SaveOpenFinanceCredentials("client-0001", "sk")), "recusou")
	f.badCreds = false
	if _, err := s.SaveOpenFinanceCredentials("client-0001", "sk-secret"); err != nil {
		t.Fatal(err)
	}
	c, ok, _ := pool.Ledger(l1).OpenFinanceCredentials()
	if !ok || strings.Contains(string(c.SecretEnc), "sk-secret") {
		t.Fatal("secret stored in clear")
	}
	acc, _ := s.OpenFinanceAccount()
	if !acc.Configured || acc.ClientHint != "0001" {
		t.Fatalf("account: %+v", acc)
	}
	// a new request builds the client from the stored credentials
	s2 := New(pool.Ledger(l1), time.UTC).withClock(clock)
	s2.SetOpenFinanceAccess(true, factory, sealer)
	if !s2.OpenFinanceEnabled() || built[len(built)-1] != "client-0001|sk-secret" {
		t.Fatalf("client from stored credentials: %v", built)
	}
	// another wallet does not see them
	other := New(pool.Ledger(l2), time.UTC).withClock(clock)
	other.SetOpenFinanceAccess(true, factory, sealer)
	if other.OpenFinanceEnabled() {
		t.Fatal("another wallet uses these credentials")
	}
	if _, ok, _ := pool.Ledger(l2).OpenFinanceCredentials(); ok {
		t.Fatal("another wallet reads these credentials")
	}
	// with a bank connected, the account can't be swapped or removed
	f.addItem(s2, "item-00000001")
	if _, err := s2.LinkOpenFinance("item-00000001", time.Time{}); err != nil {
		t.Fatal(err)
	}
	mustInvalid(t, errOf(s2.SaveOpenFinanceCredentials("client-0002", "sk-2")), "desconecte os bancos")
	mustInvalid(t, s2.DeleteOpenFinanceCredentials(), "desconecte os bancos")
	if _, err := s2.SaveOpenFinanceCredentials("client-0001", "sk-rotated"); err != nil {
		t.Fatalf("same account, new secret: %v", err)
	}
}

func errOf(_ int, err error) error { return err }

// A connection made by another Pluggy account (the server's, before each
// person had their own) is flagged when the wallet saves its own account,
// and can be removed without asking Pluggy (that account can't see it).
func TestOpenFinanceOrphanConnection(t *testing.T) {
	s := newSvc(t)
	f := newFakeOF()
	s.SetOpenFinanceAccess(true, func(string, string) OpenFinance { return f }, testSealer(t))
	if _, _, err := s.st.AddOpenFinanceItem("item-velho-00000001", "MeuPluggy", "UPDATED", time.Time{}); err != nil {
		t.Fatal(err)
	}
	orphans, err := s.SaveOpenFinanceCredentials("client-0001", "sk")
	if err != nil || orphans != 1 {
		t.Fatalf("save: %d %v", orphans, err)
	}
	items, _ := s.OpenFinanceItems()
	if items[0].SyncError != OFOrphanMsg {
		t.Fatalf("flag: %+v", items[0])
	}
	// a sync says the same, not a raw 404
	res, _ := s.SyncOpenFinance()
	if res.Items[0].Error != OFOrphanMsg {
		t.Fatalf("sync error: %q", res.Items[0].Error)
	}
	if err := s.UnlinkOpenFinance(items[0].ID); err != nil || len(f.deleted) != 0 {
		t.Fatalf("unlink orphan: %v %v", err, f.deleted)
	}
}

// A card purchase on the open fatura is PENDING at Pluggy: it comes in right
// away, and once it posts (same id) it is not imported again.
func TestOpenFinanceOpenFaturaPurchases(t *testing.T) {
	s := newSvc(t)
	f := newFakeOF()
	s.SetOpenFinance(f)
	f.addItem(s, "item-00000001")
	f.accounts["item-00000001"] = []OFAccount{{ID: "card", Type: "CREDIT"}, {ID: "bank", Type: "BANK"}}
	open := ofTx("p1", "2026-11-15", "DEBIT", 42, "Padaria hoje")
	open.Status = "PENDING"
	blocked := ofTx("b1", "2026-11-15", "DEBIT", -99, "Bloqueio")
	blocked.Status = "PENDING"
	f.txs["card"] = []OFTransaction{open}
	f.txs["bank"] = []OFTransaction{blocked}
	it, err := s.LinkOpenFinance("item-00000001", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetOpenFinanceBank(it.ID, true); err != nil {
		t.Fatal(err)
	}
	if res, err := s.SyncOpenFinance(); err != nil || res.Imported != 1 {
		t.Fatalf("open fatura purchase: %+v %v", res, err)
	}
	f.txs["card"][0].Status = "POSTED"
	if res, _ := s.SyncOpenFinance(); res.Imported != 0 {
		t.Fatalf("posted again: %+v", res)
	}
	txs, _ := s.st.Transactions(d("2026-11-01"), d("2026-12-31"))
	if len(txs) != 1 || txs[0].Description != "Padaria hoje" {
		t.Fatalf("only the card purchase, once: %+v", txs)
	}
}

// Joint management: transfers with the people of the house don't count, and
// a fixed bill or income already entered that month is not repeated.
func TestOpenFinanceHouseholdAndFixedBills(t *testing.T) {
	s := newSvc(t) // today 2026-11-16
	f := newFakeOF()
	s.SetOpenFinance(f)
	s.SetMembers(func() ([]string, error) { return []string{"Gabriel Aguiar"}, nil })
	f.addItem(s, "item-00000001")
	f.accounts["item-00000001"] = []OFAccount{{ID: "bank", Type: "BANK"}}
	carolIn := ofTx("c-in", "2026-11-05", "CREDIT", 3000, "Transferência Recebida|Carolina Bassi")
	carolOut := ofTx("c-out", "2026-11-06", "DEBIT", -200, "Transferência enviada pelo Pix|CAROLINA BASSI")
	member := ofTx("m", "2026-11-06", "DEBIT", -50, "Transferência enviada|Gabriel Aguiar")
	friend := ofTx("fr", "2026-11-07", "CREDIT", 40, "Transferência Recebida|Pedro Antonio")
	copel := ofTx("luz", "2026-11-10", "DEBIT", -80.15, "Pagamento efetuado|COPEL-DIS")
	gas := ofTx("gas", "2026-11-12", "DEBIT", -234.83, "Pagamento efetuado|SUPERGASBRAS ENERGIA LTDA")
	salary := ofTx("sal", "2026-11-05", "CREDIT", 8892.38, "Transferência Recebida|Tractian Tecnologia Ltda")
	f.txs["bank"] = []OFTransaction{carolIn, carolOut, member, friend, copel, gas, salary}

	recIn := func(kind finance.Kind, desc, cat string, cents int64, day int) RecIn {
		return RecIn{Kind: kind, Description: desc, Category: CategoryRef{Name: cat, Create: true}, Amount: cents, Day: day, Interval: 1,
			Start: finance.MonthOf(d("2026-01-01")), EndMode: "never", Active: true}
	}
	luz, err := s.SaveRecurrence(recIn(finance.Expense, "Energia Elétrica (Luz)", "Luz", 10000, 10))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveRecurrence(recIn(finance.Expense, "Gás", "Gás", 25000, 14)); err != nil {
		t.Fatal(err)
	}
	sal, err := s.SaveRecurrence(recIn(finance.Income, "TRACTIAN · Salário", "TRACTIAN", 884238, 5))
	if err != nil {
		t.Fatal(err)
	}
	// November's luz and salary already entered (estimates); gás still projected
	if _, err := s.ConfirmOccurrence(luz, finance.MonthOf(d("2026-11-01")), 10000, d("2026-11-10"), SourceManual); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ConfirmOccurrence(sal, finance.MonthOf(d("2026-11-01")), 0, time.Time{}, SourceManual); err != nil {
		t.Fatal(err)
	}
	// Copel is Luz for this wallet (taught once)
	if _, err := s.RememberCategory("COPEL-DIS", CategoryRef{Name: "Luz"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetOpenFinanceHousehold([]string{"Carolina Bassi"}); err != nil {
		t.Fatal(err)
	}
	mustInvalid(t, s.SetOpenFinanceHousehold([]string{"Carol"}), "nome completo")

	it, err := s.LinkOpenFinance("item-00000001", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetOpenFinanceBank(it.ID, true); err != nil {
		t.Fatal(err)
	}
	p, err := s.PreviewOpenFinance(it.ID)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]OFRow{}
	for _, r := range p.Rows {
		got[r.ID] = r
	}
	for _, id := range []string{"pluggy:c-in", "pluggy:c-out"} {
		if r := got[id]; r.Status != OFSkipped || !strings.Contains(r.Note, "pessoa da casa") {
			t.Errorf("%s: %+v", id, r)
		}
	}
	if r := got["pluggy:m"]; r.Status != OFSkipped {
		t.Errorf("wallet member: %+v", r)
	}
	if r := got["pluggy:fr"]; r.Status != OFNew {
		t.Errorf("a friend's Pix still counts: %+v", r)
	}
	if r := got["pluggy:luz"]; r.Status != OFDuplicate || !strings.Contains(r.Note, "Luz de") {
		t.Errorf("luz already entered this month: %+v", r)
	}
	if r := got["pluggy:sal"]; r.Status != OFDuplicate || r.Category != "TRACTIAN" {
		t.Errorf("salary already entered this month: %+v", r)
	}
	if r := got["pluggy:gas"]; r.Status != OFRecurrence {
		t.Errorf("gás confirms the month's occurrence whatever the value: %+v", r)
	}
}

// The bank's purchase date and the fatura's can be days apart: the same
// merchant and value up to 7 days away is the same purchase; among several
// equal ones (daily parking), each bank row takes the closest.
func TestOpenFinanceCardDatesApart(t *testing.T) {
	s := newSvc(t)
	f := newFakeOF()
	s.SetOpenFinance(f)
	f.addItem(s, "item-00000001")
	f.accounts["item-00000001"] = []OFAccount{{ID: "card", Type: "CREDIT"}}
	f.txs["card"] = []OFTransaction{
		ofTx("clean", "2026-11-03", "DEBIT", 160, "Parafuzo* Limpeza#E17d"), // fatura says 07/11
		ofTx("p23", "2026-11-23", "DEBIT", 28, "Bueno Park Estacioname"),
		ofTx("p25", "2026-11-25", "DEBIT", 28, "Bueno Park Estacioname"),
		ofTx("other", "2026-11-03", "DEBIT", 160, "Outra Loja"), // same value, another merchant, 4 days: new
	}
	add := func(date, desc string, cents int64) {
		if _, err := s.AddTx(TxIn{Kind: finance.Expense, Date: d(date), Amount: cents, Category: CategoryRef{Name: "Outros"}, Description: desc, Payment: finance.Credit}); err != nil {
			t.Fatal(err)
		}
	}
	add("2026-11-07", "Parafuzo* Limpeza#E17d", 16000)
	add("2026-11-23", "Bueno Park Estacioname", 2800)
	add("2026-11-24", "Bueno Park Estacioname", 2800)
	it, err := s.LinkOpenFinance("item-00000001", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	p, _ := s.PreviewOpenFinance(it.ID)
	got := map[string]string{}
	for _, r := range p.Rows {
		got[r.ID] = r.Status
	}
	want := map[string]string{"pluggy:clean": OFDuplicate, "pluggy:p23": OFDuplicate, "pluggy:p25": OFDuplicate, "pluggy:other": OFNew}
	for id, st := range want {
		if got[id] != st {
			t.Errorf("%s: %s, want %s", id, got[id], st)
		}
	}
}

// An app transaction already taken as the twin of a bank transaction stays
// taken in the next syncs: the 01/12 parking (6 days after the 24/11 one, the
// same merchant) is a new purchase, not the 24/11 one again.
func TestOpenFinanceTwinAcrossSyncs(t *testing.T) {
	s := newSvc(t)
	f := newFakeOF()
	s.SetOpenFinance(f)
	f.addItem(s, "item-00000001")
	f.accounts["item-00000001"] = []OFAccount{{ID: "card", Type: "CREDIT"}}
	f.txs["card"] = []OFTransaction{
		ofTx("p23", "2026-11-23", "DEBIT", 28, "Bueno Park Estacioname"),
		ofTx("p25", "2026-11-25", "DEBIT", 28, "Bueno Park Estacioname"),
	}
	for _, date := range []string{"2026-11-23", "2026-11-24"} {
		if _, err := s.AddTx(TxIn{Kind: finance.Expense, Date: d(date), Amount: 2800, Category: CategoryRef{Name: "Transporte"}, Description: "Bueno Park Estacioname", Payment: finance.Credit}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.LinkOpenFinance("item-00000001", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if res, err := s.SyncOpenFinance(); err != nil || res.Imported != 0 || res.Items[0].Duplicates != 2 {
		t.Fatalf("first sync: %+v %v", res, err)
	}
	f.txs["card"] = append(f.txs["card"], ofTx("p01", "2026-12-01", "DEBIT", 28, "Bueno Park Estacioname"))
	if res, err := s.SyncOpenFinance(); err != nil || res.Imported != 1 || res.Items[0].Duplicates != 0 {
		t.Fatalf("second sync: %+v %v", res, err)
	}
}

// The exact moment decides: the same R$ 30 pizza at the same counter twice,
// 25 minutes apart, is two purchases; the same moment under a new bank id is
// the purchase already imported. A purchase typed by hand (only the day) is
// the twin of one of them.
func TestOpenFinanceExactMoment(t *testing.T) {
	s := newSvc(t)
	f := newFakeOF()
	s.SetOpenFinance(f)
	f.addItem(s, "item-00000001")
	f.accounts["item-00000001"] = []OFAccount{{ID: "card", Type: "CREDIT"}}
	at := func(id, ts string) OFTransaction {
		tx := ofTx(id, "2026-11-20", "DEBIT", 30, "Pizzaria Bella")
		tx.Date = ts
		return tx
	}
	f.txs["card"] = []OFTransaction{at("a", "2026-11-20T23:10:00.000Z"), at("b", "2026-11-20T23:35:00.000Z")}
	if _, err := s.LinkOpenFinance("item-00000001", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if res, err := s.SyncOpenFinance(); err != nil || res.Imported != 2 {
		t.Fatalf("two pizzas 25 min apart: %+v %v", res, err)
	}
	// the bank sends the 23:10 one again under a new id, plus a third pizza
	f.txs["card"] = append(f.txs["card"], at("a2", "2026-11-20T23:10:00.000Z"), at("c", "2026-11-20T23:55:00.000Z"))
	if res, err := s.SyncOpenFinance(); err != nil || res.Imported != 1 || res.Items[0].Duplicates != 1 {
		t.Fatalf("same moment, new id: %+v %v", res, err)
	}
	txs, err := s.st.AllTransactions()
	if err != nil {
		t.Fatal(err)
	}
	var moments []string
	for _, e := range txs {
		moments = append(moments, e.OccurredAt.UTC().Format("15:04"))
	}
	if strings.Join(moments, ",") != "23:10,23:35,23:55" {
		t.Fatalf("saved: %v", moments)
	}

	// a pizza typed by hand on the 21st (no time) is the twin of one bank
	// pizza; the other is new
	if _, err := s.AddTx(TxIn{Kind: finance.Expense, Date: d("2026-11-21"), Amount: 3000, Category: CategoryRef{Name: "Alimentação"}, Description: "Pizzaria Bella", Payment: finance.Credit}); err != nil {
		t.Fatal(err)
	}
	day := func(id, ts string) OFTransaction { tx := at(id, ts); tx.Date = ts; return tx }
	f.txs["card"] = append(f.txs["card"], day("d", "2026-11-21T22:00:00.000Z"), day("e", "2026-11-21T22:20:00.000Z"))
	if res, err := s.SyncOpenFinance(); err != nil || res.Imported != 1 || res.Items[0].Duplicates != 1 {
		t.Fatalf("hand-typed twin: %+v %v", res, err)
	}
}

// Pluggy sends a calendar date as midnight UTC: it is that day, not 21h of
// the day before in São Paulo (a purchase on the closing day would move to
// the previous fatura). A real time still counts in local time.
func TestOFDateMidnightUTC(t *testing.T) {
	sp, err := time.LoadLocation("America/Sao_Paulo")
	if err != nil {
		t.Skip(err)
	}
	for in, want := range map[string]string{
		"2026-12-02T00:00:00.000Z": "2026-12-02",
		"2026-12-02T14:30:00.000Z": "2026-12-02",
		"2026-12-02T01:30:00Z":     "2026-12-01",
		"2026-12-02":               "2026-12-02",
	} {
		if got := ofDate(in, sp).Format("2006-01-02"); got != want {
			t.Errorf("%s: %s, want %s", in, got, want)
		}
	}
	for in, want := range map[string]bool{"2026-12-02T00:00:00.000Z": false, "2026-12-02": false, "2026-12-02T14:30:00.000Z": true} {
		if got := !ofMoment(in).IsZero(); got != want {
			t.Errorf("ofMoment %s: %v, want %v", in, got, want)
		}
	}
}

// Food is split like Pluggy's (Mercado, Comer fora, Delivery); a wallet
// without those categories keeps using Alimentação.
func TestPluggyFoodCategories(t *testing.T) {
	s := newSvc(t)
	if c, ok := s.pluggyCategory(finance.Expense, "Eating out"); !ok || c.Name != "Alimentação" {
		t.Fatalf("fallback: %+v %v", c, ok)
	}
	for _, n := range []string{"Mercado", "Comer fora", "Delivery"} {
		if _, err := s.AddCategory(n, finance.Expense); err != nil {
			t.Fatal(err)
		}
	}
	for pluggy, want := range map[string]string{"Groceries": "Mercado", "Eating out": "Comer fora", "Food delivery": "Delivery", "Bakery": "Mercado"} {
		if c, ok := s.pluggyCategory(finance.Expense, pluggy); !ok || c.Name != want {
			t.Errorf("%s → %+v", pluggy, c)
		}
	}
}
