# controle-gastos

Personal finance web app (Go stdlib + PostgreSQL) that is also an MCP server, so Claude can read and
update the same data the UI shows. UI text, validation messages and tool descriptions are pt-BR.

## Architecture rules

- `internal/app` (`app.Service`) is the app's only API. Every business rule and validation lives
  there and returns `*app.ValidationError` for bad input.
- `internal/web` handlers and `internal/mcpserver` tools are thin adapters: parse input → call the
  service → render, redirect or return. Never put a rule in a handler or a tool.
- All writes go through `app.Service`. Web views may read through `Store` for rendering. The
  `import` command writes through `Store` directly because it is a bulk loader.
- `internal/finance` holds pure calculations (months, recurrences, cash flow, loans), and
  `internal/db` holds persistence only.
- Money is int64 cents everywhere. MCP tools take reais as decimal numbers and return
  `amount_cents` plus `amount_brl`.

## Every feature ships on both surfaces

A change that adds or changes behavior includes:
1. a service method in `internal/app`, with tests in `internal/app/*_test.go`;
2. the UI for it, in `internal/web` (handler, template);
3. an MCP tool in `internal/mcpserver/tools.go` (register with `addTool`, which keeps output schemas open to new fields), with the right annotation (`readOnly`, `write`,
   `idempotent`, `destructive`) and a pt-BR description. Cover it in `mcp_test.go`, and update the
   server `instructions` if the domain model changes.

If something deliberately exists on only one side, say why in the PR.

## Commands

```sh
gofmt -l . && go vet ./... && TEST_DATABASE_URL=postgres://postgres:dev@localhost:55432/postgres?sslmode=disable go test ./...
APP_INSECURE_NO_AUTH=1 DATABASE_URL=postgres://cg:cg@localhost:55432/cg?sslmode=disable go run ./cmd/app serve   # http://localhost:8080
```

See the README for the local Postgres container. Tests get a fresh database each (`internal/db/dbtest`)
and skip without `TEST_DATABASE_URL` (CI sets it and fails instead).

## Tenancy

All user data belongs to a ledger. A `db.Store` is bound to one ledger (`DB.Ledger(id)`); the pool
sets `app.ledger_id` on every connection it hands out and Row-Level Security policies filter every
tenant table by it, so a query can't reach another ledger's rows even without a `WHERE`. Rules:
- New tenant tables need `ledger_id ... DEFAULT current_ledger()`, the RLS policy, and composite
  foreign keys `(ledger_id, x_id)` (FK checks bypass RLS).
- The app's DB role must not be superuser or BYPASSRLS (`db.Open` refuses it).
- Multi-statement writes go through `Store.InTx`.
- The tenant is set when a pooled connection is acquired (`PrepareConn`), not per query. Inside a
  `pgx` transaction begun without a ledger in ctx, RLS hides every tenant row; set it with
  `set_config('app.ledger_id', ..., true)` if such a transaction must read tenant data
  (see `db.JoinViaInvite`).

Sharing: a ledger has members (`ledger_members.role` = `owner` | `member`, still one ledger per user).
The owner invites by email (`ledger_invites`, 7 days, max 5 people counting open invites). Signing
in with that exact email counts as approval and joins the ledger; someone who already has a ledger
accepts in Config, and their own ledger is dropped only if it is empty. Owners remove members and
members leave; removal revokes sessions and MCP links. Web-only (account-level), in
`internal/app/sharing.go`. Transactions record `created_by` from the acting user bound to the Store
(`Store.WithUser`, set in `App.For`), never from input; the UI shows it only in shared ledgers.

## Identity

Users sign in with Google (OIDC, PKCE, nonce; `internal/web/auth.go`); `app.App` turns the identity
into an `app.Actor` (user + ledger) and builds the per-request `app.Service` with `App.For`. Handlers
get it with `svcOf(r)`, MCP tools with their `ctx`. Sessions and MCP links are random tokens stored
only as SHA-256 hashes (`sessions`, `mcp_tokens`). Identity tables have no RLS and are reached only
through `db.DB` methods, never a ledger `Store`. Locally, `APP_INSECURE_NO_AUTH=1` adds a dev login
(loopback only); web tests use a fake OIDC provider (`internal/web/fakeidp_test.go`).

To try the MCP locally, create a link in Perfil → Agentes de IA (`/perfil/agentes`), then run
`claude mcp add --transport http cg-local http://localhost:8080/mcp/<token>`.

