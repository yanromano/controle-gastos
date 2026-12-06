package app

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"

	"controle-gastos/internal/db"
	"controle-gastos/internal/finance"
)

// SourceOpenFinance marks transactions imported from a bank connection.
const SourceOpenFinance = "openfinance"

// ofExternalPrefix namespaces Pluggy transaction ids in transactions.external_id.
const ofExternalPrefix = "pluggy:"

// ofSyncEvery is how often the background job syncs every wallet.
const ofSyncEvery = 3 * time.Hour

// ofResync is how far back each sync looks again, for transactions the bank
// posts late; the seen table keeps them from being imported twice.
const ofResync = 30 * 24 * time.Hour

// OFOrphanMsg is the sync error of a connection the wallet's Pluggy account
// can't see: it was created by another account (e.g. the server's, before
// each person had their own). The fix is to reconnect the bank.
const OFOrphanMsg = "Esta conexão foi criada por outra conta Pluggy: desconecte e conecte o banco de novo."

// errOFOff says why Open Finance can't be used by this wallet now.
func (s *Service) errOFOff() error {
	if !s.ofAllowed {
		return invalid("o Open Finance não está liberado para a sua conta: peça ao administrador")
	}
	return invalid("cadastre a sua conta Pluggy (client id e secret do Meu Pluggy) em Perfil → Open Finance")
}

// client is the wallet's Pluggy client, built from its own credentials the
// first time it is needed (nil: module not allowed, or no credentials yet).
func (s *Service) client() OpenFinance {
	if s.ofTried {
		return s.of
	}
	s.ofTried = true
	if !s.ofAllowed || s.ofFactory == nil || s.sealer == nil {
		return nil
	}
	c, ok, err := s.st.OpenFinanceCredentials()
	if err != nil || !ok {
		return nil
	}
	secret, err := s.sealer.Open(c.SecretEnc)
	if err != nil {
		Audit("open_finance_secret_unreadable", "ledger_id", s.st.LedgerID())
		return nil
	}
	s.of = s.ofFactory(c.ClientID, secret)
	return s.of
}

// OpenFinanceAllowed reports whether an admin turned the module on for the
// acting user (the tab shows; credentials may still be missing).
func (s *Service) OpenFinanceAllowed() bool { return s.ofAllowed }

// OFAccountInfo is what the screen shows of the wallet's Pluggy account:
// never the secret.
type OFAccountInfo struct {
	Configured bool
	ClientHint string // last 4 characters of the client id
	UpdatedAt  time.Time
}

func (s *Service) OpenFinanceAccount() (OFAccountInfo, error) {
	c, ok, err := s.st.OpenFinanceCredentials()
	if err != nil || !ok {
		return OFAccountInfo{}, err
	}
	hint := c.ClientID
	if len(hint) > 4 {
		hint = hint[len(hint)-4:]
	}
	return OFAccountInfo{Configured: true, ClientHint: hint, UpdatedAt: c.UpdatedAt}, nil
}

var reClientID = regexp.MustCompile(`^[A-Za-z0-9-]{8,64}$`)

// SaveOpenFinanceCredentials stores the wallet's own Pluggy account (the
// application of its Meu Pluggy), after Pluggy accepts it. The secret is
// sealed with the server key and never shown again. It returns how many
// connections the new account can't see (created by another account): they
// are flagged with OFOrphanMsg so the person reconnects them.
func (s *Service) SaveOpenFinanceCredentials(clientID, secret string) (orphans int, err error) {
	if !s.ofAllowed {
		return 0, s.errOFOff()
	}
	if s.sealer == nil || s.ofFactory == nil {
		return 0, invalid("o servidor ainda não tem a chave para guardar credenciais (APP_DATA_KEY): avise o administrador")
	}
	clientID, secret = strings.TrimSpace(clientID), strings.TrimSpace(secret)
	if !reClientID.MatchString(clientID) {
		return 0, invalid("client id inválido: copie o da sua aplicação em dashboard.pluggy.ai")
	}
	if secret == "" || len(secret) > 200 {
		return 0, invalid("client secret inválido")
	}
	old, had, err := s.st.OpenFinanceCredentials()
	if err != nil {
		return 0, err
	}
	if had && old.ClientID != clientID {
		items, err := s.st.OpenFinanceItems()
		if err != nil {
			return 0, err
		}
		if len(items) > 0 {
			return 0, invalid("desconecte os bancos antes de trocar de conta Pluggy: as conexões pertencem à conta atual")
		}
	}
	if err := s.ofFactory(clientID, secret).Verify(s.st.Context()); err != nil {
		return 0, err
	}
	if err := s.st.SaveOpenFinanceCredentials(clientID, s.sealer.Seal(secret)); err != nil {
		return 0, err
	}
	s.of, s.ofTried = nil, false
	Audit("open_finance_credentials_saved", "ledger_id", s.st.LedgerID())
	// connections made by another account (the server's, before each person
	// had their own) are invisible to this one: flag them to reconnect
	items, err := s.st.OpenFinanceItems()
	if err != nil {
		return 0, err
	}
	client := s.client()
	for _, it := range items {
		pi, ierr := client.Item(s.st.Context(), it.ItemID)
		var he *httpError
		if (errors.As(ierr, &he) && he.status == http.StatusNotFound) || (ierr == nil && pi.ClientUserID != client.ClientUserID(s.st.LedgerID())) {
			if err := s.st.MarkOpenFinanceSync(it.ID, it.Status, OFOrphanMsg, s.now(), time.Time{}); err != nil {
				return orphans, err
			}
			orphans++
		}
	}
	return orphans, nil
}

// DeleteOpenFinanceCredentials removes the wallet's Pluggy account; the banks
// must be disconnected first.
func (s *Service) DeleteOpenFinanceCredentials() error {
	if !s.ofAllowed {
		return s.errOFOff()
	}
	items, err := s.st.OpenFinanceItems()
	if err != nil {
		return err
	}
	if len(items) > 0 {
		return invalid("desconecte os bancos antes de remover a conta Pluggy")
	}
	if err := s.st.DeleteOpenFinanceCredentials(); err != nil {
		return err
	}
	s.of, s.ofTried = nil, false
	Audit("open_finance_credentials_deleted", "ledger_id", s.st.LedgerID())
	return nil
}

// Detached returns a copy of the service whose database and Pluggy calls do
// not stop when the web request ends (the person leaves the page, or the
// response times out), bounded by its own timeout. For Open Finance syncs
// started from the screen, which can take longer than a request.
func (s *Service) Detached(timeout time.Duration) (*Service, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.st.Context()), timeout)
	c := *s
	c.st = s.st.WithContext(ctx)
	return &c, cancel
}

// ErrMessage is a user-facing message for an Open Finance error: the
// validation message, or a generic one for a failure reaching the bank.
func ErrMessage(err error) string {
	var v *ValidationError
	if errors.As(err, &v) {
		return v.Msg
	}
	return "não foi possível falar com o banco agora"
}

// OpenFinanceEnabled reports whether this wallet can use Open Finance now:
// allowed for the user and with its own Pluggy account saved.
func (s *Service) OpenFinanceEnabled() bool { return s.client() != nil }

func (s *Service) OpenFinanceItems() ([]db.OpenFinanceItem, error) { return s.st.OpenFinanceItems() }

