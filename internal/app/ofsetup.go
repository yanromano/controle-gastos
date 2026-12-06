package app

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"controle-gastos/internal/db"
	"controle-gastos/internal/finance"
)

// Cold start: what a wallet that just connected a bank needs before its
// numbers mean anything. The first sync brings a year of history, and without
// this the app would show no cash, no card, no fixed bills and no income
// ahead. So the sync itself registers the bank's card (the purchases fall on
// its faturas), follows the bank's balance as the cash, and proposes as
// recurrences what the history shows every month. Nothing here overrides what
// the person set up by hand: each step only acts on an empty setup.

// ofBulkImport: a sync that imports this many transactions brought a history
// (a first sync, or the account turned on), not a day's purchases.
const ofBulkImport = 20

// ---------- the bank's card ----------

// ofEnsureCard registers the connection's credit card when the wallet has no
// card and the bank tells when its bill is due. It returns the card's name
// ("" = nothing created). Best effort: a failure leaves the wallet as it was
// and the sync goes on (the purchases come in without a card, as before).
func (s *Service) ofEnsureCard(it db.OpenFinanceItem) string {
	if !s.CardsEnabled() {
		return ""
	}
	cards, err := s.st.Cards()
	if err != nil || len(cards) > 0 {
		return ""
	}
	accs, err := s.of.Accounts(s.st.Context(), it.ItemID)
	if err != nil {
		return ""
	}
	var credit []OFAccount
	for _, a := range accs {
		if strings.EqualFold(a.Type, "CREDIT") && brl(a.Currency) {
			credit = append(credit, a)
		}
	}
	// with two cards the app could not tell which one a purchase is on
	if len(credit) != 1 || credit[0].CreditData == nil {
		return ""
	}
	a := credit[0]
	closing, due, ok := ofCardDays(a.CreditData, s.loc)
	if !ok {
		return ""
	}
	name := strings.TrimSpace(a.Name)
	if name == "" {
		name = "Cartão " + it.Connector
	}
	if r := []rune(name); len(r) > 40 {
		name = strings.TrimSpace(string(r[:40]))
	}
	limit := finance.FromReais(a.CreditData.CreditLimit)
	if limit < 0 {
		limit = 0
	}
	if _, err := s.SaveCard(CardIn{Name: name, ClosingDay: closing, DueDay: due, Limit: limit, Active: true}); err != nil {
		return ""
	}
	Audit("open_finance_card_created", "ledger_id", s.st.LedgerID(), "item", it.ID)
	return name
}

// ofCardDays reads the closing and due days of a card. The due day is
// required; a missing closing day is taken as 7 days before it, the usual
// gap, which the person can correct in Cartões.
func ofCardDays(c *OFCreditData, loc *time.Location) (closing, due int, ok bool) {
	d := ofDate(c.BalanceDueDate, loc)
	if d.IsZero() {
		return 0, 0, false
	}
	cl := ofDate(c.BalanceCloseDate, loc)
	if cl.IsZero() {
		cl = d.AddDate(0, 0, -7)
	}
	return cl.Day(), d.Day(), true
}

// chargeOrphans puts on card the purchases imported from the bank before any
// card existed: each one goes to the fatura of its date. It returns how many
// purchases moved.
func (s *Service) chargeOrphans(card finance.CreditCard) (int, error) {
	orphans, err := s.st.OrphanCreditPurchases(SourceOpenFinance, finance.RestCategory)
	if err != nil || len(orphans) == 0 {
		return 0, err
	}
	rows := make([]db.TxCharge, 0, len(orphans))
	for _, o := range orphans {
		m := card.StatementFor(o.Date)
		rows = append(rows, db.TxCharge{ID: o.ID, Statement: m.String(), CashDate: card.Due(m)})
	}
	return len(rows), s.st.ChargeTransactions(card.ID, rows)
}

// ---------- the bank's balance as the cash ----------

