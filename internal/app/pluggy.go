package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// OpenFinance is a bank-data aggregator (Pluggy) reached with the
// instance's credentials. Items (bank connections) are created by the user in
// the provider's widget; the app only reads them.
type OpenFinance interface {
	// ClientUserID is the opaque id of a ledger at the provider: the widget
	// tags the items it creates with it, which proves an item is this
	// ledger's.
	ClientUserID(ledgerID int64) string
	// Verify checks the credentials (an authentication round trip).
	Verify(ctx context.Context) error
	ConnectToken(ctx context.Context, clientUserID, itemID string) (string, error)
	Item(ctx context.Context, itemID string) (OFItem, error)
	Accounts(ctx context.Context, itemID string) ([]OFAccount, error)
	// Investments lists the item's investments (CDB, caixinhas, funds...).
	Investments(ctx context.Context, itemID string) ([]OFInvestment, error)
	Transactions(ctx context.Context, accountID string, from time.Time) ([]OFTransaction, error)
	DeleteItem(ctx context.Context, itemID string) error
}

type OFItem struct {
	ID           string `json:"id"`
	Status       string `json:"status"` // UPDATED, UPDATING, LOGIN_ERROR, OUTDATED, WAITING_USER_INPUT
	ClientUserID string `json:"clientUserId"`
	Connector    struct {
		Name string `json:"name"`
	} `json:"connector"`
}

type OFAccount struct {
	ID       string  `json:"id"`
	Type     string  `json:"type"` // BANK | CREDIT
	Name     string  `json:"name"`
	Currency string  `json:"currencyCode"`
	Owner    string  `json:"owner"`   // account holder's name
	Subtype  string  `json:"subtype"` // CHECKING_ACCOUNT | SAVINGS_ACCOUNT | CREDIT_CARD
	Number   string  `json:"number"`
	Balance  float64 `json:"balance"`
	// CreditData comes with credit cards: when the bill closes and is due.
	CreditData *OFCreditData `json:"creditData"`
}

// OFCreditData is what Pluggy tells about a credit card account.
type OFCreditData struct {
	BalanceCloseDate string  `json:"balanceCloseDate"` // ISO 8601; "" = unknown
	BalanceDueDate   string  `json:"balanceDueDate"`
	CreditLimit      float64 `json:"creditLimit"`
}

type OFInvestment struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	Type     string  `json:"type"`    // FIXED_INCOME, MUTUAL_FUND, EQUITY...
	Subtype  string  `json:"subtype"` // CDB, LCI...
	Status   string  `json:"status"`  // ACTIVE | PENDING | TOTAL_WITHDRAWAL
	Currency string  `json:"currencyCode"`
	Balance  float64 `json:"balance"` // gross value today
}

type OFTransaction struct {
	ID                 string          `json:"id"`
	Description        string          `json:"description"`
	Amount             float64         `json:"amount"`
	AmountInAccount    *float64        `json:"amountInAccountCurrency"`
	Currency           string          `json:"currencyCode"`
	Date               string          `json:"date"`   // ISO 8601
	Type               string          `json:"type"`   // DEBIT (saída) | CREDIT (entrada)
	Status             string          `json:"status"` // PENDING | POSTED
	Category           string          `json:"category"`
	PaymentData        *OFPaymentData  `json:"paymentData"`
	CreditCardMetadata *OFCardMetadata `json:"creditCardMetadata"`
}

type OFPaymentData struct {
	PaymentMethod string   `json:"paymentMethod"` // PIX, TED, DOC, BOLETO...
	Payer         *OFParty `json:"payer"`
	Receiver      *OFParty `json:"receiver"`
}

type OFParty struct {
	Name           string `json:"name"`
	DocumentNumber *struct {
		Type  string `json:"type"` // CPF | CNPJ
		Value string `json:"value"`
	} `json:"documentNumber"`
}

// doc is the party's CPF/CNPJ, digits only ("" = unknown).
func (p *OFParty) doc() string {
	if p == nil || p.DocumentNumber == nil {
		return ""
	}
	return strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, p.DocumentNumber.Value)
}

type OFCardMetadata struct {
	InstallmentNumber int    `json:"installmentNumber"`
	TotalInstallments int    `json:"totalInstallments"`
	PurchaseDate      string `json:"purchaseDate"`
	// BillID is the bill (fatura) the bank put the transaction on, when it
	// tells (OFBiller).
	BillID string `json:"billId"`
}