Access control (`users`): `approved_at` NULL = sign-up waiting for approval (`APP_SIGNUP=approval`,
default; `SignIn` returns `app.ErrPending`, creates no ledger and no session), `suspended_at`, and
`role` (`user` | `admin`). `App.actor` reloads the user on every request, so these apply at once.
It also records `users.last_seen_at` (web and MCP; `mcp_tokens.last_used_at` for links) at most every
`lastSeenEvery`, shown as "último acesso" in Perfil and `/admin`; never put it in metric labels or logs.
Settings live in the profile menu (avatar, top-right): `/perfil` tabs Conta, Preferências,
Agentes de IA and Compartilhar (`profileData` loads per tab; `GET /config` redirects there; the POST
routes keep their `/config/...` paths). Admins use `/admin` (also in that menu) (approve, reject pending, suspend, reactivate; never financial data). Every admin
method in `internal/app/admin.go` checks the role server-side plus a fresh sign-in
(`Actor.AuthAt`, `AdminFreshness`); non-admins get 404. The admin role is granted only by the CLI
(`grant-admin`), never by email or env. Admin actions, account deletion and the JSON export are
web-only on purpose (an MCP link is a bearer URL driven by an LLM); so are the CSV export, creating and
revoking MCP links (Perfil → Agentes de IA), saving or removing the Binance key, and saving or removing the
Pluggy account and connecting or removing a bank (secrets and bank consent).

`APP_AUTH=password` replaces Google with email + password for self-hosting (`docker-compose.yml`):
accounts are `google_sub = "local:<email>"`, created only by the CLI `set-password`, argon2id hashes,
5 failures lock 15 min, one generic error for every failure, and `web.ValidateBaseURL` refuses plain
HTTP off localhost. Security events go through
`app.Audit` (JSON to stderr/journald): pass ids and categories, never tokens, emails or financial text.
See `docs/SECURITY.md` for controls, runbooks and the LGPD checklist.

"Seus dados e segurança" (`/seguranca`, `internal/web/trust.go`) is public and states only what the code
and infra do. Signed-in users are redirected there (GET pages except `/perfil*` and `/export/*`) until
`users.trust_version` reaches `app.TrustVersion`: bump it when the page changes in substance. Accounts
with no use for `app.InactivityMonths` (12) are erased daily by `serve` (`App.PurgeInactive`, also the
CLI `purge-inactive`); keep the page, the privacy policy and SECURITY.md in sync with that rule.

Open Finance (`internal/app/openfinance.go`, Pluggy client in `pluggy.go`) is per person: an admin sets
`users.open_finance` in `/admin`, and each wallet saves its own Pluggy account (`open_finance_credentials`, secret
sealed with `APP_DATA_KEY` by `app.Sealer`; `Service.client()` builds the client lazily, `App.OpenFinanceFactory`
in tests). Saving credentials and connecting are web-only (Perfil → Open Finance,
widget + bank consent); `list_open_finance`/`sync_open_finance`/`preview_open_finance`/`import_open_finance`/
`set_open_finance_bank` on MCP. Cards only by default (`bank_enabled` opt-in, which refetches the history); a
connection imports on its own from the moment it is linked (no approval step); rows the user excludes, and deleted
imports, are marked seen and never come back. An item is accepted only if its
`clientUserId` is the ledger's (`ClientUserID`); imports set `source='openfinance'` and `external_id='pluggy:<id>'`,
and every handled id goes to `open_finance_seen`. Each sync also stores the item's account (not card) and investment
balances (`open_finance_items.balances`, `ofbalances.go`); a cash account linked to some of them (`cash_accounts.of_sources`,
`link_cash_account_open_finance`) gets their sum dated today via `SetCashBalances` when anything changed (a failed
read keeps the last balances whole). `serve` syncs every 12 h through `open_finance_ledgers` (ledger
ids only, no RLS). Tests use a fake `app.OpenFinance`; `pluggyURL` points the real client at a test server.