// ofEnsureCash makes the cash follow the bank: a wallet with no cash account
// and no cash ever informed gets one account per bank account of the
// connection, linked to its balance (applyOFBalances then sets the values).
// A wallet whose cash already follows only the banks gets an account for a
// bank account that just appeared (a second bank connected); one the person
// removed is not created again, since only balances unknown before count.
// Investments are left for the person to add: not all of them are cash.
// It returns the names of the accounts created.
func (s *Service) ofEnsureCash(it db.OpenFinanceItem) []string {
	accs, err := s.st.CashAccounts()
	if err != nil {
		return nil
	}
	linked, before := map[string]bool{}, map[string]bool{}
	if len(accs) == 0 {
		if snap, err := s.st.LatestSnapshot(); err != nil || snap.Set {
			return nil // the person informs the cash by hand
		}
	} else {
		for _, a := range accs {
			if len(a.OFSources) == 0 {
				return nil // an account informed by hand: the setup is the person's
			}
			for _, src := range a.OFSources {
				linked[src] = true
			}
		}
		for _, b := range it.Balances { // read before this sync
			before[b.ID] = true
		}
	}
	fresh, err := s.st.OpenFinanceItem(it.ID)
	if err != nil {
		return nil
	}
	var names []string
	for _, b := range fresh.Balances {
		if b.Kind != "account" || linked[b.ID] || before[b.ID] {
			continue
		}
		name := ofAccountName(b.Name, it.Connector)
		id, err := s.SaveCashAccount(CashAccountIn{Name: name})
		if err != nil { // two accounts of the same bank: tell them apart
			name = ofAccountName(b.Name, it.Connector) + " · " + ofSubtypeLabel(b.Subtype)
			if id, err = s.SaveCashAccount(CashAccountIn{Name: name}); err != nil {
				continue
			}
		}
		if err := s.st.SetCashAccountSources(id, []string{b.ID}); err != nil {
			continue
		}
		names = append(names, name)
	}
	if len(names) > 0 {
		Audit("open_finance_cash_linked", "ledger_id", s.st.LedgerID(), "item", it.ID, "accounts", len(names))
	}
	return names
}

// ofGotAccount reports whether the balances just read show a bank account
// the connection did not have at its last sync.
func (s *Service) ofGotAccount(it db.OpenFinanceItem) bool {
	if it.SyncedAt.IsZero() || len(it.Balances) == 0 {
		return false
	}
	known := map[string]bool{}
	for _, b := range it.Balances {
		known[b.ID] = true
	}
	fresh, err := s.st.OpenFinanceItem(it.ID)
	if err != nil {
		return false
	}
	for _, b := range fresh.Balances {
		if b.Kind == "account" && !known[b.ID] {
			return true
		}
	}
	return false
}

// ofSubtypeLabel names the kind of a bank account, to tell apart two accounts
// of the same bank.
func ofSubtypeLabel(subtype string) string {
	switch strings.ToUpper(subtype) {
	case "CHECKING_ACCOUNT":
		return "corrente"
	case "SAVINGS_ACCOUNT":
		return "poupança"
	case "PAYMENT_ACCOUNT":
		return "pagamento"
	case "":
		return "outra"
	}
	return strings.ToLower(strings.ReplaceAll(subtype, "_", " "))
}

// ofAccountName shortens a bank account's name for the cash list:
// "Nu Pagamentos S.A. - Instituição de Pagamento 74144101-8" → "Nu Pagamentos S.A.".
func ofAccountName(name, connector string) string {
	short, _, _ := strings.Cut(name, " - ")
	short = strings.TrimSpace(short)
	if short == "" {
		short = "Conta " + connector
	}
	if r := []rune(short); len(r) > 40 {
		short = strings.TrimSpace(string(r[:40]))
	}
	return short
}

// ---------- reading the bank's statement ----------

// isSalary: an income the bank or its description says is pay ("CRED
// SALARIO", "Pagto folha", "Pró-labore").
func isSalary(desc, category string) bool {
	if fold(category) == "salary" {
		return true
	}
	d := fold(desc)
	for _, w := range []string{"salario", "c/sal", "folha de pagamento", "pagto folha", "pgto folha", "credito folha", "proventos", "pro labore", "pro-labore", "prolabore"} {
		if strings.Contains(d, w) {
			return true
		}
	}
	return false
}

var reParcelSuffix = regexp.MustCompile(`(^|\D)0*(\d{1,2})\s*/\s*0*(\d{1,2})\s*$`)

// ofHasParcel reports whether the bank's description already ends with the
// parcel ("Loja X 3/10", "FARMACIA DE3/3"), so it is not written twice.
func ofHasParcel(desc string, n, total int) bool {
	m := reParcelSuffix.FindStringSubmatch(desc)
	return m != nil && m[2] == fmt.Sprint(n) && m[3] == fmt.Sprint(total)
}