// OpenFinanceConnectToken is the short-lived (30 min) token the Pluggy
// Connect widget opens with. id = 0 connects a new bank; an item of this
// ledger reopens it to renew its consent or credentials.
func (s *Service) OpenFinanceConnectToken(id int64) (string, error) {
	if s.client() == nil {
		return "", s.errOFOff()
	}
	itemID := ""
	if id != 0 {
		it, err := s.st.OpenFinanceItem(id)
		if err != nil {
			return "", notFound(err, "conexão")
		}
		itemID = it.ItemID
	}
	return s.of.ConnectToken(s.st.Context(), s.of.ClientUserID(s.st.LedgerID()), itemID)
}

var reItemID = regexp.MustCompile(`^[A-Za-z0-9-]{8,64}$`)

// LinkOpenFinance saves the bank connection the widget just created. The
// item must carry this ledger's clientUserId: an item id copied from another
// account is refused. Transactions before importFrom are never imported
// (zero: all the history the bank shares). From then on the connection
// imports on its own (the web runs the first sync right away).
func (s *Service) LinkOpenFinance(itemID string, importFrom time.Time) (db.OpenFinanceItem, error) {
	if s.client() == nil {
		return db.OpenFinanceItem{}, s.errOFOff()
	}
	itemID = strings.TrimSpace(itemID)
	if !reItemID.MatchString(itemID) {
		return db.OpenFinanceItem{}, invalid("conexão inválida")
	}
	if importFrom.After(s.Today()) {
		return db.OpenFinanceItem{}, invalid("a data inicial da importação não pode ser no futuro")
	}
	it, err := s.of.Item(s.st.Context(), itemID)
	var he *httpError
	if errors.As(err, &he) && (he.status == http.StatusNotFound || he.status == http.StatusBadRequest) {
		return db.OpenFinanceItem{}, invalid("conexão não encontrada na Pluggy")
	}
	if err != nil {
		return db.OpenFinanceItem{}, err
	}
	notOurs := invalid("esta conexão não foi criada por esta carteira")
	if it.ClientUserID != s.of.ClientUserID(s.st.LedgerID()) {
		Audit("open_finance_refused", "ledger_id", s.st.LedgerID(), "reason", "client_user_id")
		return db.OpenFinanceItem{}, notOurs
	}
	id, ok, err := s.st.AddOpenFinanceItem(it.ID, it.Connector.Name, it.Status, importFrom)
	if err != nil {
		return db.OpenFinanceItem{}, err
	}
	if !ok {
		return db.OpenFinanceItem{}, notOurs
	}
	Audit("open_finance_linked", "ledger_id", s.st.LedgerID(), "item", id)
	return s.st.OpenFinanceItem(id)
}

// UnlinkOpenFinance removes a connection: here and at Pluggy, which ends the
// consent. The transactions it imported stay.
func (s *Service) UnlinkOpenFinance(id int64) error {
	it, err := s.st.OpenFinanceItem(id)
	if err != nil {
		return notFound(err, "conexão")
	}
	if err := s.st.DeleteOpenFinanceItem(id); err != nil {
		return err
	}
	Audit("open_finance_unlinked", "ledger_id", s.st.LedgerID(), "item", id)
	// an orphan belongs to another Pluggy account: this one can't delete it
	if s.client() != nil && it.SyncError != OFOrphanMsg {
		if err := s.of.DeleteItem(s.st.Context(), it.ItemID); err != nil {
			var he *httpError
			if !errors.As(err, &he) || he.status != http.StatusNotFound {
				Audit("open_finance_unlink_remote_failed", "ledger_id", s.st.LedgerID(), "item", id)
				return invalid("conexão removida do app, mas a Pluggy não confirmou o fim do acesso: revogue-o também no app do seu banco ou em meu.pluggy.ai")
			}
		}
	}
	return nil
}

// What importing does with each Pluggy transaction.
const (
	OFNew        = "novo"
	OFRecurrence = "confirma recorrência"
	OFDuplicate  = "já lançado"
	OFSkipped    = "não entra"
	OFDiscarded  = "desconsiderado" // the user chose to leave it out
)

// OFRow is a Pluggy transaction and what importing it does.
type OFRow struct {
	ID          string // the bank's transaction ("pluggy:<id>"): pass it to ImportOpenFinance to leave it out
	Card        bool   // from a credit card (else a bank account)
	Date        time.Time
	Description string
	Amount      int64
	Kind        finance.Kind
	Payment     finance.PaymentMethod
	Status      string     // OFNew, OFRecurrence, OFDuplicate, OFSkipped
	Note        string     // why, or what it matched
	Category    string     // for OFNew and OFRecurrence
	keepTrying  bool       // a conflict: not marked seen, decided again next time
	row         db.TxInput // what gets saved (OFNew, OFRecurrence)
	deleteID    int64      // a refund: the charge it deletes (an IOF, or a charge on the same bill)
	refund      bool       // deleteID is a charge refunded on the same bill (not an IOF)
	applyKey    string     // a refund applied: marked seen so it is not applied twice
	matchID     int64      // a duplicate: the app transaction it repeats
}

// OFPreview is what importing a connection would do now.
type OFPreview struct {
	Item                                 db.OpenFinanceItem
	Status                               string // Pluggy item status
	Rows                                 []OFRow
	New, Recurrence, Duplicates, Skipped int
	NewTotal                             int64 // sum of the new expenses (OpenFinanceLeftOut: of the expenses left out)
	IncomeTotal                          int64 // OpenFinanceLeftOut: sum of the income left out
}

// SetOpenFinanceBank turns importing a connection's bank accounts (pix,
// débito, boletos, receitas) on or off; cards are always imported. Turning it
// on brings the account's history in on the next sync.
func (s *Service) SetOpenFinanceBank(id int64, on bool) error {
	if _, err := s.st.OpenFinanceItem(id); err != nil {
		return notFound(err, "conexão")
	}
	if err := s.st.SetOpenFinanceBank(id, on); err != nil {
		return err
	}
	Audit("open_finance_bank", "ledger_id", s.st.LedgerID(), "item", id, "on", on)
	return nil
}

// OFItemSync is what one sync did for one connection.
type OFItemSync struct {
	ID         int64
	Connector  string
	Status     string
	Imported   int
	Recurrence int // of Imported: confirmed recurrence occurrences
	Skipped    int // pending, card bill payments, transfers between own accounts, refunds
	Duplicates int // already in the app, entered by hand or from a statement
	Discarded  int // left out by the user (ImportOpenFinance exclude)
	// IOFRefunded: IOFs deleted because the card refunded them later.
	IOFRefunded int
	// Refunded: charges deleted because a refund of the same value came on
	// the same bill (a cancelled purchase, interest the bank waived).
	Refunded int
	// newAccount: a bank account appeared in the connection (its history
	// came in), so the recurrences are looked for again
	newAccount bool
	Error      string
	// BalanceError: the balances (cash accounts) could not be read; the
	// transactions were still imported.
	BalanceError string
	// CardCreated: the card this sync registered from the bank's data (first
	// sync of a wallet without cards); CashLinked: the cash accounts it
	// created to follow the bank's balances.
	CardCreated string
	CashLinked  []string
}

type OFSync struct {
	Items    []OFItemSync
	Imported int
	// CashUpdated: cash accounts linked to Open Finance got new balances.
	CashUpdated bool
	// Suggested: recurrences proposed from the imported history (waiting in
	// Recorrentes for the person to accept or dismiss).
	Suggested int
}