Cold start (`internal/app/ofsetup.go`): a wallet that connects a bank before any setup is prepared by the sync
itself, and only where the setup is empty. No card: the item's single credit account becomes the card, with the
closing and due days of Pluggy's `creditData` (`ofEnsureCard`; closing defaults to due − 7), before the rows are
decided, so purchases land on its faturas; a first card created later takes the imported purchases that had none
(`SaveCard` → `chargeOrphans`, Open Finance rows only). No cash account and no cash informed: one cash account per
bank account, linked to its balance (`ofEnsureCash`). After a bulk import (first sync, or ≥ `ofBulkImport` rows)
`SuggestRecurrences` proposes as pending recurrences what shows about once a month with a similar value in the last
6 months; dismissed merchants are remembered (ledger setting `rec_suggest_dismissed`). `suggest_recurrences` on MCP,
"Sugerir pelo histórico" on Recorrentes. Reading rules added there: a Pix paid on credit comes as three lines (card
charge, money arriving on the account, Pix leaving it) and only the card's counts (`ofPairCreditPix`); a carried
bill ("Saldo em atraso") is not a purchase; a utility category on a transfer to a person is ignored; a parcel
already in the bank's description is not written twice. `ReimportOpenFinance` (`reimport_open_finance`, "Reimportar
tudo") deletes the wallet's imported transactions and seen marks and syncs from scratch. A bank account that
appears in a connection already synced (MeuPluggy sharing a second bank) is read from `import_from` (`ofNewAccount`:
not among the balances of the last sync), and when the cash follows only Open Finance its balance gets a cash account
too (never one the person removed: only balances unknown before count). An income whose description or Pluggy
category says pay (`isSalary`) goes to Salário. `isOwnTransfer` also finds the holder inside the bank's own text and
by first + last name ("PIX ENVIADO - DES Ana Souza" for Ana Maria Souza). Recurrence names and keys (`recName`,
`recKey`) drop what follows " - " in a bank text without "|" (documents, accounts) and any word with digits;
suggestions below `recMinAmount` are not made; a bank account new to a connection also triggers them. `OpenFinanceLeftOut`
(`list_open_finance_left_out`, "O que ficou de fora" at `/perfil/open-finance/{id}/fora?mes=`) re-reads a month from
the bank and lists the rows the rules keep out, with the reason: it explains a month that spent more than it earned.
Card bills (`ofbills.go`, `GET /bills`, best effort through `OFBiller`; only regulated connections have them) shape
the faturas on every sync: a purchase whose `creditCardMetadata.billId` the bank tells goes on that bill's statement
(the month the bank closed it) and cash day (`billCashDay`: the day it was paid in full, else its due date; the
undetailed rest too), also when imported before or judged a duplicate (`ofPlaceOnBills` →
`PlaceTransactions`; with bills the card's whole history is read). A closed bill is saved on `card_statements`
(`SaveBankBills`: `bank_total_cents`, close/due dates, payments): the declared total follows the bank's unless the
person declared another, so what the bank charges beyond its detailed lines (parcels of old purchases, for one)
is the undetailed rest. `Statement` carries `HasBank`/`BankTotal`/`Paid`/`PaidOn` (`PaidInFull`, `BankGap`), shown on
the fatura page, the cards page and in `get_statement` (`bank`). `list_card_bills`/`list_card_bill_items` compare
the bank's bill with the app line by line. A card credit refunding a charge of the same value on the same bill
(`ofPairRefunds`: a cancelled purchase, interest waived as "Encerramento de dívida"; never the bill's payment)
cancels it: neither counts, and a charge imported before is deleted once (`ofRefundKey`; only rows imported from
the bank). A refund on another bill leaves the purchase. Money between the holder's own accounts (`isOwnTransfer`)
comes in as the system category "Entre contas suas" (`finance.TransferCategory`, both kinds; `ofTransferKey` reads
again, once, the ones an older version only skipped; every sync reads each bank account's whole history for that): `Entry.Transfer()` moves the cash but stays out of income,
spending, budget, forecast, category reports, list totals and recurrence suggestions, and is never a duplicate twin.
Both sides of a transfer between two connected accounts cancel out; one from an account outside the cash (or an
investment of the person coming back, recategorized by hand) changes the cash. `MonthlyFlow` walks each month day by
day: `Low`/`LowDate`, the largest "Salário" income (`Pay`, `PayDate`) and `AfterPay`, and `Moved` (Opening + In − Out +
Moved = Closing), shown as "Caixa em <mês>" in the home Caixa block, an "Entre contas" column in the flow table, and in
`get_overview`'s `monthly_flow`.

Custo mensal (`/custo-mensal`, `get_monthly_cost`; `finance.ComputeMonthCost`, `internal/app/monthlycost.go`) is what a
month of life costs, apart from the cash: Fixos (active expense recurrences at `MonthlyEquivalent`, parcels marked
fixed, loan payments without a recurrence) + Parcelas (the other parcels whose `Month()` is the month) + Diluídas
(`spread_costs`, `finance.Spread`: a purchase covering several months, a transaction or one paid outside the app in
any currency, each covered month taking `Share`, the first one the rounding; deleting the transaction deletes the
spread; it never touches cash, fatura or budget) + the day-to-day average (`BaselinesOf` over `ForecastWindow` closed
months before min(month, today's): `Variable()` minus parcels, spread purchases and charges named like an active
expense recurrence, i.e. bills imported before their recurrence; `IsBill` compares `BillName`s, the other side of a
transfer, and allows the bank's " - DOCTO…" tail). A recurrence that does not cover the month (made from the history,
it starts after the last charge) counts what was charged under its name that month, in Fixos or in the income. `SetFixed` (`set_fixed_expense`, "Marcar como gasto
fixo" on the edit page) marks an expense and, for a parcel, every parcel of the purchase: its installment group, or for
bank parcels (one row each, no group) the same card, value, number of parcels and `ParcelBase` description whose first
parcel falls on the same fatura. Reimporting the Open Finance history loses both marks.

Binance (`internal/app/binance.go`, client in `binance_client.go`) is read-only crypto balances, per wallet, no admin
gate: the wallet saves one API key (`binance_accounts`, secret sealed with `APP_DATA_KEY`), refused unless Binance's
`apiRestrictions` shows nothing but reading (`checkReadOnly`, rechecked on every refresh; a key that gains a write
permission loses its snapshot). Balances (spot, funding, Simple Earn) are valued in BRL with Binance's own pairs and
stored as a snapshot; they never enter cash, income, spending or the projection. The cost basis is read from Binance's
fiat history (`FiatFlows`: BRL deposits + direct card/bank buys − withdrawals; "Cash Balance" buys are skipped, they
spend a deposit already counted; other currencies by PTAX), at most every `binanceHistoryEvery` (the call weighs
45000 of the account's limit), plus a manual `adjust_cents`. Saving the key is web-only (Perfil → Binance);
`get_crypto_balances`/`refresh_binance`/`set_crypto_adjustment` on MCP.
Near real time (`freshness.go`): opening `/investimentos` renders the stored values and `investments.js` posts
`/investimentos/atualizar`, which runs `RefreshStale`: the public prices revalue the snapshot's quantities every
`binancePricesEvery` (`RepriceBinance`, `priced_at`), the signed balances are reread every `binanceBalancesEvery`,
and the Open Finance balances (no transactions) every `ofBalancesEvery`, applied to the linked cash accounts. A
`refreshGate` in the `App` keeps one refresh per wallet at a time and throttles failures; changed blocks
(`data-live`) are swapped in place. `get_investments` does the same unless `stored_only`.

Investimentos (`/investimentos`, `internal/app/investments.go`) is a module, **off by default** (ledger setting
`investments_enabled` = "1"; toggle in Preferências, `set_investments_module` on MCP), like the cards module but the
other way round: off, the app is the simple version (just the cash) and the menu, the Perfil → Binance tab, the home
link and every investment/Binance operation are gone (`requireInvestments`); `DeleteBinanceKey` still works so a
stored secret can always be removed, and saved data stays. On, it is the net worth: "Caixa hoje" (daily liquidity, the
only part in the cash flow), the crypto and other `assets` valued by hand on a date with an annual appreciation
(`finance.AppreciatedValue`). The home "Caixa hoje" links there and shows the total. `get_investments`/`save_asset`/
`delete_asset` on MCP. Investimentos → Analisar (`?ver=analise&periodo=1m|3m|6m|12m|total`, `networth.go`) is the
net-worth history: cash rebuilt from each date's last cash snapshot plus transactions, crypto from `crypto_history`
(one row per day, written on every Binance refresh, price revaluation or adjustment; unknown before the first), assets
by their appreciation. `get_networth_history` on MCP. Tests use a fake `app.Binance` (`App.BinanceFactory`);
`binanceURL` points the real client at a test server.

The MCP endpoint is `/mcp/{token}`: each link belongs to one user and ledger and can be revoked from
the profile. That route skips the session and cross-origin middleware; the secret token is its only auth.

Budget (`internal/finance/budget.go`, `internal/app/budget.go`): ledger setting `budget_monthly_cents`; purchases, not
cash: `Entry.Variable()` on the purchase date, a parcelled purchase counted whole on parcel 1 (`budgetAmount`); fixed
quota per whole Monday–Sunday week (`WeekQuota` = target × 12 ÷ 52). The home page always shows the current budget;
the month selector only moves the "Caixa" block. `get_budget`/`set_budget` on MCP.
Which expense categories count is per category (`categories.in_budget`, default on; "Reforma" starts off): an entry
of an excluded category is `Entry.OffBudget`, out of both the budget and the spending forecast. The home page's
"Como calculamos" (`BudgetBreakdown`) lists the month's purchases by category with a checkbox each;
`set_category_budget` on MCP.

Categories (`internal/app/categories.go`, Perfil → Categorias): create, rename, and delete; one in use (transactions,
recurrences, remembered merchants) is only deleted with a destination of the same kind, which merges the two.
"Fatura cartão" and "Financiamento" are found by name by the app: never renamed, deleted only while unused.
`list_categories` (with use counts), `rename_category`, `delete_category` (`move_to`) on MCP.

Metrics (`internal/metrics`) are served only on `METRICS_ADDR` (loopback, refused otherwise) and
scraped by Grafana Alloy (`deploy/monitoring/`). Label only with bounded values: the route pattern
(`metrics.Route` wraps the mux), status code, tool or event name; never a URL, id, email or token.
New MCP tools are timed automatically by `addTool`.

Pushing to `main` runs CI (gofmt, vet, test, govulncheck, gitleaks, build) and deploys to the VM when the `DEPLOY_*`
secrets are set.