// isCarriedBalance: a line of the card that is last month's unpaid bill
// brought forward. Its purchases were imported one by one already; the
// interest and the fine come as their own lines and do count.
func isCarriedBalance(desc string) bool {
	d := fold(desc)
	return strings.Contains(d, "saldo em atraso") || strings.Contains(d, "saldo anterior") ||
		strings.Contains(d, "saldo restante da fatura") || strings.Contains(d, "saldo da fatura anterior")
}

// isCardTopUp: the account receiving money from the person's own credit card
// (Nubank's "Pix no crédito" first puts the value on the account, then sends
// the Pix). It is the card lending, not income.
func isCardTopUp(desc string) bool {
	d := fold(desc)
	return strings.Contains(d, "valor adicionado na conta por cartao de credito") ||
		strings.Contains(d, "valor adicionado por cartao de credito")
}

// ofPairRefunds pairs a card credit with a charge of the same value (±1
// centavo) on the same bill: the bank gave that charge back (a cancelled
// purchase, interest it waived as "Encerramento de dívida"), so neither
// counts. The payment of the bill is no refund, and a refund on another bill
// stays as it is (the purchase happened). IOF refunds have their own rule.
func ofPairRefunds(cands []ofCand) {
	used := map[int]bool{}
	for i := range cands {
		cr := &cands[i]
		if cr.ignore || !cr.card || cr.bill == "" || cr.iofRefund || cr.tx.Kind != finance.Income ||
			strings.Contains(fold(cr.tx.Description), "pagamento") {
			continue
		}
		best := -1
		for j := range cands {
			c := &cands[j]
			if used[j] || c.ignore || !c.card || c.bill != cr.bill || c.skip != "" || c.tx.Kind != finance.Expense ||
				abs64(c.tx.Amount-cr.tx.Amount) > 1 {
				continue
			}
			if best < 0 || absDur(cr.tx.Date.Sub(c.tx.Date)) < absDur(cr.tx.Date.Sub(cands[best].tx.Date)) {
				best = j
			}
		}
		if best < 0 {
			continue
		}
		used[best] = true
		ch := &cands[best]
		ch.skip = "estornado na mesma fatura (" + cr.tx.Description + ")"
		cr.refundOf = ch.ext
		cr.skip = "estorno de " + ch.tx.Description + " (mesma fatura): a cobrança não conta"
	}
}

// ofRefundKey marks a same-bill refund as applied (its charge deleted).
func ofRefundKey(ext string) string { return "estorno:" + ext }

// ofPairCreditPix handles a Pix paid with the credit card. The bank shows it
// three times: the card's charge (value + fee), the value arriving on the
// account, and the Pix leaving it. Only the card's charge is spending: the
// two account lines cancel out and are left out, and a charge the bank calls
// just "Pagamento de pix" takes the receiver's name, so it can be categorized.
func ofPairCreditPix(cands []ofCand) {
	used := map[int]bool{}
	for i := range cands {
		top := &cands[i]
		if top.ignore || !top.topUp {
			continue
		}
		// the Pix this money paid: same value, the same day or the next
		out := -1
		for j := range cands {
			c := &cands[j]
			if used[j] || c.ignore || c.card || c.skip != "" || c.tx.Kind != finance.Expense || c.tx.Amount != top.tx.Amount {
				continue
			}
			if days := c.tx.Date.Sub(top.tx.Date).Hours() / 24; days < 0 || days > 1 {
				continue
			}
			out = j
			break
		}
		if out < 0 {
			continue
		}
		used[out] = true
		payee := ofMerchant(cands[out].tx.Description)
		cands[out].skip = "Pix no crédito: pago com o cartão (a compra entra pelo cartão)"
		if payee == cands[out].tx.Description {
			continue // the transfer names nobody
		}
		// the card's charge, when the bank calls it just "Pagamento de pix":
		// the value plus the fee (up to 20%), ±1 day. A charge that already
		// carries the receiver's name needs nothing.
		for j := range cands {
			c := &cands[j]
			if used[j] || c.ignore || !c.card || c.skip != "" || c.tx.Kind != finance.Expense ||
				!strings.Contains(fold(c.tx.Description), "pagamento de pix") {
				continue
			}
			if c.tx.Amount < top.tx.Amount || c.tx.Amount*10 > top.tx.Amount*12 {
				continue
			}
			if days := c.tx.Date.Sub(top.tx.Date).Hours() / 24; days < -1 || days > 1 {
				continue
			}
			used[j] = true
			c.tx.Description = "Pix no crédito|" + payee
			break
		}
	}
}