// PreviewOpenFinance fetches a connection's transactions and tells, without
// saving, what importing them would do.
func (s *Service) PreviewOpenFinance(id int64) (OFPreview, error) {
	if s.client() == nil {
		return OFPreview{}, s.errOFOff()
	}
	it, err := s.st.OpenFinanceItem(id)
	if err != nil {
		return OFPreview{}, notFound(err, "conexão")
	}
	p := OFPreview{Item: it}
	bills, _ := s.ofBills(it)
	status, rows, _, err := s.ofRows(it, bills)
	if err != nil {
		return p, err
	}
	p.Status, p.Rows = status, rows
	for _, r := range rows {
		switch r.Status {
		case OFNew:
			p.New++
			if r.Kind == finance.Expense {
				p.NewTotal += r.Amount
			}
		case OFRecurrence:
			p.Recurrence++
		case OFDuplicate:
			p.Duplicates++
		default:
			p.Skipped++
		}
	}
	return p, nil
}

// ImportOpenFinance imports one connection now. exclude lists row IDs (OFRow.ID) the user left
// out: they are never imported, now or later (deleting an imported
// transaction has the same effect).
func (s *Service) ImportOpenFinance(id int64, exclude []string) (OFItemSync, error) {
	if s.client() == nil {
		return OFItemSync{}, s.errOFOff()
	}
	it, err := s.st.OpenFinanceItem(id)
	if err != nil {
		return OFItemSync{}, notFound(err, "conexão")
	}
	skip := map[string]bool{}
	for _, e := range exclude {
		skip[e] = true
	}
	r := s.syncItem(it, skip)
	if _, err := s.applyOFBalances(); err != nil && r.Error == "" {
		r.Error = ErrMessage(err)
	}
	if r.Error == "" && (it.SyncedAt.IsZero() || r.Imported >= ofBulkImport || r.newAccount) {
		s.SuggestRecurrences() // best effort: the import itself is done
	}
	if r.Error != "" {
		return r, invalid("%s", r.Error)
	}
	return r, nil
}

// SyncOpenFinance brings the new transactions of every connection.
func (s *Service) SyncOpenFinance() (OFSync, error) {
	if s.client() == nil {
		return OFSync{}, s.errOFOff()
	}
	items, err := s.st.OpenFinanceItems()
	if err != nil {
		return OFSync{}, err
	}
	var out OFSync
	bulk := false
	for _, it := range items {
		r := s.syncItem(it, nil)
		out.Items = append(out.Items, r)
		out.Imported += r.Imported
		bulk = bulk || (r.Error == "" && (it.SyncedAt.IsZero() || r.Imported >= ofBulkImport || r.newAccount))
	}
	if out.CashUpdated, err = s.applyOFBalances(); err != nil {
		return out, err
	}
	if bulk {
		// a history just came in: propose what repeats every month
		if out.Suggested, err = s.SuggestRecurrences(); err != nil {
			return out, err
		}
	}
	return out, nil
}

func (s *Service) syncItem(it db.OpenFinanceItem, exclude map[string]bool) OFItemSync {
	r := OFItemSync{ID: it.ID, Connector: it.Connector, Status: it.Status}
	// a wallet without cards gets the bank's card first, so the purchases
	// below already fall on its faturas
	r.CardCreated = s.ofEnsureCard(it)
	bills, bank := s.ofBills(it)
	status, rows, moves, err := s.ofRows(it, bills)
	var retry time.Time
	if err == nil {
		for i := range rows {
			if exclude[rows[i].ID] && (rows[i].Status == OFNew || rows[i].Status == OFRecurrence) {
				rows[i].Status = OFDiscarded
			}
		}
		r.Status = cmpOr(status, r.Status)
		err = s.saveRows(rows, &r)
		if err == nil {
			// the faturas as the bank closed them: each purchase on its bill,
			// and the bill's total, dates and payment
			if err = s.st.PlaceTransactions(moves); err == nil {
				err = s.st.SaveBankBills(bank)
			}
		}
		if berr := s.readOFBalances(it); berr != nil {
			r.BalanceError = berr.Error()
		} else {
			r.newAccount = s.ofGotAccount(it)
			r.CashLinked = s.ofEnsureCash(it)
		}
		for _, row := range rows {
			if row.keepTrying && (retry.IsZero() || row.Date.Before(retry)) {
				retry = row.Date
			}
		}
	}
	msg := ""
	if err != nil {
		msg = err.Error()
		if v, ok := err.(*ValidationError); ok {
			msg = v.Msg
		}
		r.Error = msg
	}
	if err := s.st.MarkOpenFinanceSync(it.ID, r.Status, msg, s.now(), retry); err != nil && r.Error == "" {
		r.Error = err.Error()
	}
	return r
}

// ofRows fetches the item's transactions not handled before and decides each.
func (s *Service) ofRows(it db.OpenFinanceItem, bills map[string]ofBillInfo) (status string, rows []OFRow, moves []db.TxPlace, err error) {
	ctx := s.st.Context()
	pi, err := s.of.Item(ctx, it.ItemID)
	var he *httpError
	if errors.As(err, &he) && he.status == http.StatusNotFound {
		return "", nil, nil, invalid("%s", OFOrphanMsg)
	}
	if err != nil {
		return "", nil, nil, err
	}
	if pi.ClientUserID != s.of.ClientUserID(s.st.LedgerID()) {
		return "", nil, nil, invalid("%s", OFOrphanMsg)
	}
	from := it.ImportFrom
	if !it.SyncedAt.IsZero() {
		if f := finance.DateOnly(it.SyncedAt.Add(-ofResync).In(s.loc)); f.After(from) {
			from = f
		}
		// back to the oldest purchase a conflict left out, to decide it again
		// (with a margin: a card parcel's date here is not the bank's date)
		if r := it.RetryFrom.AddDate(0, 0, -40); !it.RetryFrom.IsZero() && r.Before(from) {
			from = r
			if !it.ImportFrom.IsZero() && from.Before(it.ImportFrom) {
				from = it.ImportFrom
			}
		}
	}
	// the accounts the connection had at the last sync (their balances)
	known := map[string]bool{}
	for _, b := range it.Balances {
		known[b.ID] = true
	}
	cands, err := s.ofFetch(it, func(a OFAccount) time.Time {
		if ofNewAccount(it, known, a) {
			return it.ImportFrom // a bank added to the connection: its whole history
		}
		since := from
		if !strings.EqualFold(a.Type, "CREDIT") {
			// an account's whole history: the cash of every past month is
			// rebuilt from today's balance back through each movement, so a
			// movement read late (a transfer between own accounts, once
			// only skipped) must come in whatever its date (seen ones are
			// skipped cheaply)
			return it.ImportFrom
		}
		if strings.EqualFold(a.Type, "CREDIT") && len(bills) > 0 {
			// the bank's bills place every purchase on its fatura: read the
			// whole card history, so purchases imported before move too
			return it.ImportFrom
		}
		if strings.EqualFold(a.Type, "CREDIT") {
			// refunds of an IOF come a fatura or two later: look back far
			// enough to undo the IOF (seen transactions are skipped cheaply)
			if back := s.Today().AddDate(0, 0, -ofIOFRefundDays); back.Before(since) {
				since = back
				if !it.ImportFrom.IsZero() && since.Before(it.ImportFrom) {
					since = it.ImportFrom
				}
			}
		}
		return since
	})
	if err != nil {
		return pi.Status, nil, nil, err
	}
	moves = ofPlaceOnBills(cands, bills)
	rows, err = s.decide(cands)
	return pi.Status, rows, moves, err
}

