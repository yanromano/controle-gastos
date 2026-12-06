package app

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"controle-gastos/internal/db"
	"controle-gastos/internal/db/dbtest"
	"controle-gastos/internal/finance"
)

// coldStartBank is a bank as a new wallet meets it: a card that tells its
// closing and due dates, an account with a balance, and six months of history.
func coldStartBank(s *Service) *fakeOF {
	f := newFakeOF()
	s.SetOpenFinance(f)
	f.addItem(s, "item-00000001")
	f.accounts["item-00000001"] = []OFAccount{
		{ID: "acc-bank", Type: "BANK", Currency: "BRL", Name: "Nu Pagamentos S.A. - Instituição de Pagamento 123-4", Balance: 10000},
		{ID: "acc-card", Type: "CREDIT", Currency: "BRL", Name: "Nubank Platinum",
			CreditData: &OFCreditData{BalanceCloseDate: "2026-11-03T00:00:00.000Z", BalanceDueDate: "2026-11-10T00:00:00.000Z", CreditLimit: 8000}},
	}
	var card, bank []OFTransaction
	for i, m := range []string{"06", "07", "08", "09", "10", "11"} {
		// a subscription billed in dollars: the value moves a little
		card = append(card, ofTx("sub"+m, "2026-"+m+"-04", "DEBIT", 1050+float64(i)*5, "Streamflix* Assinatura"))
		// the supermarket, several times a month: not a bill
		for w, day := range []string{"02", "09", "16"} {
			if m == "11" && day == "16" {
				continue
			}
			card = append(card, ofTx(fmt.Sprint("mkt", m, w), "2026-"+m+"-"+day, "DEBIT", 80+float64(w), "Supermercado Central"))
		}
		// rent paid by Pix to a person the bank reads as the electricity bill
		rent := ofTx("rent"+m, "2026-"+m+"-08", "DEBIT", -1300, "Transferência enviada pelo Pix|Mariana Souza da Luz")
		rent.Category = "Electricity"
		rent.PaymentData = &OFPaymentData{PaymentMethod: "PIX"}
		bank = append(bank, rent)
		bank = append(bank, ofTx("pay"+m, "2026-"+m+"-05", "CREDIT", 5000, "Transferência Recebida|ACME TECNOLOGIA LTDA"))
	}
	parcel := ofTx("parc", "2026-11-11", "DEBIT", 70, "Otica Modelo 2/10")
	parcel.CreditCardMetadata = &OFCardMetadata{InstallmentNumber: 2, TotalInstallments: 10, PurchaseDate: "2026-10-11T10:00:00.000Z"}
	card = append(card, parcel,
		ofTx("late", "2026-10-12", "DEBIT", 2500, "Saldo em atraso"),
		ofTx("fine", "2026-10-12", "DEBIT", 50, "Multa de atraso"),
		// a Pix paid with the card: the charge here, two lines on the account
		ofTx("cpix", "2026-09-25", "DEBIT", 1560, "Pagamento de pix"))
	bank = append(bank,
		ofTx("top", "2026-09-25", "CREDIT", 1500, "Valor adicionado na conta por cartão de crédito"),
		ofTx("opix", "2026-09-25", "DEBIT", -1500, "Transferência enviada|Carlos Teixeira Lima"))
	f.txs["acc-card"], f.txs["acc-bank"] = card, bank
	return f
}