// utilityCategories are the bank's categories that only a company bills: a
// transfer to a person tagged with one of them was misread (a "da Luz" in
// the receiver's name is not the electricity bill).
var utilityCategories = map[string]bool{"electricity": true, "gas": true, "water": true, "internet": true,
	"telecommunications": true, "mobile": true}

// companyWords in the other side's name say it is a company.
var companyWords = map[string]bool{"ltda": true, "sa": true, "s/a": true, "eireli": true, "mei": true, "me": true,
	"epp": true, "cia": true, "companhia": true, "distribuidora": true, "distribuicao": true, "energia": true,
	"eletrica": true, "saneamento": true, "telecom": true, "servicos": true, "comercio": true, "industria": true,
	"associacao": true, "condominio": true, "banco": true, "pagamentos": true, "instituicao": true, "cooperativa": true}

// ofIsPerson reports whether the other side of an account transaction is a
// person: its document is a CPF or, with no document, the transfer names
// someone without any company word.
func ofIsPerson(t OFTransaction, desc string, out bool) bool {
	var other *OFParty
	if p := t.PaymentData; p != nil {
		if other = p.Payer; out {
			other = p.Receiver
		}
	}
	if d := other.doc(); d != "" {
		return len(d) == 11
	}
	_, name, ok := strings.Cut(desc, "|")
	if name = strings.TrimSpace(name); !ok || name == "" {
		return false
	}
	words := strings.FieldsFunc(fold(name), func(r rune) bool { return r == ' ' || r == '.' || r == ',' || r == '-' })
	if len(words) < 2 {
		return false
	}
	for _, w := range words {
		if companyWords[w] || strings.ContainsAny(w, "0123456789") {
			return false
		}
	}
	return true
}

// ---------- what repeats every month ----------

// recDismissedSetting keeps the merchants whose suggested recurrence the
// person dismissed, so the same suggestion does not come back.
const recDismissedSetting = "rec_suggest_dismissed"

const (
	recLookback    = 6  // months of history read
	recMaxNew      = 40 // suggestions created at once
	recMaxDismiss  = 300
	recSpreadLimit = 35  // % around the median a value may be and still be "the same bill"
	recMinAmount   = 500 // centavos: a yield of R$ 0,01 a month is not a bill to plan for
)

// transferWords start a bank description that names nobody.
var transferWords = map[string]bool{"transferencia": true, "pix": true, "pagamento": true, "resgate": true,
	"compra": true, "saque": true, "deposito": true, "ted": true, "doc": true, "estorno": true, "valor": true,
	"debito": true, "credito": true, "tarifa": true}

// recKey identifies who a transaction is with, for telling what repeats:
// "" when the description names nobody.
func recKey(desc string) string {
	var words []string
	for _, w := range strings.Fields(descKey(recName(desc))) {
		if !strings.ContainsAny(w, "0123456789") {
			words = append(words, w)
		}
	}
	k := strings.Join(words, " ")
	if k == "" {
		return ""
	}
	if !strings.Contains(desc, "|") && transferWords[firstWordAny(k)] {
		return ""
	}
	return k
}

// recName is who a transaction is with, as a recurrence's name: the other
// side of a transfer, or the bank's own text without what comes after " - "
// (a document, a date, an account: "TRANSF SALDO C/SAL P/CC - BCO 237 ...")
// and without a parcel.
func recName(desc string) string {
	merchant := ofMerchant(desc)
	if !strings.Contains(desc, "|") {
		if head, _, ok := strings.Cut(merchant, " - "); ok && strings.TrimSpace(head) != "" {
			merchant = head
		}
	}
	return strings.TrimSpace(reParcelSuffix.ReplaceAllString(merchant, "$1"))
}

func firstWordAny(k string) string {
	w, _, _ := strings.Cut(k, " ")
	return w
}

func (s *Service) recDismissed() map[string]bool {
	out := map[string]bool{}
	var keys []string
	if v := s.st.Setting(recDismissedSetting); v != "" && json.Unmarshal([]byte(v), &keys) == nil {
		for _, k := range keys {
			out[k] = true
		}
	}
	return out
}