// ofNewAccount: a bank account that appeared in a connection already synced
// (MeuPluggy shares a second bank through the same connection). Known are the
// accounts whose balance the last sync read; with none read yet, nothing is
// taken as new (the first sync reads everything anyway).
func ofNewAccount(it db.OpenFinanceItem, known map[string]bool, a OFAccount) bool {
	return !it.SyncedAt.IsZero() && len(known) > 0 && !strings.EqualFold(a.Type, "CREDIT") && brl(a.Currency) && !known[a.ID]
}

// ofFetch reads the transactions of the item's accounts it imports (the
// card, and the account when turned on), each since its date, and maps them.
func (s *Service) ofFetch(it db.OpenFinanceItem, since func(OFAccount) time.Time) ([]ofCand, error) {
	ctx := s.st.Context()
	accounts, err := s.of.Accounts(ctx, it.ItemID)
	if err != nil {
		return nil, err
	}
	household, err := s.householdNames()
	if err != nil {
		return nil, err
	}
	var cands []ofCand
	for _, a := range accounts {
		if !strings.EqualFold(a.Type, "CREDIT") && !it.BankEnabled {
			continue // cards only: the account is the user's choice
		}
		txs, err := s.of.Transactions(ctx, a.ID, since(a))
		if err != nil {
			return nil, err
		}
		for _, t := range txs {
			cands = append(cands, s.ofCandidate(a, t, it.ImportFrom, household))
		}
	}
	ofPairCreditPix(cands)
	ofPairRefunds(cands)
	return cands, nil
}

// ofCand is a Pluggy transaction mapped to the app.
type ofCand struct {
	ext    string // external id ("pluggy:<id>")
	skip   string // why it is handled without importing (marked seen)
	ignore bool   // not handled now (pending, before importFrom): may come back
	tx     TxIn
	// card installment: parcel n of total (0 = à vista)
	n, total int
	category string // Pluggy's category, for a first guess
	card     bool
	// at: the exact moment of the purchase, when Pluggy tells it (zero =
	// only the day: a date sent as midnight UTC)
	at time.Time
	// iofRefund: a card credit giving back an IOF (a card benefit); it
	// deletes the IOF it refunds, retroactively, once (ofIOFRefundKey).
	iofRefund bool
	// refundOf: a card credit refunding a charge of the same value on the
	// same bill (ofPairRefunds): the bank id of that charge, which does not
	// count; deleted if imported before, once (ofRefundKey).
	refundOf string
	// transfer: money between the person's own accounts (isOwnTransfer). It
	// comes in as "Entre contas suas": it moves the cash (from or to an
	// account outside it) but is neither income nor spending, and both sides
	// of a transfer between two connected accounts cancel out. Transfers
	// skipped before this rule are read again once (ofTransferKey).
	transfer bool
	// person: on the account, the other side is a person (CPF), or looks
	// like one: a utility category from the bank is then a mistake.
	person bool
	// topUp: money the card put on the account to pay a Pix on credit.
	topUp bool
	// bill: the bank's bill (fatura) of a card transaction, when it tells;
	// billDue: that bill's due date, once the bill is known
	bill    string
	billDue time.Time
}

func (s *Service) ofCandidate(a OFAccount, t OFTransaction, importFrom time.Time, household []string) ofCand {
	c := ofCand{ext: ofExternalPrefix + t.ID, category: t.Category}
	date := ofDate(t.Date, s.loc)
	c.at = ofMoment(t.Date)
	credit := strings.EqualFold(a.Type, "CREDIT")
	c.card = credit
	if credit && t.CreditCardMetadata != nil {
		c.bill = t.CreditCardMetadata.BillID
		if d := ofDate(t.CreditCardMetadata.PurchaseDate, s.loc); !d.IsZero() {
			date, c.at = d, ofMoment(t.CreditCardMetadata.PurchaseDate)
		}
		if m := t.CreditCardMetadata; m.TotalInstallments > 1 && m.InstallmentNumber > 0 {
			c.n, c.total = m.InstallmentNumber, m.TotalInstallments
			c.at = time.Time{} // a parcel is billed on a day, not at the purchase's moment
			// parcel n is dated n-1 months after the purchase, as the app's own parcels
			date = addMonths(date, c.n-1)
		}
	}
	// a card purchase on the open fatura is PENDING until the bill closes: it
	// is a real purchase, so it comes in now (the same id stays when it posts,
	// so it is not imported twice). On the account, pending means blocked or
	// scheduled money: it waits until it posts.
	posted := strings.EqualFold(t.Status, "POSTED") || (credit && strings.EqualFold(t.Status, "PENDING"))
	if t.ID == "" || date.IsZero() || (!importFrom.IsZero() && date.Before(importFrom)) || !posted {
		c.ignore = true
		return c
	}
	v := t.Amount
	if t.AmountInAccount != nil && t.Currency != "" && !strings.EqualFold(t.Currency, cmpOr(a.Currency, "BRL")) {
		v = *t.AmountInAccount
	}
	cents := int64(math.Round(math.Abs(v) * 100))
	desc := strings.Join(strings.Fields(t.Description), " ")
	c.tx = TxIn{Date: date, Amount: cents, Description: desc, Source: SourceOpenFinance}
	if c.n > 0 && !ofHasParcel(desc, c.n, c.total) { // some banks already write "3/10"
		c.tx.Description = fmt.Sprintf("%s %d/%d", desc, c.n, c.total)
	}
	switch {
	case cents == 0:
		c.skip = "valor zero"
	case credit:
		// card: positive = a purchase; negative = the bill payment or a refund
		if v < 0 {
			c.skip = "pagamento ou estorno no cartão"
			c.tx.Kind = finance.Income
			if isIOF(desc) {
				c.skip, c.iofRefund = "estorno de IOF", true
			}
			return c
		}
		c.tx.Kind, c.tx.Payment = finance.Expense, finance.Credit
		if isCarriedBalance(desc) {
			c.skip = "saldo de fatura anterior (as compras dela já entraram uma a uma)"
		}
	default:
		out := strings.EqualFold(t.Type, "DEBIT") || (t.Type == "" && v < 0)
		c.tx.Kind = finance.Income
		if out {
			c.tx.Kind, c.tx.Payment = finance.Expense, finance.Debit
			if t.PaymentData != nil {
				switch strings.ToUpper(t.PaymentData.PaymentMethod) {
				case "PIX":
					c.tx.Payment = finance.Pix
				case "BOLETO":
					c.tx.Payment = finance.Boleto
				}
			}
			if c.tx.Payment == finance.Debit && strings.Contains(fold(desc), "pix") {
				c.tx.Payment = finance.Pix
			}
		}
		switch {
		case isInvestment(t.Category, desc):
			c.skip = "aplicação ou resgate de investimento (o dinheiro continua seu)"
		case isHouseholdTransfer(t, desc, out, household):
			c.skip = "transferência com pessoa da casa (a renda dela já entra nas receitas)"
		case isOwnTransfer(a, t, desc, out):
			c.transfer = true
		case out && isBillPayment(t.Category, desc):
			c.skip = "pagamento da fatura (as compras do cartão entram uma a uma)"
		case !out && isCardTopUp(desc):
			c.topUp = true
			c.skip = "Pix no crédito: o cartão pôs o dinheiro na conta (a compra entra pelo cartão)"
		}
		c.person = ofIsPerson(t, desc, out)
	}
	return c
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// ofDate reads a Pluggy date (ISO 8601) as the calendar day in loc.
// ofMoment is the exact moment in v, or zero when v holds only a day (a bare
// date, or midnight UTC: how Pluggy sends a calendar date).
func ofMoment(v string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return time.Time{}
	}
	if u := t.UTC(); u.Hour() == 0 && u.Minute() == 0 && u.Second() == 0 && u.Nanosecond() == 0 {
		return time.Time{}
	}
	return t.UTC()
}