// OFBill is a credit card bill (fatura) as the bank issued it.
type OFBill struct {
	ID             string            `json:"id"`
	DueDate        string            `json:"dueDate"`
	CloseDate      string            `json:"billClosingDate"`
	TotalAmount    float64           `json:"totalAmount"`
	Currency       string            `json:"totalAmountCurrencyCode"`
	MinimumPayment float64           `json:"minimumPaymentAmount"`
	FinanceCharges []OFFinanceCharge `json:"financeCharges"`
	Payments       []OFBillPayment   `json:"payments"`
}

// OFFinanceCharge is a charge the bank lists on a bill (interest, fees, IOF).
// Informational: the charges also come as card transactions.
type OFFinanceCharge struct {
	Type           string  `json:"type"`
	Amount         float64 `json:"amount"`
	AdditionalInfo string  `json:"additionalInfo"`
}

// OFBillPayment is a payment the bank applied to a bill.
type OFBillPayment struct {
	ValueType   string  `json:"valueType"` // FULL_PAYMENT, MINIMUM_PAYMENT, OTHER
	PaymentDate string  `json:"paymentDate"`
	PaymentMode string  `json:"paymentMode"`
	Amount      float64 `json:"amount"`
}

// OFBiller is an OpenFinance that also reads a card's bills.
type OFBiller interface {
	Bills(ctx context.Context, accountID string) ([]OFBill, error)
}

// pluggyURL is the Pluggy API (tests point it to a fake server).
var pluggyURL = "https://api.pluggy.ai"

// Pluggy is the OpenFinance of api.pluggy.ai. The API key lasts 2 hours and
// is reused until shortly before that.
type Pluggy struct {
	ClientID, ClientSecret string
	Client                 *http.Client

	mu     sync.Mutex
	key    string
	keyExp time.Time
}

func NewPluggy(clientID, clientSecret string) *Pluggy {
	return &Pluggy{ClientID: clientID, ClientSecret: clientSecret, Client: &http.Client{Timeout: 30 * time.Second}}
}

// ClientUserID tags the items a ledger creates in this Pluggy application. It
// depends on the client id, not the secret, so rotating the secret keeps the
// connections (items are only reachable with this application's credentials).
func (p *Pluggy) ClientUserID(ledgerID int64) string {
	h := sha256.Sum256([]byte(fmt.Sprintf("controle-gastos ledger %d|%s", ledgerID, p.ClientID)))
	return "cg-" + hex.EncodeToString(h[:])[:32]
}

func (p *Pluggy) apiKey(ctx context.Context) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.key != "" && time.Now().Before(p.keyExp) {
		return p.key, nil
	}
	var out struct {
		APIKey string `json:"apiKey"`
	}
	body := map[string]string{"clientId": p.ClientID, "clientSecret": p.ClientSecret}
	if err := p.do(ctx, http.MethodPost, "/auth", "", body, &out); err != nil {
		return "", err
	}
	if out.APIKey == "" {
		return "", errors.New("Pluggy: autenticação sem apiKey")
	}
	p.key, p.keyExp = out.APIKey, time.Now().Add(100*time.Minute)
	return p.key, nil
}

func (p *Pluggy) call(ctx context.Context, method, path string, body, out any) error {
	key, err := p.apiKey(ctx)
	if err != nil {
		return err
	}
	err = p.do(ctx, method, path, key, body, out)
	var he *httpError
	if errors.As(err, &he) && he.status == http.StatusUnauthorized { // key revoked early: once more with a new one
		p.mu.Lock()
		p.key = ""
		p.mu.Unlock()
		if key, err = p.apiKey(ctx); err != nil {
			return err
		}
		err = p.do(ctx, method, path, key, body, out)
	}
	return err
}

type httpError struct {
	status int
	msg    string
}

func (e *httpError) Error() string { return fmt.Sprintf("Pluggy: HTTP %d %s", e.status, e.msg) }

func (p *Pluggy) do(ctx context.Context, method, path, key string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, pluggyURL+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("X-API-KEY", key)
	}
	res, err := p.Client.Do(req)
	if err != nil {
		return fmt.Errorf("Pluggy: %w", err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 16<<20))
	if err != nil {
		return err
	}
	if res.StatusCode >= 300 {
		var e struct {
			Message string `json:"message"`
		}
		json.Unmarshal(data, &e)
		return &httpError{res.StatusCode, e.Message}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("Pluggy: resposta inválida: %v", err)
	}
	return nil
}

func (p *Pluggy) Verify(ctx context.Context) error {
	_, err := p.apiKey(ctx)
	var he *httpError
	if errors.As(err, &he) && (he.status == http.StatusUnauthorized || he.status == http.StatusForbidden || he.status == http.StatusBadRequest) {
		return invalid("a Pluggy recusou o client id e o secret: confira em dashboard.pluggy.ai")
	}
	return err
}