func TestOpenFinanceColdStart(t *testing.T) {
	s := newSvc(t)
	coldStartBank(s)
	it, err := s.LinkOpenFinance("item-00000001", d("2026-06-01"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetOpenFinanceBank(it.ID, true); err != nil {
		t.Fatal(err)
	}
	res, err := s.SyncOpenFinance()
	if err != nil {
		t.Fatal(err)
	}
	sync := res.Items[0]

	// the bank's card, with its days and limit, takes the purchases
	cards, _ := s.Cards()
	if len(cards) != 1 || cards[0].Name != "Nubank Platinum" || cards[0].ClosingDay != 3 || cards[0].DueDay != 10 || cards[0].Limit != 800000 || sync.CardCreated != "Nubank Platinum" {
		t.Fatalf("card: %+v (%q)", cards, sync.CardCreated)
	}
	// the cash follows the bank's balance
	accs, _ := s.st.CashAccounts()
	snap, _ := s.st.LatestSnapshot()
	if len(accs) != 1 || accs[0].Name != "Nu Pagamentos S.A." || accs[0].Balance != 1_000_000 || !snap.Set || snap.Amount != 1_000_000 || !res.CashUpdated {
		t.Fatalf("cash: %+v snapshot %+v updated %v", accs, snap, res.CashUpdated)
	}

	txs, _ := s.st.Transactions(d("2026-06-01"), d("2027-12-31"))
	by := map[string]finance.Entry{}
	for _, e := range txs {
		by[e.Description] = e
		if e.Payment == finance.Credit && (e.CardID != cards[0].ID || e.Statement == 0) {
			t.Fatalf("a card purchase off the card: %+v", e)
		}
	}
	// the parcel is written once; the carried bill is not a purchase, its fine is
	if _, ok := by["Otica Modelo 2/10"]; !ok {
		t.Fatalf("parcel description: %v", keys(by))
	}
	if _, ok := by["Saldo em atraso"]; ok {
		t.Fatal("the carried balance came in as a purchase")
	}
	if _, ok := by["Multa de atraso"]; !ok {
		t.Fatal("the fine is a real cost")
	}
	// a Pix on credit counts once, on the card, under the receiver's name
	if e, ok := by["Pix no crédito|Carlos Teixeira Lima"]; !ok || e.Amount != 156000 || e.Payment != finance.Credit {
		t.Fatalf("pix on credit: %+v in %v", e, keys(by))
	}
	for _, e := range txs {
		if strings.Contains(e.Description, "Valor adicionado") || e.Description == "Transferência enviada|Carlos Teixeira Lima" {
			t.Fatalf("an account leg of the Pix on credit came in: %+v", e)
		}
	}
	// a transfer to a person is not the electricity bill
	if e := by["Transferência enviada pelo Pix|Mariana Souza da Luz"]; e.Category == "Luz" || e.ID == 0 {
		t.Fatalf("rent category: %+v", e)
	}

	// what repeats every month is suggested; the supermarket is not
	sugs, err := s.Suggestions()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]Suggestion{}
	for _, sg := range sugs {
		got[sg.Rec.Description] = sg
	}
	if res.Suggested != 3 || len(got) != 3 {
		t.Fatalf("suggested %d: %v", res.Suggested, keys(got))
	}
	sub, rent, pay := got["Streamflix* Assinatura"], got["Mariana Souza da Luz"], got["ACME TECNOLOGIA LTDA"]
	if sub.Rec.Kind != finance.Expense || sub.Rec.Amount != 107500 || sub.Rec.Day != 4 || sub.Rec.Start.String() != "2026-12" || sub.Rec.CardID != cards[0].ID || !sub.Detected || sub.Rec.Active {
		t.Fatalf("subscription: %+v", sub.Rec)
	}
	if rent.Rec.Kind != finance.Expense || rent.Rec.Amount != 130000 || rent.Rec.Payment != finance.Pix || rent.Rec.Day != 8 {
		t.Fatalf("rent: %+v", rent.Rec)
	}
	if pay.Rec.Kind != finance.Income || pay.Rec.Amount != 500000 || pay.Rec.Day != 5 {
		t.Fatalf("income: %+v", pay.Rec)
	}

	// accepted and dismissed ones are not proposed again
	if _, err := s.AcceptRecurrence(sub.Rec.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DismissRecurrence(rent.Rec.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := s.SuggestRecurrences(); err != nil || n != 0 {
		t.Fatalf("again: %d %v", n, err)
	}
	// and a second sync changes nothing
	res, err = s.SyncOpenFinance()
	if err != nil || res.Imported != 0 || res.Suggested != 0 || res.Items[0].CardCreated != "" || len(res.Items[0].CashLinked) != 0 {
		t.Fatalf("second sync: %+v %v", res, err)
	}
}

func keys[V any](m map[string]V) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

// A setup made by hand is never touched: the card, the cash and the bank's
// own days are the person's.
func TestOpenFinanceColdStartKeepsSetup(t *testing.T) {
	s := newSvc(t)
	coldStartBank(s)
	if _, err := s.SaveCard(CardIn{Name: "Meu cartão", ClosingDay: 20, DueDay: 27, Active: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetCash(d("2026-11-15"), 123456, "à mão"); err != nil {
		t.Fatal(err)
	}
	it, err := s.LinkOpenFinance("item-00000001", d("2026-06-01"))
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.ImportOpenFinance(it.ID, nil)
	if err != nil || res.CardCreated != "" || len(res.CashLinked) != 0 {
		t.Fatalf("import: %+v %v", res, err)
	}
	cards, _ := s.Cards()
	accs, _ := s.st.CashAccounts()
	snap, _ := s.st.LatestSnapshot()
	if len(cards) != 1 || cards[0].Name != "Meu cartão" || len(accs) != 0 || snap.Amount != 123456 {
		t.Fatalf("setup changed: %+v %+v %+v", cards, accs, snap)
	}
}

// The wallet's first card takes the purchases imported before it existed.
func TestFirstCardTakesImportedPurchases(t *testing.T) {
	s := newSvc(t)
	f := newFakeOF()
	s.SetOpenFinance(f)
	f.addItem(s, "item-00000001")
	f.accounts["item-00000001"] = []OFAccount{{ID: "acc-card", Type: "CREDIT", Currency: "BRL"}} // no dates: no card
	f.txs["acc-card"] = []OFTransaction{ofTx("c1", "2026-11-06", "DEBIT", 59.9, "Livraria"), ofTx("c2", "2026-11-02", "DEBIT", 20, "Padaria")}
	it, err := s.LinkOpenFinance("item-00000001", d("2026-11-01"))
	if err != nil {
		t.Fatal(err)
	}
	if res, err := s.ImportOpenFinance(it.ID, nil); err != nil || res.Imported != 2 || res.CardCreated != "" {
		t.Fatalf("import: %+v %v", res, err)
	}
	// by hand, on credit, before any card: stays as it was entered
	hand, err := s.AddTx(TxIn{Kind: finance.Expense, Date: d("2026-11-05"), Amount: 3000, Category: CategoryRef{Name: "Outros", Create: true}, Description: "à mão", Payment: finance.Credit})
	if err != nil {
		t.Fatal(err)
	}
	card, err := s.SaveCard(CardIn{Name: "Nubank", ClosingDay: 3, DueDay: 10, Active: true})
	if err != nil {
		t.Fatal(err)
	}
	txs, _ := s.st.Transactions(d("2026-11-01"), d("2026-12-31"))
	for _, e := range txs {
		switch e.Description {
		case "Livraria": // bought after the closing day: December's fatura
			if e.CardID != card || e.Statement.String() != "2026-12" || !e.CashDate.Equal(d("2026-12-10")) {
				t.Fatalf("Livraria: %+v", e)
			}
		case "Padaria":
			if e.CardID != card || e.Statement.String() != "2026-11" || !e.CashDate.Equal(d("2026-11-10")) {
				t.Fatalf("Padaria: %+v", e)
			}
		default:
			if e.ID != hand || e.CardID != 0 {
				t.Fatalf("by hand: %+v", e)
			}
		}
	}
	// a second card takes nothing
	if _, err := s.SaveCard(CardIn{Name: "Outro", ClosingDay: 1, DueDay: 8, Active: true}); err != nil {
		t.Fatal(err)
	}
}

func TestReimportOpenFinance(t *testing.T) {
	s := newSvc(t)
	f := newFakeOF()
	s.SetOpenFinance(f)
	if _, _, err := s.ReimportOpenFinance(); err == nil {
		t.Fatal("no bank connected")
	}
	f.addItem(s, "item-00000001")
	f.accounts["item-00000001"] = []OFAccount{{ID: "acc-card", Type: "CREDIT", Currency: "BRL"}}
	parcel := ofTx("c2", "2026-11-08", "DEBIT", 100, "Loja X 2/5")
	parcel.CreditCardMetadata = &OFCardMetadata{InstallmentNumber: 2, TotalInstallments: 5, PurchaseDate: "2026-10-08T10:00:00.000Z"}
	f.txs["acc-card"] = []OFTransaction{ofTx("c1", "2026-11-06", "DEBIT", 59.9, "Livraria"), parcel}
	it, err := s.LinkOpenFinance("item-00000001", d("2026-11-01"))
	if err != nil {
		t.Fatal(err)
	}
	if res, err := s.ImportOpenFinance(it.ID, nil); err != nil || res.Imported != 2 {
		t.Fatalf("import: %+v %v", res, err)
	}
	hand, err := s.AddTx(TxIn{Kind: finance.Expense, Date: d("2026-11-05"), Amount: 3000, Category: CategoryRef{Name: "Outros", Create: true}, Description: "à mão", Payment: finance.Pix})
	if err != nil {
		t.Fatal(err)
	}
	// the person deleted an import (it would never come back) and taught a category
	txs, _ := s.st.Transactions(d("2026-11-01"), d("2026-12-31"))
	for _, e := range txs {
		if e.Description == "Livraria" {
			if _, err := s.DeleteTx(e.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	// the bank is down: nothing is deleted
	saved := f.items["item-00000001"]
	delete(f.items, "item-00000001")
	if _, _, err := s.ReimportOpenFinance(); err == nil {
		t.Fatal("bank down")
	}
	if txs, _ = s.st.Transactions(d("2026-11-01"), d("2026-12-31")); len(txs) != 2 {
		t.Fatalf("deleted with the bank down: %+v", txs)
	}
	f.items["item-00000001"] = saved

	deleted, res, err := s.ReimportOpenFinance()
	if err != nil || deleted != 1 || res.Imported != 2 {
		t.Fatalf("reimport: deleted %d %+v %v", deleted, res, err)
	}
	txs, _ = s.st.Transactions(d("2026-11-01"), d("2026-12-31"))
	if len(txs) != 3 {
		t.Fatalf("after: %+v", txs)
	}
	for _, e := range txs {
		if e.Description == "à mão" && e.ID != hand {
			t.Fatalf("the hand entry was replaced: %+v", e)
		}
	}
}

func TestOFReadingHelpers(t *testing.T) {
	for desc, want := range map[string]bool{"Loja X 3/10": true, "FARMACIA DE3/10": true, "Loja X 03/10": true, "Loja X": false, "Loja 13/10": false, "Loja X 3/12": false} {
		if got := ofHasParcel(desc, 3, 10); got != want {
			t.Errorf("ofHasParcel(%q) = %v", desc, got)
		}
	}
	person := func(desc, doc string, out bool) bool {
		tx := OFTransaction{}
		if doc != "" {
			p := &OFParty{}
			p.DocumentNumber = &struct {
				Type  string `json:"type"`
				Value string `json:"value"`
			}{"", doc}
			tx.PaymentData = &OFPaymentData{Receiver: p, Payer: p}
		}
		return ofIsPerson(tx, desc, out)
	}
	if !person("Transferência enviada pelo Pix|Mariana Souza da Luz", "", true) ||
		!person("Pix|ACME LTDA", "123.456.789-09", true) ||
		person("Transferência enviada pelo Pix|COPEL DISTRIBUICAO S.A.", "", true) ||
		person("Pix|Fulano de Tal", "12.345.678/0001-90", true) ||
		person("Compra no débito", "", true) {
		t.Fatal("ofIsPerson")
	}
	if recKey("Transferência enviada pelo Pix") != "" || recKey("Pagamento de pix") != "" ||
		recKey("Transferência enviada pelo Pix|COPEL DISTRIBUICAO S.A.") != "copel distribuicao s a" ||
		recKey("Otica Modelo 2/10") != recKey("Otica Modelo 3/10") {
		t.Fatalf("recKey: %q %q", recKey("Transferência enviada pelo Pix|COPEL DISTRIBUICAO S.A."), recKey("Otica Modelo 2/10"))
	}
}

// Starting over is one wallet's business: another wallet's imports, in the
// same database, are out of its reach.
func TestReimportOpenFinanceStaysInItsWallet(t *testing.T) {
	pool := dbtest.Open(t)
	clock := func() time.Time { return d("2026-11-16") }
	var svcs []*Service
	for _, name := range []string{"A", "B"} {
		id, err := pool.CreateLedger(context.Background(), name)
		if err != nil {
			t.Fatal(err)
		}
		s := New(pool.Ledger(id), time.UTC).withClock(clock)
		f := newFakeOF()
		s.SetOpenFinance(f)
		item := "item-0000000" + name
		f.addItem(s, item)
		f.accounts[item] = []OFAccount{{ID: "card-" + name, Type: "CREDIT", Currency: "BRL"}}
		f.txs["card-"+name] = []OFTransaction{ofTx("tx-"+name, "2026-11-06", "DEBIT", 59.9, "Livraria "+name)}
		it, err := s.LinkOpenFinance(item, d("2026-11-01"))
		if err != nil {
			t.Fatal(err)
		}
		if res, err := s.ImportOpenFinance(it.ID, nil); err != nil || res.Imported != 1 {
			t.Fatalf("import %s: %+v %v", name, res, err)
		}
		svcs = append(svcs, s)
	}
	a, b := svcs[0], svcs[1]
	before, _ := b.st.Transactions(d("2026-11-01"), d("2026-12-31"))
	seenBefore, _ := b.st.OpenFinanceSeen([]string{"pluggy:tx-B"})
	if deleted, res, err := a.ReimportOpenFinance(); err != nil || deleted != 1 || res.Imported != 1 {
		t.Fatalf("reimport A: %d %+v %v", deleted, res, err)
	}
	after, _ := b.st.Transactions(d("2026-11-01"), d("2026-12-31"))
	seenAfter, _ := b.st.OpenFinanceSeen([]string{"pluggy:tx-B"})
	itemsB, _ := b.st.OpenFinanceItems()
	if len(before) != 1 || len(after) != 1 || before[0].ID != after[0].ID || !seenBefore["pluggy:tx-B"] || !seenAfter["pluggy:tx-B"] || len(itemsB) != 1 || itemsB[0].SyncedAt.IsZero() {
		t.Fatalf("wallet B was touched: %+v -> %+v, seen %v -> %v, items %+v", before, after, seenBefore, seenAfter, itemsB)
	}
}

// What the rules keep out of a month is listed with the reason, so a month
// that spent more than it earned can be explained.
func TestOpenFinanceLeftOut(t *testing.T) {
	s := newSvc(t)
	f := newFakeOF()
	s.SetOpenFinance(f)
	f.addItem(s, "item-00000001")
	f.accounts["item-00000001"] = []OFAccount{{ID: "acc-bank", Type: "BANK", Currency: "BRL", Name: "Conta"}, {ID: "acc-card", Type: "CREDIT", Currency: "BRL"}}
	resgate := ofTx("r1", "2026-10-05", "CREDIT", 3000, "Resgate RDB")
	resgate.Category = "Investments"
	f.txs["acc-bank"] = []OFTransaction{
		resgate,
		ofTx("in1", "2026-10-08", "CREDIT", 750, "Transferência Recebida|Cliente Exemplo"),
		ofTx("bill", "2026-10-10", "DEBIT", -2500, "Pagamento de fatura"),
		ofTx("top", "2026-09-30", "CREDIT", 500, "Valor adicionado na conta por cartão de crédito"),
		ofTx("out", "2026-10-01", "DEBIT", -500, "Transferência enviada|Fulano de Tal"),
	}
	f.txs["acc-card"] = []OFTransaction{ofTx("c1", "2026-10-12", "DEBIT", 59.9, "Livraria"), ofTx("cpix", "2026-09-30", "DEBIT", 520, "Pagamento de pix")}
	it, err := s.LinkOpenFinance("item-00000001", d("2026-09-01"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetOpenFinanceBank(it.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SyncOpenFinance(); err != nil {
		t.Fatal(err)
	}
	p, err := s.OpenFinanceLeftOut(it.ID, finance.MonthOf(d("2026-10-01")))
	if err != nil {
		t.Fatal(err)
	}
	// October: the redemption, the bill, and the Pix leaving the account
	// (paid by the card the day before, in September)
	got := map[string]string{}
	for _, r := range p.Rows {
		got[r.Description] = r.Note
	}
	if p.Skipped != 3 || p.IncomeTotal != 300000 || p.NewTotal != 300000 || got["Resgate RDB"] == "" || got["Pagamento de fatura"] == "" ||
		!strings.Contains(got["Transferência enviada|Fulano de Tal"], "Pix no crédito") {
		t.Fatalf("october: %+v %v", p, got)
	}
	// the whole history adds the September top-up
	if p, err = s.OpenFinanceLeftOut(it.ID, 0); err != nil || p.Skipped != 4 || p.IncomeTotal != 350000 {
		t.Fatalf("all: %+v %v", p, err)
	}
}

// A second bank shared through the same connection (MeuPluggy) brings its
// whole history, its balance joins the cash, and the salary is a salary; the
// money moved between the person's two banks counts on neither side.
func TestOpenFinanceSecondBank(t *testing.T) {
	s := newSvc(t)
	f := newFakeOF()
	s.SetOpenFinance(f)
	f.addItem(s, "item-00000001")
	owner := "MARIA EXEMPLO SOUZA"
	nu := OFAccount{ID: "acc-nu", Type: "BANK", Currency: "BRL", Name: "Nu Pagamentos S.A. - Instituição de Pagamento", Balance: 1000, Owner: owner}
	f.accounts["item-00000001"] = []OFAccount{nu}
	f.txs["acc-nu"] = []OFTransaction{
		ofTx("nu1", "2026-09-08", "CREDIT", 5000, "Transferência Recebida|MARIA EXEMPLO SOUZA"),
		ofTx("nu2", "2026-11-08", "CREDIT", 5000, "Transferência Recebida|MARIA EXEMPLO SOUZA"),
	}
	it, err := s.LinkOpenFinance("item-00000001", d("2026-06-01"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetOpenFinanceBank(it.ID, true); err != nil {
		t.Fatal(err)
	}
	// money from the holder's own account elsewhere: it moves the cash, but
	// is neither income nor spending
	res, err := s.SyncOpenFinance()
	if err != nil || res.Imported != 2 || len(res.Items[0].CashLinked) != 1 {
		t.Fatalf("first sync: %+v %v", res, err)
	}
	if es, _ := s.st.Transactions(d("2026-06-01"), d("2026-12-31")); len(es) != 2 || !es[0].Transfer() || !es[1].Transfer() || es[0].Kind != finance.Income {
		t.Fatalf("own transfers in as moves: %+v", es)
	}

	// the salary bank shows up later, with months of history
	// two accounts under one name (savings and checking), the bank's own
	// texts: the salary moved from the salary account, and the Pix to the
	// other bank naming the holder by first and last name only
	poup := OFAccount{ID: "acc-poup", Type: "BANK", Subtype: "SAVINGS_ACCOUNT", Currency: "BRL", Name: "Banco Bradesco 0001234-5", Balance: 0, Owner: owner}
	brad := OFAccount{ID: "acc-brad", Type: "BANK", Subtype: "CHECKING_ACCOUNT", Currency: "BRL", Name: "Banco Bradesco 0001234-5", Balance: 2500, Owner: owner}
	f.accounts["item-00000001"] = []OFAccount{nu, poup, brad}
	for i, m := range []string{"07", "08", "09", "10", "11"} {
		f.txs["acc-brad"] = append(f.txs["acc-brad"],
			ofTx("sal"+m, "2026-"+m+"-05", "CREDIT", 6000, fmt.Sprintf("TRANSF SALDO C/SAL P/CC - BCO 237 AGE 00348 CTA 0017941-8 - DOCTO: %d00348", i+4)),
			ofTx("out"+m, "2026-"+m+"-08", "DEBIT", -5000, "PIX ENVIADO - DES Maria Souza "+m+"/"+m+" - DOCTO: 13551"+m),
			ofTx("yld"+m, "2026-"+m+"-10", "CREDIT", 0.01, "RENTAB.INVEST FACILCRED* - DOCTO: 50439"+m))
	}
	// a 13th salary in one month does not make the salary less monthly
	f.txs["acc-brad"] = append(f.txs["acc-brad"], ofTx("13o", "2026-11-14", "CREDIT", 3000, "TRANSF SALDO C/SAL P/CC - BCO 237 AGE 00348 CTA 0017941-8 - DOCTO: 1400348"))
	// someone else with the holder's surname is not the holder
	f.txs["acc-brad"] = append(f.txs["acc-brad"], ofTx("pix3", "2026-11-20", "DEBIT", -300, "PIX ENVIADO - DES Carlos Lima 20/11 - DOCTO: 77"))
	res, err = s.SyncOpenFinance()
	if err != nil || res.Imported != 17 || len(res.Items[0].CashLinked) != 2 || res.Suggested != 1 {
		t.Fatalf("second bank: %+v %v", res, err)
	}
	if got := strings.Join(res.Items[0].CashLinked, ";"); got != "Banco Bradesco 0001234-5;Banco Bradesco 0001234-5 · corrente" {
		t.Fatalf("accounts told apart: %s", got)
	}
	txs, _ := s.st.Transactions(d("2026-06-01"), d("2026-12-31"))
	for _, e := range txs {
		switch {
		case strings.HasPrefix(e.Description, "TRANSF SALDO"):
			if e.Kind != finance.Income || e.Category != "Salário" || (e.Amount != 600000 && e.Amount != 300000) {
				t.Fatalf("salary: %+v", e)
			}
		case strings.HasPrefix(e.Description, "RENTAB"), strings.Contains(e.Description, "Carlos Lima"):
		case strings.Contains(fold(e.Description), "maria"):
			if !e.Transfer() || e.Amount != 500000 {
				t.Fatalf("own transfer not a move: %+v", e)
			}
		default:
			t.Fatalf("only the salaries, the yield, the Pix to someone else and the moves come in: %+v", e)
		}
	}
	snap, _ := s.st.LatestSnapshot()
	if snap.Amount != 350000 {
		t.Fatalf("cash = both banks: %+v", snap)
	}
	// the salary is suggested as a monthly income, the R$ 0,01 yield is not
	sugs, _ := s.Suggestions()
	if len(sugs) != 1 || sugs[0].Rec.Kind != finance.Income || sugs[0].Rec.Amount != 600000 || sugs[0].Rec.Description != "TRANSF SALDO C/SAL P/CC" {
		t.Fatalf("suggestions: %+v", sugs)
	}
	// the person removes the Bradesco cash account: it is not created again
	accs, _ := s.st.CashAccounts()
	for _, a := range accs {
		if strings.Contains(a.Name, "corrente") {
			if _, err := s.DeleteCashAccount(a.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	if res, err = s.SyncOpenFinance(); err != nil || len(res.Items[0].CashLinked) != 0 {
		t.Fatalf("recreated: %+v %v", res, err)
	}
	// an account informed by hand stops the automatic setup
	if _, err := s.SaveCashAccount(CashAccountIn{Name: "Carteira"}); err != nil {
		t.Fatal(err)
	}
	f.accounts["item-00000001"] = append(f.accounts["item-00000001"], OFAccount{ID: "acc-3", Type: "BANK", Currency: "BRL", Name: "Banco Três", Balance: 10})
	if res, err = s.SyncOpenFinance(); err != nil || len(res.Items[0].CashLinked) != 0 {
		t.Fatalf("manual setup: %+v %v", res, err)
	}
}

// Each bank bill is set next to the app's fatura of the month it closed in,
// with what was paid and the transactions the bank links to it.
func TestCardBills(t *testing.T) {
	s := newSvc(t)
	f := coldStartBank(s)
	link := func(id, bill string) {
		for i, tx := range f.txs["acc-card"] {
			if tx.ID == id {
				f.txs["acc-card"][i].CreditCardMetadata = &OFCardMetadata{BillID: bill}
			}
		}
	}
	link("sub10", "b-nov")
	link("mkt100", "b-nov")
	f.txs["acc-card"] = append(f.txs["acc-card"], OFTransaction{ID: "pay", Date: "2026-11-09T12:00:00Z", Type: "CREDIT", Amount: -1500, Description: "Pagamento recebido", Status: "POSTED",
		CreditCardMetadata: &OFCardMetadata{BillID: "b-nov"}})
	f.bills["acc-card"] = []OFBill{
		{ID: "b-oct", DueDate: "2026-10-10T00:00:00Z", CloseDate: "2026-10-03T00:00:00Z", TotalAmount: 3000},
		{ID: "b-nov", DueDate: "2026-11-10T00:00:00Z", CloseDate: "2026-11-03T00:00:00Z", TotalAmount: 1200.5, MinimumPayment: 180,
			FinanceCharges: []OFFinanceCharge{{Type: "IOF", Amount: 3.5}},
			Payments:       []OFBillPayment{{ValueType: "FULL_PAYMENT", PaymentDate: "2026-11-09T00:00:00Z", Amount: 1200.5}}},
	}
	it, err := s.LinkOpenFinance("item-00000001", d("2026-06-01"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SyncOpenFinance(); err != nil {
		t.Fatal(err)
	}
	bills, err := s.CardBills(it.ID)
	if err != nil || len(bills) != 2 {
		t.Fatalf("bills: %+v %v", bills, err)
	}
	nov, oct := bills[0], bills[1]
	st, _ := s.Statement(nov.CardID, nov.Month)
	if nov.Month.String() != "2026-11" || nov.BankTotal != 120050 || nov.Paid != 120050 || !nov.PaidOn.Equal(d("2026-11-09")) || nov.MinPayment != 18000 ||
		nov.Charges != 350 || nov.LinkedCount != 3 || nov.LinkedDebit != 107000+8000 || nov.LinkedCred != 150000 || nov.CardID == 0 ||
		nov.AppTotal != sumItems(st.Items) || nov.AppCount == 0 || nov.Diff() != nov.BankTotal-nov.AppTotal {
		t.Fatalf("november: %+v", nov)
	}
	if oct.Month.String() != "2026-10" || oct.Paid != 0 || oct.LinkedCount != 0 {
		t.Fatalf("october: %+v", oct)
	}
	// line by line: two charges in, the payment out with its reason
	items, err := s.CardBillItems(it.ID, "b-nov")
	if err != nil || len(items) != 3 || items[2].Amount != -150000 || items[2].Status != OFSkipped || items[2].Note == "" ||
		items[0].Amount <= 0 || items[0].Status != OFNew {
		t.Fatalf("items: %+v %v", items, err)
	}
}

func sumItems(es []finance.Entry) int64 {
	var n int64
	for _, e := range es {
		if !e.Projected {
			n += e.Amount
		}
	}
	return n
}

// The bank's bills shape the faturas: each purchase goes on the bill the
// bank put it on, a closed bill records the bank's total and payment, and
// what the bank charges beyond the detailed lines is the undetailed rest.
func TestBankBillsShapeFaturas(t *testing.T) {
	s := newSvc(t) // today 2026-11-16
	f := coldStartBank(s)
	it, err := s.LinkOpenFinance("item-00000001", d("2026-06-01"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SyncOpenFinance(); err != nil {
		t.Fatal(err)
	}
	cards, _ := s.Cards()
	if len(cards) != 1 {
		t.Fatalf("cards: %+v", cards)
	}
	card := cards[0]
	oct, nov, dec := finance.Month(0), finance.Month(0), finance.Month(0)
	oct, _ = finance.ParseMonth("2026-10")
	nov, dec = oct.Add(1), oct.Add(2)
	has := func(m finance.Month, desc string, date string) (finance.Entry, bool) {
		v, err := s.Statement(card.ID, m)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range v.Items {
			if e.Description == desc && e.Date.Equal(d(date)) {
				return e, true
			}
		}
		return finance.Entry{}, false
	}
	// imported before the bills: by the closing day, 2 Oct is October's
	if _, ok := has(oct, "Supermercado Central", "2026-10-02"); !ok {
		t.Fatal("2 Oct purchase not on October before the bills")
	}
	// the bank put it on November's bill, which it closed on 4 Nov and is
	// due on 12 Nov (not the card's usual 3 and 10)
	for i, tx := range f.txs["acc-card"] {
		switch tx.ID {
		case "mkt100":
			f.txs["acc-card"][i].CreditCardMetadata = &OFCardMetadata{BillID: "b-nov"}
		case "parc":
			f.txs["acc-card"][i].CreditCardMetadata.BillID = "b-dec"
		}
	}
	f.bills["acc-card"] = []OFBill{
		{ID: "b-nov", CloseDate: "2026-11-04T00:00:00Z", DueDate: "2026-11-12T00:00:00Z", TotalAmount: 2000,
			Payments: []OFBillPayment{{ValueType: "FULL_PAYMENT", PaymentDate: "2026-11-11T00:00:00Z", Amount: 2000}}},
		// still open: it places purchases, its total is not final yet
		{ID: "b-dec", CloseDate: "2026-12-04T00:00:00Z", DueDate: "2026-12-12T00:00:00Z", TotalAmount: 70},
	}
	if _, err := s.SyncOpenFinance(); err != nil {
		t.Fatal(err)
	}
	if _, ok := has(oct, "Supermercado Central", "2026-10-02"); ok {
		t.Fatal("2 Oct purchase still on October")
	}
	// paid in full on the 11th, a day before it was due: it left the cash then
	e, ok := has(nov, "Supermercado Central", "2026-10-02")
	if !ok || !e.CashDate.Equal(d("2026-11-11")) {
		t.Fatalf("2 Oct purchase not on November's bill, leaving the cash the day it was paid: %+v %v", e, ok)
	}
	v, err := s.Statement(card.ID, nov)
	if err != nil {
		t.Fatal(err)
	}
	if !v.HasBank || v.BankTotal != 200000 || !v.PaidInFull() || !v.PaidOn.Equal(d("2026-11-11")) ||
		!v.Due.Equal(d("2026-11-12")) || !v.Closing.Equal(d("2026-11-04")) ||
		v.Total() != 200000 || v.Rest() != 200000-v.Statement.Items || v.BankGap() != v.Rest() || v.Rest() <= 0 {
		t.Fatalf("november: bank %v %d paid %d on %v due %v total %d items %d rest %d", v.HasBank, v.BankTotal, v.Paid, v.PaidOn, v.Due, v.Total(), v.Statement.Items, v.Rest())
	}
	rest := v.Statement.RestEntry()
	if !rest.CashDate.Equal(d("2026-11-11")) {
		t.Fatalf("undetailed rest leaves cash on %v, not the day the bill was paid", rest.CashDate)
	}
	d2, _ := s.Statement(card.ID, dec)
	if d2.HasBank || d2.HasTotal {
		t.Fatalf("open bill recorded as final: %+v", d2.Statement)
	}
	if _, ok := has(dec, "Otica Modelo 2/10", "2026-11-11"); !ok {
		t.Fatal("parcel not on the open bill")
	}
	// a total the person declared stays; the bank's record follows the bank
	if _, err := s.SetStatementTotal(card.ID, nov, 210000); err != nil {
		t.Fatal(err)
	}
	f.bills["acc-card"][0].TotalAmount = 2050
	if _, err := s.SyncOpenFinance(); err != nil {
		t.Fatal(err)
	}
	v, _ = s.Statement(card.ID, nov)
	if v.Declared != 210000 || v.BankTotal != 205000 || v.PaidInFull() {
		t.Fatalf("declared %d bank %d paid %d", v.Declared, v.BankTotal, v.Paid)
	}
	// with no declared total of its own, a new bank total replaces the old one
	if _, err := s.SetStatementTotal(card.ID, nov, 0); err != nil {
		t.Fatal(err)
	}
	f.bills["acc-card"][0].TotalAmount = 2000
	if _, err := s.SyncOpenFinance(); err != nil {
		t.Fatal(err)
	}
	f.bills["acc-card"][0].TotalAmount = 1990
	if _, err := s.SyncOpenFinance(); err != nil {
		t.Fatal(err)
	}
	v, _ = s.Statement(card.ID, nov)
	if v.Declared != 199000 || v.BankTotal != 199000 || !v.PaidInFull() {
		t.Fatalf("after the bank changed: declared %d bank %d", v.Declared, v.BankTotal)
	}
	sts, err := s.CardStatements(card.ID, 3)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range sts {
		if st.Month == nov && (!st.HasBank || !st.BankDue.Equal(d("2026-11-12"))) {
			t.Fatalf("card statements: %+v", st)
		}
	}
	_ = it
}

// A credit on the card refunding a charge of the same value on the same bill
// cancels it: interest the bank waived, a purchase undone. The payment of
// the bill is no refund, and a refund on another bill leaves the purchase.
func TestRefundOnTheSameBill(t *testing.T) {
	s := newSvc(t) // today 2026-11-16
	f := coldStartBank(s)
	on := func(tx OFTransaction, bill string) OFTransaction {
		tx.CreditCardMetadata = &OFCardMetadata{BillID: bill}
		return tx
	}
	credit := func(id, date string, v float64, desc, bill string) OFTransaction {
		return OFTransaction{ID: id, Date: date + "T12:00:00Z", Type: "CREDIT", Amount: -v, Description: desc, Status: "POSTED",
			CreditCardMetadata: &OFCardMetadata{BillID: bill}}
	}
	f.txs["acc-card"] = append(f.txs["acc-card"],
		on(ofTx("juros", "2026-10-14", "DEBIT", 208.47, "Juros de dívida encerrada"), "b-nov"),
		on(ofTx("multa", "2026-10-14", "DEBIT", 174.58, "Multa por atraso"), "b-nov"),
		on(ofTx("tv", "2026-10-20", "DEBIT", 1500, "Loja de Eletrônicos"), "b-nov"),
		credit("paytv", "2026-10-25", 1500, "Pagamento recebido", "b-nov"),
		on(ofTx("tenis", "2026-10-21", "DEBIT", 99.9, "Loja de Esportes"), "b-nov"),
		on(ofTx("livro", "2026-10-22", "DEBIT", 45, "Livraria Central"), "b-nov"),
		credit("livro-back", "2026-11-06", 45, "Estorno Livraria Central", "b-dec"),
	)
	if _, err := s.LinkOpenFinance("item-00000001", d("2026-06-01")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SyncOpenFinance(); err != nil {
		t.Fatal(err)
	}
	count := func(desc string) int {
		es, _, err := s.st.Entries(finance.MonthOf(d("2026-09-01")), finance.MonthOf(d("2026-12-01")))
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, e := range es {
			if e.ID != 0 && e.Description == desc {
				n++
			}
		}
		return n
	}
	for _, desc := range []string{"Juros de dívida encerrada", "Multa por atraso", "Loja de Eletrônicos", "Loja de Esportes", "Livraria Central"} {
		if count(desc) != 1 {
			t.Fatalf("%s not imported once: %d", desc, count(desc))
		}
	}
	// the bank waives the interest and undoes the sneakers, on the same bill
	f.txs["acc-card"] = append(f.txs["acc-card"],
		credit("waive", "2026-10-14", 208.47, "Encerramento de dívida", "b-nov"),
		credit("tenis-back", "2026-10-23", 99.9, "Estorno Loja de Esportes", "b-nov"))
	res, err := s.SyncOpenFinance()
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Items) != 1 || res.Items[0].Refunded != 2 {
		t.Fatalf("sync: %+v", res.Items)
	}
	if count("Juros de dívida encerrada") != 0 || count("Loja de Esportes") != 0 {
		t.Fatal("refunded charges still counted")
	}
	// the late fee, the purchase paid with the bill's payment and the one
	// refunded on a later bill stay
	if count("Multa por atraso") != 1 || count("Loja de Eletrônicos") != 1 || count("Livraria Central") != 1 {
		t.Fatal("a charge with no refund on its bill left")
	}
	// applied once: a later sync deletes nothing more and brings nothing back
	if res, err = s.SyncOpenFinance(); err != nil || res.Items[0].Refunded != 0 || res.Items[0].Imported != 0 {
		t.Fatalf("second sync: %+v %v", res.Items, err)
	}
	// both sides new in the same sync: neither comes in
	f.txs["acc-card"] = append(f.txs["acc-card"],
		on(ofTx("mug", "2026-11-10", "DEBIT", 30, "Loja de Canecas"), "b-dec"),
		credit("mug-back", "2026-11-11", 30, "Estorno Loja de Canecas", "b-dec"))
	if res, err = s.SyncOpenFinance(); err != nil || res.Items[0].Imported != 0 || count("Loja de Canecas") != 0 {
		t.Fatalf("same-sync refund: %+v %v", res.Items, err)
	}
}

// Money between the holder's own accounts comes in as "Entre contas suas":
// it moves the cash (here from an account outside it) but is neither income
// nor spending; one skipped before that rule comes in once; a salary of the
// same value is not taken for it.
func TestOwnTransfersMoveTheCash(t *testing.T) {
	s := newSvc(t) // today 2026-11-16
	f := newFakeOF()
	s.SetOpenFinance(f)
	f.addItem(s, "item-00000001")
	owner := "MARIA EXEMPLO SOUZA"
	f.accounts["item-00000001"] = []OFAccount{{ID: "acc-nu", Type: "BANK", Currency: "BRL", Name: "Nu Pagamentos S.A.", Balance: 1000, Owner: owner}}
	f.txs["acc-nu"] = []OFTransaction{ofTx("own1", "2026-10-09", "CREDIT", 1500, "Transferência Recebida|MARIA EXEMPLO SOUZA")}
	it, err := s.LinkOpenFinance("item-00000001", d("2026-06-01"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetOpenFinanceBank(it.ID, true); err != nil {
		t.Fatal(err)
	}
	// an earlier version only skipped it
	if _, err := s.st.SaveOpenFinanceSync(nil, []db.OFSeen{{ID: ofExternalPrefix + "own1"}}, nil); err != nil {
		t.Fatal(err)
	}
	if res, err := s.SyncOpenFinance(); err != nil || res.Imported != 1 {
		t.Fatalf("skipped transfer read again: %+v %v", res, err)
	}
	if res, err := s.SyncOpenFinance(); err != nil || res.Imported != 0 {
		t.Fatalf("only once: %+v %v", res, err)
	}
	f.txs["acc-nu"] = append(f.txs["acc-nu"], ofTx("own2", "2026-11-07", "CREDIT", 5432.11, "Transferência Recebida|MARIA EXEMPLO SOUZA"))
	if _, err := s.SyncOpenFinance(); err != nil {
		t.Fatal(err)
	}
	// the salary, a day before and one centavo apart, is no duplicate of it
	f.txs["acc-nu"] = append(f.txs["acc-nu"], ofTx("sal", "2026-11-06", "CREDIT", 5432.10, "TRANSF SALDO C/SAL P/CC - DOCTO: 1"))
	if res, err := s.SyncOpenFinance(); err != nil || res.Imported != 1 || res.Items[0].Duplicates != 0 {
		t.Fatalf("salary: %+v %v", res, err)
	}
	o, err := s.Overview(finance.MonthOf(d("2026-11-01")))
	if err != nil {
		t.Fatal(err)
	}
	if o.Summary.Income != 543210 {
		t.Fatalf("income counts the salary only: %d", o.Summary.Income)
	}
	for _, fm := range o.FlowRows {
		switch fm.Month.String() {
		case "2026-10":
			if fm.In != 0 || fm.Moved != 150000 {
				t.Fatalf("october: in %d moved %d", fm.In, fm.Moved)
			}
		case "2026-11":
			if fm.In != 543210 || fm.Moved != 543211 || !fm.HasPay() || fm.Opening+fm.In-fm.Out+fm.Moved != fm.Closing {
				t.Fatalf("november: %+v", fm)
			}
		}
	}
	// an old transfer, months before the last sync, skipped by an older
	// version: the account's whole history is read, so it comes in too
	f.txs["acc-nu"] = append(f.txs["acc-nu"], ofTx("own0", "2026-07-03", "DEBIT", -2000, "Transferência enviada|MARIA EXEMPLO SOUZA"))
	if _, err := s.st.SaveOpenFinanceSync(nil, []db.OFSeen{{ID: ofExternalPrefix + "own0"}}, nil); err != nil {
		t.Fatal(err)
	}
	if res, err := s.SyncOpenFinance(); err != nil || res.Imported != 1 {
		t.Fatalf("old transfer: %+v %v", res, err)
	}
	// no recurrence is suggested from the moves
	if sugs, _ := s.Suggestions(); len(sugs) != 0 {
		for _, g := range sugs {
			if g.Rec.Category == finance.TransferCategory {
				t.Fatalf("suggested a move: %+v", g.Rec)
			}
		}
	}
}