func ofDate(v string, loc *time.Location) time.Time {
	if v == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
		// Pluggy sends a calendar date as midnight UTC ("2026-12-02T00:00:00Z");
		// in São Paulo that is 21h the day before, which would move a purchase
		// on the closing day into the previous fatura
		if u := t.UTC(); u.Hour() == 0 && u.Minute() == 0 && u.Second() == 0 && u.Nanosecond() == 0 {
			return finance.DateOnly(u)
		}
		return finance.DateOnly(t.In(loc))
	}
	if t, err := time.Parse("2006-01-02", v); err == nil {
		return t
	}
	return time.Time{}
}

// isBillPayment: paying the card bill from the account. The card's own
// purchases are imported one by one, so the payment would count twice.
func isBillPayment(category, desc string) bool {
	c, d := fold(category), fold(desc)
	if strings.Contains(c, "credit card payment") || strings.Contains(c, "pagamento de cartao") {
		return true
	}
	return strings.Contains(d, "fatura") && (strings.Contains(d, "pag") || strings.Contains(d, "pgto") || strings.Contains(d, "cartao"))
}

// isOwnTransfer: money moved between the user's own accounts is neither
// income nor spending: Pluggy says so, payer and receiver have the same
// CPF/CNPJ, or the other side carries the account holder's full name (their
// own MEI, "53.847.782 FULANO DE TAL").
func isOwnTransfer(a OFAccount, t OFTransaction, desc string, out bool) bool {
	c := fold(t.Category)
	if strings.Contains(c, "same person") || strings.Contains(c, "same ownership") ||
		strings.Contains(c, "mesma titularidade") || strings.Contains(fold(desc), "mesma titularidade") {
		return true
	}
	other := ""
	if p := t.PaymentData; p != nil {
		if d := p.Payer.doc(); d != "" && d == p.Receiver.doc() {
			return true
		}
		if out && p.Receiver != nil {
			other = p.Receiver.Name
		} else if !out && p.Payer != nil {
			other = p.Payer.Name
		}
	}
	owner := fold(a.Owner)
	if len(strings.Fields(owner)) < 2 { // a full name, not just "Ana"
		return false
	}
	if _, after, ok := strings.Cut(desc, "|"); ok {
		other += " | " + after
	} else {
		// the name inside the bank's own text ("PIX ENVIADO - DES Maria Souza 09/10")
		other += " | " + desc
	}
	return strings.Contains(fold(other), owner) || hasWords(other, ofShortName(owner))
}

// ofShortName is the first and last of a full name: banks often write the
// holder as "Maria Souza" for "Maria Exemplo Souza".
func ofShortName(owner string) string {
	f := strings.Fields(owner)
	return f[0] + " " + f[len(f)-1]
}

// hasWords reports whether text holds the words of phrase in a row, whole.
func hasWords(text, phrase string) bool {
	split := func(s string) string {
		return " " + strings.Join(strings.FieldsFunc(fold(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }), " ") + " "
	}
	return strings.Contains(split(text), split(phrase))
}

var reInvestment = regexp.MustCompile(`^(aplicacao|resgate|investimento|compra|venda)( (em|de|do|da|no|na))? (rdb|cdb|lci|lca|lc|cri|cra|poupanca|tesouro|fundo|fundos|investimento|investimentos|acoes|criptomoedas?|cripto|bitcoin)\b`)

// isInvestment: moving money into or out of an investment changes where it
// is, not how much was earned or spent.
func isInvestment(category, desc string) bool {
	c := fold(category)
	if strings.Contains(c, "investment") || strings.Contains(c, "fixed income") || strings.Contains(c, "variable income") {
		return true
	}
	return reInvestment.MatchString(fold(desc))
}

// pluggyCategories maps Pluggy's categories to the default categories, for
// purchases from merchants the wallet has no history with. Only categories
// that exist in the wallet are used.
var pluggyCategories = map[string]string{
	// food is split like Pluggy's: groceries, eating out and delivery (a
	// wallet without these categories falls back to Alimentação)
	"groceries": "Mercado", "supermarkets": "Mercado", "bakery": "Mercado",
	"eating out": "Comer fora", "restaurants": "Comer fora", "bars": "Comer fora",
	"food delivery":         "Delivery",
	"taxi and ride-hailing": "Transporte", "gas stations": "Transporte", "parking": "Transporte", "vehicle maintenance": "Transporte",
	"public transportation": "Transporte", "tolls": "Transporte", "transportation": "Transporte", "vehicle insurance": "Transporte",
	"pharmacy": "Saúde", "optometry": "Saúde", "hospital clinics and labs": "Saúde", "dentist": "Saúde", "health insurance": "Saúde",
	"gyms and fitness centers": "Saúde", "wellness and fitness": "Saúde", "health": "Saúde",
	"housing": "Moradia", "houseware": "Moradia", "rent": "Moradia", "home improvement": "Moradia",
	"electricity": "Luz", "gas": "Gás", "water": "Moradia", "internet": "Internet", "telecommunications": "Internet",
	"cinema, theater and concerts": "Lazer", "leisure": "Lazer", "travel": "Lazer", "tourism": "Lazer", "lodging": "Lazer",
	"airport and airlines": "Lazer", "entertainment": "Lazer", "gaming": "Lazer",
	"digital services": "Assinaturas", "video streaming": "Assinaturas", "music streaming": "Assinaturas", "mobile": "Assinaturas",
	"clothing": "Compras", "shopping": "Compras", "electronics": "Compras", "online shopping": "Compras", "pet supplies and vet": "Compras",
	"bookstore": "Educação", "education": "Educação", "school": "Educação", "university": "Educação", "online courses": "Educação",
	"taxes": "Impostos/Taxas", "tax on financial operations": "Impostos/Taxas", "account fees": "Impostos/Taxas",
	"bank fees": "Impostos/Taxas", "interests charged": "Impostos/Taxas", "late payment and overdraft costs": "Impostos/Taxas",
	"salary": "Salário",
}

// pluggyFallback is the category to use when the wallet doesn't have the
// mapped one (the food split is newer than many wallets).
var pluggyFallback = map[string]string{"Mercado": "Alimentação", "Comer fora": "Alimentação", "Delivery": "Alimentação"}

// pluggyCategory is the wallet category for a Pluggy category, if both exist.
func (s *Service) pluggyCategory(kind finance.Kind, category string) (db.Category, bool) {
	name, ok := pluggyCategories[fold(category)]
	if !ok {
		return db.Category{}, false
	}
	if c, ok, err := s.findCategory(kind, name); err == nil && ok {
		return c, true
	}
	if fb, ok := pluggyFallback[name]; ok {
		c, ok, err := s.findCategory(kind, fb)
		return c, ok && err == nil
	}
	return db.Category{}, false
}

// ofWindow is how far apart (days) a bank date and the date already in the
// app may be and still be the same transaction.
const ofWindow = 3