func (p *Pluggy) ConnectToken(ctx context.Context, clientUserID, itemID string) (string, error) {
	body := map[string]any{"options": map[string]any{"clientUserId": clientUserID}}
	if itemID != "" {
		body["itemId"] = itemID
	}
	var out struct {
		AccessToken string `json:"accessToken"`
	}
	if err := p.call(ctx, http.MethodPost, "/connect_token", body, &out); err != nil {
		return "", err
	}
	return out.AccessToken, nil
}

func (p *Pluggy) Item(ctx context.Context, itemID string) (OFItem, error) {
	var it OFItem
	err := p.call(ctx, http.MethodGet, "/items/"+url.PathEscape(itemID), nil, &it)
	return it, err
}

func (p *Pluggy) DeleteItem(ctx context.Context, itemID string) error {
	return p.call(ctx, http.MethodDelete, "/items/"+url.PathEscape(itemID), nil, nil)
}

func (p *Pluggy) Accounts(ctx context.Context, itemID string) ([]OFAccount, error) {
	var out struct {
		Results []OFAccount `json:"results"`
	}
	err := p.call(ctx, http.MethodGet, "/accounts?itemId="+url.QueryEscape(itemID), nil, &out)
	return out.Results, err
}

// Investments lists the item's investments, page by page.
func (p *Pluggy) Investments(ctx context.Context, itemID string) ([]OFInvestment, error) {
	var all []OFInvestment
	for page := 1; page <= 20; page++ {
		var out struct {
			Results    []OFInvestment `json:"results"`
			TotalPages int            `json:"totalPages"`
		}
		path := fmt.Sprintf("/investments?itemId=%s&pageSize=500&page=%d", url.QueryEscape(itemID), page)
		if err := p.call(ctx, http.MethodGet, path, nil, &out); err != nil {
			return all, err
		}
		all = append(all, out.Results...)
		if page >= out.TotalPages {
			break
		}
	}
	return all, nil
}

// Bills lists a credit card account's bills, page by page.
func (p *Pluggy) Bills(ctx context.Context, accountID string) ([]OFBill, error) {
	var all []OFBill
	for page := 1; page <= 20; page++ {
		var out struct {
			Results    []OFBill `json:"results"`
			TotalPages int      `json:"totalPages"`
		}
		path := fmt.Sprintf("/bills?accountId=%s&pageSize=500&page=%d", url.QueryEscape(accountID), page)
		if err := p.call(ctx, http.MethodGet, path, nil, &out); err != nil {
			return all, err
		}
		all = append(all, out.Results...)
		if page >= out.TotalPages {
			break
		}
	}
	return all, nil
}

// maxTxPages bounds a runaway cursor (500 transactions per page).
const maxTxPages = 200

// Transactions lists an account's transactions dated from `from` on, following
// the /v2 cursor. `next` comes as a query string or URL; only its `after` is
// reused, with our own filters, on our own host.
func (p *Pluggy) Transactions(ctx context.Context, accountID string, from time.Time) ([]OFTransaction, error) {
	var all []OFTransaction
	after := ""
	seen := map[string]bool{}
	for page := 0; page < maxTxPages; page++ {
		q := url.Values{}
		q.Set("accountId", accountID)
		if !from.IsZero() { // zero: all the history Pluggy has
			q.Set("dateFrom", from.Format("2006-01-02"))
		}
		if after != "" {
			q.Set("after", after)
		}
		var out struct {
			Results []OFTransaction `json:"results"`
			Next    *string         `json:"next"`
		}
		if err := p.call(ctx, http.MethodGet, "/v2/transactions?"+q.Encode(), nil, &out); err != nil {
			return all, err
		}
		all = append(all, out.Results...)
		if out.Next == nil || *out.Next == "" {
			return all, nil
		}
		after = cursorAfter(*out.Next)
		if after == "" || seen[after] {
			return all, nil
		}
		seen[after] = true
	}
	return all, errors.New("Pluggy: transações demais (mais de " + strconv.Itoa(maxTxPages) + " páginas)")
}

// cursorAfter extracts the `after` cursor from a /v2 `next`: "?accountId=…&after=X",
// a full URL, or a bare cursor.
func cursorAfter(next string) string {
	if !strings.Contains(next, "?") && !strings.Contains(next, "after=") {
		return next // a bare cursor (base64 may end in "=")
	}
	if i := strings.IndexByte(next, '?'); i >= 0 {
		next = next[i+1:]
	}
	q, err := url.ParseQuery(next)
	if err != nil {
		return ""
	}
	return q.Get("after")
}