func (s *Service) rememberDismissed(desc string) error {
	k := recKey(desc)
	if k == "" {
		return nil
	}
	var keys []string
	if v := s.st.Setting(recDismissedSetting); v != "" {
		json.Unmarshal([]byte(v), &keys)
	}
	for _, old := range keys {
		if old == k {
			return nil
		}
	}
	keys = append(keys, k)
	if len(keys) > recMaxDismiss {
		keys = keys[len(keys)-recMaxDismiss:]
	}
	b, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	return s.st.SetSetting(recDismissedSetting, string(b))
}

// SuggestRecurrences reads the last months and proposes, as suggestions
// waiting in Recorrentes, what shows up about once a month with about the
// same value: subscriptions, rent, a salary. It never touches a recurrence
// that exists, never proposes the same merchant twice, and skips what the
// person dismissed before. It returns how many suggestions it created.
func (s *Service) SuggestRecurrences() (int, error) {
	txs, err := s.st.AllTransactions()
	if err != nil {
		return 0, err
	}
	recs, err := s.st.Recurrences()
	if err != nil {
		return 0, err
	}
	today := s.Today()
	cur := finance.MonthOf(today)
	from := cur.Add(-recLookback).First()

	type series struct {
		kind    finance.Kind
		key     string
		entries []finance.Entry
	}
	byKey := map[string]*series{}
	var order []string
	for _, e := range txs {
		if e.ID == 0 || e.Projected || e.StatementRest || e.RecurrenceID != 0 || e.InstallmentOf > 0 || e.DebtID != 0 ||
			e.Date.Before(from) || e.Date.After(today) || isBillTotal(e.Category) || isIOF(e.Description) || e.Transfer() {
			continue
		}
		k := recKey(e.Description)
		if k == "" {
			continue
		}
		id := string(e.Kind) + "/" + k
		sr := byKey[id]
		if sr == nil {
			sr = &series{kind: e.Kind, key: k}
			byKey[id] = sr
			order = append(order, id)
		}
		sr.entries = append(sr.entries, e)
	}

	// who already has a recurrence (accepted or still suggested)
	taken := map[string]bool{}
	for _, r := range recs {
		taken[string(r.Kind)+"/"+descKey(r.Description)] = true
	}
	dismissed := s.recDismissed()

	type cand struct {
		in     RecIn
		amount int64
	}
	var cands []cand
	for _, id := range order {
		sr := byKey[id]
		if taken[id] || dismissed[sr.key] {
			continue
		}
		es := sr.entries
		sort.SliceStable(es, func(i, j int) bool { return es[i].Date.Before(es[j].Date) })
		months := map[finance.Month]bool{}
		for _, e := range es {
			months[finance.MonthOf(e.Date)] = true
		}
		last := es[len(es)-1]
		lastMonth := finance.MonthOf(last.Date)
		if len(months) < 3 || lastMonth < cur.Add(-1) {
			continue // too little history, or it stopped
		}
		recent := 0
		for m := lastMonth.Add(-3); m <= lastMonth; m++ {
			if months[m] {
				recent++
			}
		}
		// about once a month: a supermarket visited every week is not a bill,
		// a salary with a bonus or a 13th now and then still is
		if recent < 3 || 2*len(es) > 3*len(months)+2 {
			continue
		}
		amounts := make([]int64, len(es))
		for i, e := range es {
			amounts[i] = e.Amount
		}
		sort.Slice(amounts, func(i, j int) bool { return amounts[i] < amounts[j] })
		median := amounts[len(amounts)/2]
		// the regular ones: within the spread of the median. An extra (a
		// bonus, a 13th) neither sets the value nor the day.
		var regular []finance.Entry
		for _, e := range es {
			if abs64(e.Amount-median)*100 <= median*recSpreadLimit {
				regular = append(regular, e)
			}
		}
		if median < recMinAmount || len(regular) < 3 || finance.MonthOf(regular[len(regular)-1].Date) < cur.Add(-1) {
			continue // the values are all over the place, or the regular one stopped
		}
		last = regular[len(regular)-1]
		days := make([]int, len(regular))
		for i, e := range regular {
			days[i] = e.Date.Day()
		}
		sort.Ints(days)
		desc := recName(last.Description)
		in := RecIn{Kind: sr.kind, Description: desc, Category: CategoryRef{ID: last.CategoryID}, Amount: last.Amount,
			Day: days[len(days)/2], Interval: 1, Start: lastMonth.Add(1), EndMode: finance.EndNever, Pending: true}
		if sr.kind == finance.Expense {
			in.Payment = last.Payment
			if last.Payment == finance.Credit {
				in.CardID = last.CardID
			}
		}
		cands = append(cands, cand{in, last.Amount})
	}
	// the bills that weigh the most first
	sort.SliceStable(cands, func(i, j int) bool { return cands[i].amount > cands[j].amount })
	if len(cands) > recMaxNew {
		cands = cands[:recMaxNew]
	}
	n := 0
	for _, c := range cands {
		if _, err := s.SaveRecurrence(c.in); err != nil {
			continue // a category deleted meanwhile, a card turned off: skip that one
		}
		n++
	}
	if n > 0 {
		Audit("recurrences_suggested", "ledger_id", s.st.LedgerID(), "count", n)
	}
	return n, nil
}