// decide turns the candidates not handled before into rows. Against what is
// already in the app (anything not imported from Open Finance):
//   - a card parcel n/total matches the parcel n of total with the same value
//     (±5 centavos), whatever its date: statements date parcels differently;
//   - else the same kind and value, ±3 days, both on credit or both not;
//   - else a projected recurrence occurrence of the same kind, ±7 days and
//     value within 10% becomes its confirmation (recurrence's category and
//     description, the bank's value and date);
//   - a card purchase in a month whose fatura was entered as one total
//     ("Fatura cartão" on credit, no card) would count twice: not imported,
//     and decided again on the next sync.
func (s *Service) decide(cands []ofCand) ([]OFRow, error) {
	var ids []string
	for _, c := range cands {
		if !c.ignore {
			ids = append(ids, c.ext)
			if c.iofRefund {
				ids = append(ids, ofIOFRefundKey(c.ext))
			}
			if c.refundOf != "" {
				ids = append(ids, ofRefundKey(c.ext))
			}
			if c.transfer {
				ids = append(ids, ofTransferKey(c.ext))
			}
		}
	}
	seen, err := s.st.OpenFinanceSeen(ids)
	if err != nil {
		return nil, err
	}
	var todo []ofCand
	var lo, hi time.Time
	for _, c := range cands {
		key := c.ext
		if c.iofRefund { // seen as a skipped credit before: still to apply
			key = ofIOFRefundKey(c.ext)
		}
		if c.refundOf != "" {
			key = ofRefundKey(c.ext)
		}
		if c.transfer {
			key = ofTransferKey(c.ext)
		}
		if c.ignore || seen[key] {
			continue
		}
		seen[key] = true // the same id twice in one answer
		todo = append(todo, c)
		if lo.IsZero() || c.tx.Date.Before(lo) {
			lo = c.tx.Date
		}
		if c.tx.Date.After(hi) {
			hi = c.tx.Date
		}
	}
	if len(todo) == 0 {
		return nil, nil
	}
	// wide enough for faturas due ~45 days after a purchase and for parcels
	// the app dated differently
	from, to := finance.MonthOf(lo.AddDate(0, 0, -ofIOFRefundDays)), finance.MonthOf(hi.AddDate(0, 0, 60))
	if to-from > 12*10 {
		from = to - 12*10
	}
	existing, _, err := s.st.Entries(from, to)
	if err != nil {
		return nil, err
	}
	mine, err := s.st.TxIDsBySource(SourceOpenFinance, from.First(), to.Last())
	if err != nil {
		return nil, err
	}
	guess, err := s.categoryGuesser()
	if err != nil {
		return nil, err
	}
	// the card the purchases go on: a fatura total naming another bank
	// ("Fatura Bradesco") is another card's bill and no conflict
	card, hasCard, err := s.chargeCard(0)
	if err != nil {
		return nil, err
	}
	// an app transaction already judged the twin of a bank transaction (in
	// an earlier sync) is not the twin of another one
	used, err := s.st.OpenFinanceClaimed()
	if err != nil {
		return nil, err
	}
	// the imported charges that a refund on the same bill cancels
	var refundOf []string
	for _, c := range todo {
		if c.refundOf != "" {
			refundOf = append(refundOf, c.refundOf)
		}
	}
	refunded, err := s.st.TxIDsByExternal(refundOf)
	if err != nil {
		return nil, err
	}
	var transfers []string
	for _, c := range todo {
		if c.transfer {
			transfers = append(transfers, c.ext)
		}
	}
	imported, err := s.st.TxIDsByExternal(transfers)
	if err != nil {
		return nil, err
	}
	usedOcc := map[string]bool{}
	recs, err := s.st.Recurrences()
	if err != nil {
		return nil, err
	}
	fixed := ofFixedCategories(recs)
	// real entries already in the app (not from Open Finance) by kind,
	// category and month: a fixed bill or income already entered that month
	entered := map[string]finance.Entry{}
	for _, e := range existing {
		if e.Projected || e.StatementRest || e.ID == 0 || mine[e.ID] || e.Transfer() {
			continue
		}
		entered[ofMonthKey(e.Kind, e.CategoryID, finance.MonthOf(e.Date))] = e
	}
	var rows []OFRow
	for _, c := range todo {
		r := OFRow{ID: c.ext, Card: c.card, Date: c.tx.Date, Description: c.tx.Description, Amount: c.tx.Amount, Kind: c.tx.Kind, Payment: c.tx.Payment}
		if c.refundOf != "" {
			// the charge it refunds does not count: if it came in before,
			// it leaves now (only a row imported from the bank, never one
			// entered by hand)
			r.Status, r.Note, r.applyKey = OFSkipped, c.skip, ofRefundKey(c.ext)
			if id, ok := refunded[c.refundOf]; ok && !used[id] {
				used[id] = true
				r.deleteID, r.refund = id, true
			}
			rows = append(rows, r)
			continue
		}
		if c.transfer {
			r.applyKey = ofTransferKey(c.ext)
			if _, ok := imported[c.ext]; ok {
				// imported before this rule (as income or spending): not twice
				r.Status, r.Note = OFSkipped, "transferência entre contas suas, já no app"
				rows = append(rows, r)
				continue
			}
			ref := CategoryRef{Name: finance.TransferCategory, Create: true}
			if cat, ok, err := s.findCategory(c.tx.Kind, finance.TransferCategory); err == nil && ok {
				ref = CategoryRef{ID: cat.ID}
			}
			in := c.tx
			in.Category, r.Category = ref, finance.TransferCategory
			row, err := s.txInput(in)
			if err != nil {
				return nil, err
			}
			row.ExternalID, row.OccurredAt = c.ext, c.at
			r.Status, r.row = OFNew, row
			r.Note = "transferência entre contas suas: mexe no caixa, não é receita nem gasto"
			rows = append(rows, r)
			continue
		}
		if c.iofRefund {
			r.Status = OFSkipped
			if e, ok := ofRefundedIOF(existing, c.tx, used); ok {
				used[e.ID] = true
				r.deleteID, r.applyKey = e.ID, ofIOFRefundKey(c.ext)
				r.Note = "estorno do IOF de " + e.Date.Format("02/01/2006") + " (" + finance.BRL(e.Amount) + "): o IOF sai do cartão"
			} else {
				// the IOF may be entered later (a statement): its key stays
				// unseen, so the next syncs (within the look-back) try again
				r.Note = "estorno de IOF sem IOF de mesmo valor lançado antes"
			}
			rows = append(rows, r)
			continue
		}
		if c.skip != "" {
			r.Status, r.Note = OFSkipped, c.skip
			rows = append(rows, r)
			continue
		}
		if e, ok := ofSameTx(existing, c, used, mine); ok {
			used[e.ID] = true
			r.matchID = e.ID
			r.Status, r.Note = OFDuplicate, "já lançado em "+e.Date.Format("02/01/2006")+" ("+e.Category+cmpPrefix(" · ", e.Description)+")"
			rows = append(rows, r)
			continue
		}
		if c.tx.Payment == finance.Credit {
			if e, ok := ofLooseBill(existing, c.tx.Date, card, hasCard); ok {
				r.Status, r.Note, r.keepTrying = OFDuplicate, "a fatura deste mês já está lançada como valor total ("+finance.BRL(e.Amount)+" em "+e.Date.Format("02/01")+"): apague o total para importar as compras", true
				rows = append(rows, r)
				continue
			}
		}
		// on the account, a fixed bill or income (a category with a recurrence:
		// Luz, Gás, Condomínio, salário…) already entered that month is the
		// same one, whatever its value: estimates rarely match the bill
		cat, catName := s.ofCategory(c, guess, recs)
		if !c.card && cat.ID != 0 {
			if rec, ok := fixed[ofCatKey(c.tx.Kind, cat.ID)]; ok {
				if e, ok := entered[ofMonthKey(c.tx.Kind, cat.ID, finance.MonthOf(c.tx.Date))]; ok {
					r.Status, r.Category = OFDuplicate, catName
					r.Note = catName + " de " + finance.MonthOf(c.tx.Date).Label() + " já está lançado (" + finance.BRL(e.Amount) + ", " + e.Description + "; recorrência " + rec.Description + ")"
					rows = append(rows, r)
					continue
				}
			}
		}
		if e, ok := ofOccurrence(existing, c.tx, usedOcc, cat.ID); ok {
			rec, err := s.Recurrence(e.RecurrenceID)
			if err != nil {
				return nil, err
			}
			usedOcc[occKey(e)] = true
			pay := c.tx.Payment
			if pay == "" || rec.Kind == finance.Income {
				pay = rec.Payment
			}
			row := db.TxInput{Kind: rec.Kind, Date: c.tx.Date, Amount: c.tx.Amount, CategoryID: rec.CategoryID, Description: rec.Description,
				RecurrenceID: rec.ID, OccMonth: e.OccMonth, DebtID: rec.DebtID, Source: SourceOpenFinance,
				Payment: pay, Fixed: rec.Kind == finance.Expense, ExternalID: c.ext, OccurredAt: c.at}.Charge(s.cardOf(rec.CardID, pay))
			r.Status, r.Category, r.row = OFRecurrence, e.Category, row
			r.Note = "confirma " + rec.Description + " de " + e.Date.Format("01/2006")
			r.Description = rec.Description
			rows = append(rows, r)
			continue
		}
		// category: what the user taught (a correction) always wins; then
		// Pluggy's category, usually sharper than history; then the latest
		// purchase with the same description; else Outros
		in := c.tx
		in.Category, r.Category = cat, catName
		row, err := s.txInput(in)
		if err != nil {
			return nil, err
		}
		if !c.billDue.IsZero() && row.CardID != 0 {
			row.CashDate = c.billDue // the bank's due date, not the card's usual day
		}
		row.ExternalID, row.OccurredAt = c.ext, c.at
		if c.total > 0 { // the budget counts a parcelled purchase once, on parcel 1
			row.InstallmentN, row.InstallmentOf = c.n, c.total
		}
		r.Status, r.row = OFNew, row
		rows = append(rows, r)
	}
	return rows, nil
}