// ---------- what the rules left out ----------

// OpenFinanceLeftOut lists what the import rules keep out of a connection in
// a month (0 = the whole history): card payments, transfers between the
// person's own accounts, investments, the account's side of a Pix on credit.
// It answers "where did the money come from": a month that spent more than it
// earned was paid by something here, or by money already in the account.
// Read only; the rows the person discarded or deleted are not here.
func (s *Service) OpenFinanceLeftOut(id int64, m finance.Month) (OFPreview, error) {
	if s.client() == nil {
		return OFPreview{}, s.errOFOff()
	}
	it, err := s.st.OpenFinanceItem(id)
	if err != nil {
		return OFPreview{}, notFound(err, "conexão")
	}
	p := OFPreview{Item: it}
	pi, err := s.of.Item(s.st.Context(), it.ItemID)
	if err != nil {
		return p, err
	}
	if pi.ClientUserID != s.of.ClientUserID(s.st.LedgerID()) {
		return p, invalid("%s", OFOrphanMsg)
	}
	p.Status = pi.Status
	lo, hi := it.ImportFrom, s.Today()
	if m != 0 {
		lo, hi = m.First(), m.Last()
	}
	// a little earlier: a Pix on credit pairs lines a day apart
	since := lo
	if !since.IsZero() {
		since = since.AddDate(0, 0, -3)
	}
	cands, err := s.ofFetch(it, func(OFAccount) time.Time { return since })
	if err != nil {
		return p, err
	}
	for _, c := range cands {
		if c.ignore || c.skip == "" || c.tx.Date.Before(lo) || c.tx.Date.After(hi) {
			continue
		}
		p.Rows = append(p.Rows, OFRow{ID: c.ext, Card: c.card, Date: c.tx.Date, Description: c.tx.Description,
			Amount: c.tx.Amount, Kind: c.tx.Kind, Payment: c.tx.Payment, Status: OFSkipped, Note: c.skip})
		if c.tx.Kind == finance.Income {
			p.IncomeTotal += c.tx.Amount
		} else {
			p.NewTotal += c.tx.Amount
		}
	}
	sort.SliceStable(p.Rows, func(i, j int) bool { return p.Rows[i].Date.Before(p.Rows[j].Date) })
	p.Skipped = len(p.Rows)
	return p, nil
}

// ---------- starting over ----------

// ReimportOpenFinance throws away everything the connections imported and
// reads the banks' whole history again, as a first sync would: for a wallet
// whose import predates its setup (no card yet, rules taught later). What
// the person entered by hand stays; corrections of imported entries are lost,
// except the categories taught (the merchant memory applies again). It
// returns how many transactions were deleted and what the new sync did.
func (s *Service) ReimportOpenFinance() (int, OFSync, error) {
	if s.client() == nil {
		return 0, OFSync{}, s.errOFOff()
	}
	items, err := s.st.OpenFinanceItems()
	if err != nil {
		return 0, OFSync{}, err
	}
	if len(items) == 0 {
		return 0, OFSync{}, invalid("nenhum banco conectado")
	}
	// nothing is deleted unless every bank answers now
	for _, it := range items {
		if _, err := s.of.Item(s.st.Context(), it.ItemID); err != nil {
			return 0, OFSync{}, invalid("o banco %s não respondeu agora; nada foi apagado, tente de novo mais tarde", it.Connector)
		}
	}
	deleted, err := s.st.ResetOpenFinanceImport(SourceOpenFinance)
	if err != nil {
		return 0, OFSync{}, err
	}
	Audit("open_finance_reimport", "ledger_id", s.st.LedgerID(), "deleted", deleted)
	out, err := s.SyncOpenFinance()
	return deleted, out, err
}