func cmpPrefix(sep, v string) string {
	if v == "" {
		return ""
	}
	return sep + v
}

func occKey(e finance.Entry) string { return fmt.Sprint(e.RecurrenceID, "/", e.OccMonth) }

// ofSameMerchantWindow: the bank's purchase date and the date on the fatura
// (or typed by hand) can be several days apart (a cleaning service charged
// 4 days after it was booked); with the same merchant, that is still the same
// purchase.
const ofSameMerchantWindow = 7

// ofSameTx finds the transaction already in the app that c repeats: the same
// parcel, or the same kind and value (credit or not) at most ofWindow days
// apart — ofSameMerchantWindow for the same merchant. Among several (a R$ 28
// parking almost every day), the closest date wins, so each one keeps its own
// twin. When both know the exact moment, it decides alone: the same pizza
// bought twice 20 minutes apart is two purchases, and the same moment is the
// same purchase even if the bank changed its id (then also against what an
// earlier sync imported).
func ofSameTx(existing []finance.Entry, c ofCand, used, mine map[int64]bool) (finance.Entry, bool) {
	merchant := firstWord(descKey(ofMerchant(c.tx.Description)))
	var best finance.Entry
	bestDays := -1.0
	for _, e := range existing {
		if used[e.ID] || e.Projected || e.StatementRest || e.ID == 0 || e.Kind != c.tx.Kind || e.Transfer() {
			continue
		}
		if !c.at.IsZero() && !e.OccurredAt.IsZero() {
			if e.Amount == c.tx.Amount && ofSameMoment(c.at, e.OccurredAt) {
				return e, true
			}
			continue
		}
		if mine[e.ID] {
			continue
		}
		if c.total > 0 {
			if e.InstallmentOf == c.total && e.InstallmentN == c.n && abs64(e.Amount-c.tx.Amount) <= 5 {
				return e, true
			}
			continue
		}
		if e.Amount != c.tx.Amount || (e.Payment == finance.Credit) != (c.tx.Payment == finance.Credit) {
			continue
		}
		days := math.Abs(e.Date.Sub(c.tx.Date).Hours() / 24)
		window := float64(ofWindow)
		if merchant != "" && firstWord(descKey(e.Description)) == merchant {
			window = ofSameMerchantWindow
		}
		if days <= window && (bestDays < 0 || days < bestDays) {
			best, bestDays = e, days
		}
	}
	return best, bestDays >= 0
}

// ofSameMoment: the bank's timestamps of one purchase, to the minute.
func ofSameMoment(a, b time.Time) bool {
	return a.Truncate(time.Minute).Equal(b.Truncate(time.Minute))
}

// ofLooseBill finds a whole fatura of this card entered as one expense (no
// card) due in the 50 days after a purchase. With a card known, a total
// naming another bank ("Fatura Bradesco") is not this card's bill.
func ofLooseBill(existing []finance.Entry, purchase time.Time, card finance.CreditCard, hasCard bool) (finance.Entry, bool) {
	for _, e := range existing {
		if e.Projected || e.StatementRest || e.Kind != finance.Expense || e.CardID != 0 || !isBillTotal(e.Category) {
			continue
		}
		if hasCard && !billOfCard(e.Description, card) {
			continue
		}
		if days := e.Date.Sub(purchase).Hours() / 24; days >= 0 && days <= 50 {
			return e, true
		}
	}
	return finance.Entry{}, false
}

// ofOccurrence finds the projected recurrence occurrence a bank transaction
// pays: same kind, ±7 days and value within 10%; or, when the transaction's
// category is the recurrence's (categoryID != 0), the occurrence of the same
// month whatever the value (a bill that varies: luz, gás).
func ofOccurrence(existing []finance.Entry, in TxIn, used map[string]bool, categoryID int64) (finance.Entry, bool) {
	for _, e := range existing {
		if !e.Projected || e.Forecast || e.RecurrenceID == 0 || e.Kind != in.Kind || used[occKey(e)] {
			continue
		}
		if categoryID != 0 && e.CategoryID == categoryID && finance.MonthOf(e.Date) == finance.MonthOf(in.Date) {
			return e, true
		}
		if days := e.Date.Sub(in.Date).Hours() / 24; days < -7 || days > 7 {
			continue
		}
		if abs64(e.Amount-in.Amount)*10 <= e.Amount {
			return e, true
		}
	}
	return finance.Entry{}, false
}

func ofCatKey(kind finance.Kind, categoryID int64) string { return fmt.Sprint(kind, "/", categoryID) }

func ofMonthKey(kind finance.Kind, categoryID int64, m finance.Month) string {
	return fmt.Sprint(kind, "/", categoryID, "/", m)
}

// ofFixedCategories maps each category with an active recurrence (a fixed
// bill or income) to that recurrence.
func ofFixedCategories(recs []finance.Recurrence) map[string]finance.Recurrence {
	out := map[string]finance.Recurrence{}
	for _, r := range recs {
		if r.Active && !r.Pending {
			out[ofCatKey(r.Kind, r.CategoryID)] = r
		}
	}
	return out
}

// ofMerchant is the other side of a bank transaction: "Transferência
// enviada pelo Pix|COPEL DISTRIBUICAO S.A." → "COPEL DISTRIBUICAO S.A.".
// Card purchases have no "|" and are the merchant already.
func ofMerchant(desc string) string {
	if _, after, ok := strings.Cut(desc, "|"); ok && strings.TrimSpace(after) != "" {
		return strings.TrimSpace(after)
	}
	return desc
}

// genericWords never identify a recurrence by themselves.
var genericWords = map[string]bool{"salario": true, "pagamento": true, "transferencia": true, "conta": true, "fatura": true,
	"mensal": true, "ajuda": true, "custo": true, "liquido": true, "energia": true, "eletrica": true, "honorarios": true}

// ofCategory picks the category of a transaction being imported: what the
// user taught for the merchant (a correction) wins; then, on the account, a
// recurrence whose name the other side carries ("Tractian Tecnologia" →
// TRACTIAN · Salário); then Pluggy's category; then the latest entry with the
// same merchant; else Outros.
func (s *Service) ofCategory(c ofCand, guess func(string) (catGuess, bool), recs []finance.Recurrence) (CategoryRef, string) {
	merchant := ofMerchant(c.tx.Description)
	g, guessed := guess(merchant)
	guessed = guessed && c.tx.Kind == finance.Expense
	if guessed && strings.HasPrefix(g.From, "memória:") {
		return CategoryRef{ID: g.ID}, g.Name
	}
	if !c.card {
		other := " " + descKey(merchant) + " "
		for _, r := range recs {
			if !r.Active || r.Pending || r.Kind != c.tx.Kind {
				continue
			}
			for _, w := range strings.Fields(descKey(r.Description + " " + r.Category)) {
				if len(w) >= 4 && !genericWords[w] && strings.Contains(other, " "+w+" ") {
					return CategoryRef{ID: r.CategoryID}, r.Category
				}
			}
		}
	}
	if c.tx.Kind == finance.Income && isSalary(c.tx.Description, c.category) {
		if cat, ok, err := s.findCategory(finance.Income, "Salário"); err == nil && ok {
			return CategoryRef{ID: cat.ID}, cat.Name
		}
		return CategoryRef{Name: "Salário", Create: true}, "Salário"
	}
	if pc, ok := s.pluggyCategory(c.tx.Kind, c.category); ok && !(c.person && utilityCategories[fold(c.category)]) {
		return CategoryRef{ID: pc.ID}, pc.Name
	}
	if guessed {
		return CategoryRef{ID: g.ID}, g.Name
	}
	return CategoryRef{Name: "Outros", Create: true}, "Outros"
}

func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// saveRows saves the new rows and marks every decided id as seen (but the
// conflicts, decided again next time), in one SQL transaction.
func (s *Service) saveRows(rows []OFRow, r *OFItemSync) error {
	var ins []db.TxInput
	var seen []db.OFSeen
	var del []int64
	for _, row := range rows {
		if row.deleteID != 0 {
			del = append(del, row.deleteID)
			if row.refund {
				r.Refunded++
			} else {
				r.IOFRefunded++
			}
		}
		if row.applyKey != "" {
			seen = append(seen, db.OFSeen{ID: row.applyKey})
		}
		switch row.Status {
		case OFNew, OFRecurrence:
			ins = append(ins, row.row)
			if row.Status == OFRecurrence {
				r.Recurrence++
			}
		case OFDuplicate:
			r.Duplicates++
		case OFDiscarded:
			r.Discarded++
		default:
			r.Skipped++
		}
		if !row.keepTrying {
			seen = append(seen, db.OFSeen{ID: row.ID, Entry: row.matchID})
		}
	}
	if len(seen) == 0 && len(ins) == 0 {
		return nil
	}
	if _, err := s.st.SaveOpenFinanceSync(ins, seen, del); err != nil {
		return err
	}
	r.Imported = len(ins)
	return nil
}

// ---------- background sync ----------

// SyncAllOpenFinance syncs every ledger with connections (the daily job).
func (a *App) SyncAllOpenFinance(ctx context.Context) (ledgers, imported int, err error) {
	if a.Sealer == nil {
		return 0, 0, nil
	}
	ids, err := a.db.OpenFinanceLedgers(ctx)
	if err != nil {
		return 0, 0, err
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return ledgers, imported, ctx.Err()
		}
		st := a.db.Ledger(id).WithContext(ctx)
		creds, ok, cerr := st.OpenFinanceCredentials()
		if cerr != nil {
			err = errors.Join(err, fmt.Errorf("carteira %d: %w", id, cerr))
			continue
		}
		if !ok {
			continue
		}
		// the person who saved the credentials must still have the module
		if u, uerr := a.db.User(ctx, creds.CreatedBy); uerr != nil || !u.OpenFinance || u.Suspended {
			continue
		}
		svc := New(st, a.loc).withClock(a.now).withFX(a.FX).withOF(true, a.openFinanceClient, a.Sealer).withMembers(a.memberNames(ctx, id))
		res, serr := svc.SyncOpenFinance()
		if serr != nil { // keep going: one ledger must not stop the others
			err = errors.Join(err, fmt.Errorf("carteira %d: %w", id, serr))
			continue
		}
		ledgers++
		imported += res.Imported
	}
	return ledgers, imported, err
}

// KeepOpenFinanceSynced runs SyncAllOpenFinance a few minutes after start and
// then every 3 hours: new card purchases (open fatura included) show up the
// same day the bank shares them.
func (a *App) KeepOpenFinanceSynced(ctx context.Context, logf func(string, ...any)) {
	wait := 5 * time.Minute
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = ofSyncEvery
		if n, imp, err := a.SyncAllOpenFinance(ctx); err != nil && ctx.Err() == nil {
			logf("Open Finance: %v", err)
		} else if imp > 0 {
			logf("Open Finance: %d carteira(s), %d lançamento(s) importado(s)", n, imp)
		}
	}
}

// ---------- IOF refunds ----------

// ofIOFRefundDays is how far back an IOF refund looks for the IOF it gives back.
const ofIOFRefundDays = 180

// ofTransferKey marks a transfer between own accounts as brought in as
// "Entre contas suas" (before that rule, such transfers were only skipped).
func ofTransferKey(ext string) string { return "entre-contas:" + ext }

// ofIOFRefundKey marks an IOF refund as applied (its IOF deleted).
func ofIOFRefundKey(ext string) string { return "iof-estorno:" + ext }

// isIOF reports whether a description names an IOF charge.
func isIOF(desc string) bool {
	for _, w := range strings.FieldsFunc(fold(desc), func(r rune) bool { return !unicode.IsLetter(r) }) {
		if w == "iof" {
			return true
		}
	}
	return false
}

// ofIOFRefundAfter is how far after its refund the IOF may be dated: the
// card gives it back at once ("IOF de volta de …"), and the IOF itself is
// often dated a day later (its posting, or the statement's date).
const ofIOFRefundAfter = 7 * 24 * time.Hour

// ofRefundedIOF finds the IOF a refund gives back: an IOF on the card with
// the same value (±1 centavo), at most ofIOFRefundDays before the refund or
// ofIOFRefundAfter after it; the closest one wins.
func ofRefundedIOF(existing []finance.Entry, refund TxIn, used map[int64]bool) (finance.Entry, bool) {
	var best finance.Entry
	found := false
	for _, e := range existing {
		if e.ID == 0 || e.Projected || used[e.ID] || e.Kind != finance.Expense || e.Payment != finance.Credit || !isIOF(e.Description) {
			continue
		}
		gap := refund.Date.Sub(e.Date) // > 0: the IOF came before
		if abs64(e.Amount-refund.Amount) > 1 || gap > ofIOFRefundDays*24*time.Hour || gap < -ofIOFRefundAfter {
			continue
		}
		if !found || absDur(gap) < absDur(refund.Date.Sub(best.Date)) {
			best, found = e, true
		}
	}
	return best, found
}

func absDur(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}
