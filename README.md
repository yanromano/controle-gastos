# Controle de Gastos

App web pessoal de finanças: receitas × gastos mês a mês, gastos/receitas fixos com recorrência,
caixa atual e **fluxo de caixa futuro**. Nasceu de uma planilha e mantém o mesmo jeitão,
só que melhor.

**Stack mínima:** um binário Go (stdlib `net/http` + `html/template`) e PostgreSQL
(`pgx`, sem CGO). Os dados ficam numa *carteira*; o isolamento entre carteiras é feito por
Row-Level Security no banco. Sem framework JS, sem build de frontend; Chart.js vem embutido.

## O que tem

- **Dashboard** por mês: receitas, gastos (cartão / fixos / outros), sobra, % de poupança,
  uso do limite do cartão e status (mesmas regras da planilha).
- **Caixa hoje**: você informa o saldo atual; o app soma o que entrou/saiu desde então.
- **Fluxo de caixa futuro** (12 meses) ancorado no caixa: recorrências, lançamentos futuros e uma
  estimativa de gastos variáveis (média de cartão + outros dos últimos 3 meses, ou valor fixo).
  Mostra o menor saldo e quando fica negativo.
- **Receitas** e **Gastos** navegáveis por mês, com quebra por fonte/categoria.
- **Recorrentes** com periodicidade (mensal, bimestral, trimestral, semestral, anual) e duração
  (sem fim, N vezes, até um mês). As ocorrências são calculadas na hora: alterou o valor,
  todos os meses futuros mudam. Cada ocorrência prevista pode ser **confirmada** (com o valor real)
  ou **pulada**.
- **Dívidas** com progresso; pagamentos são gastos marcados com "abate dívida".
- Exportar CSV e JSON. Login com Google; cada pessoa tem sua carteira, e o dono pode **compartilhá-la**
  (Config → Compartilhar carteira) convidando até 4 pessoas pelo e-mail.
- **Conector MCP para seu assistente de IA** (Claude ou outro que aceite MCP remoto): ele lê e altera tudo (lança faturas, confirma recorrências,
  responde "quanto gastei com X em 2026?"). Veja abaixo.

## Usar com um assistente de IA (MCP)

O jeito mais fácil de usar: exporte o extrato/fatura do banco, mande para o assistente e peça para
"adicionar sem repetir". O servidor traz instruções para isso e dois prompts (`importar_extrato`,
`revisar_mes`), que aparecem como comandos em clientes que suportam prompts MCP. O método completo
está na página pública `/como-usar`.

O app expõe um servidor MCP (Streamable HTTP) em **links secretos**: `https://<seu-domínio>/mcp/<token>`.
Cada pessoa cria os seus em *Config → Conectar um assistente* (o link aparece uma vez só; o app guarda só o
hash) e cola:

- **Qualquer assistente com MCP remoto (HTTP):** peça para ele "configurar um conector MCP com este link".
- **Exemplo, Claude (web, desktop, celular):** Configurações → Conectores → Adicionar conector personalizado.
- **Claude Code:** `claude mcp add --transport http controle-gastos <link>`

Não há outro login nesse endereço: **quem tiver o link tem acesso total à carteira de quem o criou**,
então trate-o como senha. Se vazar, clique em *Revogar* (o link passa a responder 404). O Caddy padrão não grava
log de acesso; se você ativar `log`, filtre o caminho `/mcp/*` para o token não ir para os logs.
Exclusões são marcadas como destrutivas, então o assistente pede confirmação; lançamentos criados pelo
conector ficam com `source = 'mcp'`. Os esquemas de saída das ferramentas aceitam campos novos, para
que clientes conectados antes de um deploy não quebrem.

## Orçamento

Meta mensal das **compras do dia a dia** da carteira (no Início, "meta", ou Perfil → Preferências, ou `set_budget`),
compartilhada por todos os membros. O orçamento olha **compras, não caixa**: cada compra conta na data em que foi feita
(no cartão, antes da fatura), e uma compra parcelada conta o **valor total no dia da compra** (as parcelas seguintes e as
de compras anteriores ao app não contam). Fora da conta: contas fixas e recorrências, pagamentos de dívida e a
categoria Reforma. Cada semana de segunda a domingo (inteira, mesmo cruzando o mês) tem uma **cota fixa** de
meta × 12 ÷ 52; uma semana ruim não zera as seguintes, e o mês mostra à parte quanto passou da meta e a projeção.

No Início, o bloco "Orçamento · compras" é sempre a semana e o mês atuais; o bloco "Caixa" segue o mês escolhido e conta
o cartão no mês em que a fatura vence. Cálculo em `internal/finance/budget.go`.

## Open Finance (Pluggy)

O módulo é **por pessoa**: o admin libera em `/admin` (coluna Open Finance) e a pessoa cadastra a **própria** conta
Pluggy em Perfil → Open Finance (client id e secret da aplicação do Meu Pluggy dela, em dashboard.pluggy.ai). Nada
passa pela conta de quem opera o servidor. O secret é cifrado (AES-256-GCM) com `APP_DATA_KEY` e nunca volta à tela;
sem essa chave o módulo não funciona. Depois, "Conectar banco" abre o widget da Pluggy, a pessoa escolhe o conector
**Meu Pluggy** (ou um banco, se a conta dela permitir) e autoriza. A partir daí:

- por padrão só entram as **compras do cartão** (o dado mais confiável); a conta corrente (pix, débito, boletos,
  receitas) é opcional por conexão ("Incluir conta"), e ligá-la traz o histórico dela na hora. O Open Finance é uma ajuda,
  não o retrato completo: a pessoa pode ter contas em outros bancos;
- a data inicial é opcional (sem ela, vem todo o histórico que o banco compartilha);
- importa **sozinho, sem clique**: na hora em que o banco é conectado e depois a cada 3 horas pelo `serve`, inclusive as compras da fatura aberta (pendentes no cartão) (há também
  "Sincronizar agora" e a tool MCP `sync_open_finance`);
- para tirar algo, apague o lançamento importado (ele não volta). A página "o que vem a seguir"
  (`/perfil/open-finance/{id}/revisar`, ou `preview_open_finance`) mostra o que a próxima sincronização traria, como
  novo, confirma recorrência, já lançado ou não entra, e permite **desconsiderar** linhas antes (há um atalho para
  marcar pix e transferências da conta até um valor);
- saldos: cada sincronização guarda o saldo das contas (menos cartão) e dos investimentos (CDB, caixinhas, fundos) da
  conexão; uma conta do caixa ligada a eles (Perfil → Preferências → Contas do caixa, ou `link_cash_account_open_finance`)
  passa a valer a soma, com data de hoje, e o caixa é atualizado sozinho (só quando algo mudou);
- cada transação confirmada vira um lançamento (`source = 'openfinance'`, `external_id = 'pluggy:<id>'`), com a
  categoria da memória/histórico do estabelecimento, senão Outros; conta → débito/pix/boleto/receita, cartão → crédito
  (no único cartão ativo, se houver um);
- gestão conjunta: **pessoas da casa** (aba Open Finance ou `set_open_finance_household`; os membros da carteira entram
  sozinhos) — transferências da conta com elas, entrando ou saindo, não contam (o salário da outra pessoa já é receita);
- na conta, uma **conta fixa ou receita com recorrência** (luz, gás, condomínio, salário…) já lançada no mês não se repete,
  mesmo com valor diferente; se o mês só tem a previsão, o pagamento do banco confirma a ocorrência. A categoria vem da
  memória do estabelecimento (o lado de lá da transferência), do nome de uma recorrência ("Tractian Tecnologia" →
  TRACTIAN · Salário) ou da categoria da Pluggy;
- não entram: pendentes (entram quando confirmados), pagamento da fatura pela conta, transferências entre contas
  próprias (categoria da Pluggy, mesmo CPF/CNPJ ou o nome do titular do outro lado), aplicações e resgates de
  investimentos (o dinheiro continua no caixa), pagamentos e estornos do cartão, e nada anterior à data inicial;
- categoria: a memória de categorias (o que o usuário corrigiu) sempre vence; depois a categoria da Pluggy
  (Groceries → Alimentação etc.), em geral mais precisa; depois o último lançamento com a mesma descrição; senão
  Outros. Mudar a categoria de um lançamento importado (na fatura ou no formulário) ensina o estabelecimento, e
  a sincronização nunca reescreve um lançamento já importado;
- contra o que já está no app: a mesma parcela (N/total, ±5 centavos) ou o mesmo valor e tipo a até 3 dias é
  duplicado; um pagamento a até 7 dias e 10% de uma recorrência prevista confirma a ocorrência; compras do cartão
  num mês cuja fatura foi lançada como valor total ("Fatura cartão" sem cartão) ficam de fora e são reavaliadas
  a cada sincronização;
- o que já foi tratado fica em `open_finance_seen`, então apagar um lançamento importado não o traz de volta;
- **primeira importação**: numa carteira ainda vazia, a sincronização cadastra o cartão com o fechamento e o
  vencimento que o banco informa (as compras já caem nas faturas), faz o caixa acompanhar o saldo da conta e sugere
  em Recorrentes o que se repete todo mês (assinaturas, aluguel, salário); nada disso mexe no que foi configurado à
  mão. "Sugerir pelo histórico" (ou `suggest_recurrences`) repete a busca quando quiser;
- Pix pago com o cartão de crédito conta uma vez, pelo cartão; "saldo em atraso" da fatura não é compra;
- **mais de um banco**: o salário cai num banco e os gastos saem de outro? Conecte os dois (no MeuPluggy, os dois
  podem vir pela mesma conexão). O banco novo traz o histórico, o saldo dele entra no caixa, o salário vai para
  Salário e a transferência entre as suas contas não conta como receita nem como gasto;
- **O que ficou de fora** (⋯ no banco, ou `list_open_finance_left_out`): o que o banco mostrou num mês e não virou
  lançamento, com o motivo (fatura, transferência entre contas suas, aplicação/resgate…). Explica um mês que gastou
  mais do que entrou;
- **faturas do cartão como o banco fechou**: cada compra vai para a fatura em que o banco a lançou, e cada fatura
  fechada mostra o valor cobrado pelo banco, se foi paga e quando (página do cartão e da fatura, ou `get_statement`).
  O que o banco cobra sem detalhar pelo Open Finance (parcelas de compras antigas, por exemplo) entra como "não
  detalhado", então o total do mês bate com a fatura. `list_card_bills` compara banco e app fatura a fatura;
- estorno no cartão de mesmo valor e na mesma fatura de uma cobrança (compra cancelada, juros que o banco
  perdoou) cancela a cobrança: nenhum dos dois conta;
- **entre contas suas**: transferência entre contas do titular entra na categoria "Entre contas suas". Mexe no
  caixa (vindo de uma conta sua fora do app, por exemplo), mas não é receita nem gasto. Use a mesma categoria para
  dinheiro seu voltando de um investimento;
- **caixa de cada mês**: no Início, ao escolher um mês, "Caixa em <mês>" mostra com quanto o mês começou, quanto
  tinha depois do salário, o menor saldo e o fim do mês;
- **Custo mensal** (aba própria, ou `get_monthly_cost`): quanto custa um mês, além do caixa. Soma as contas fixas
  (recorrências; parcelas de um plano que você renova, marcadas como gasto fixo no lançamento), as outras parcelas
  do mês, as compras que valem por vários meses diluídas por eles (uma assinatura anual paga à vista, um curso de
  dois anos, até pago em dólar fora do app) e a média do dia a dia; mostra também quanto sobra da renda recorrente;
- **Reimportar tudo** (aba Open Finance → Como funciona, ou `reimport_open_finance`): apaga o que veio do Open
  Finance e lê o histórico de novo, para quem conectou o banco antes de configurar o app.

Cada conexão nasce no widget com um `clientUserId` derivado (HMAC) do segredo e da carteira, e o app só aceita
um item com o `clientUserId` da própria carteira. A aba carrega o script da Pluggy fixado por versão com SRI, e só ela
libera `cdn.pluggy.ai`/`connect.pluggy.ai` no CSP. Não há webhook (nenhuma URL pública nova).

Uso pessoal: o conector Meu Pluggy funciona na conta gratuita/de desenvolvimento da Pluggy. Para outras pessoas
conectarem os próprios bancos, a Pluggy normalmente exige o plano de produção.

## Binance (só leitura)

Com o módulo de investimentos ligado, cada carteira pode cadastrar uma chave de API da Binance em Perfil → Binance para ver os saldos de cripto em reais.
A chave precisa ser **só de leitura**: ao salvar e a cada atualização o app lê `/sapi/v1/account/apiRestrictions` e
recusa a chave se qualquer permissão além de leitura estiver ligada (negociar, sacar, transferir, margem, futuros, ou
qualquer flag `enable*`/`permits*` nova). Se a chave ganhar uma permissão depois, a atualização falha e a foto dos
saldos é apagada.

Entram Spot, Financiamento (funding) e Simple Earn (flexível e bloqueado); os tokens `LD…` do Spot, que são recibos do
Earn, não contam duas vezes. Os valores em reais vêm dos próprios pares da Binance (`XBRL`, ou via USDT/USDC/BTC). Os
saldos ficam guardados como uma foto (`binance_accounts`) e se atualizam no botão "Atualizar" ou com `refresh_binance`
no MCP; `get_crypto_balances` lê a foto. É só patrimônio: não entra no caixa, nas receitas, nos gastos nem na projeção.

O **valor investido** vem do histórico em reais da Binance: depósitos (Pix/TED) e compras direto no cartão ou banco,
menos saques. Compras pagas com o saldo da conta ("Cash Balance") ficam de fora porque gastam um depósito já contado;
outras moedas viram reais pela PTAX do dia. Esse histórico pesa 45 000 no limite por conta da Binance, então é relido
no máximo a cada hora. Cripto vinda de outra corretora ou carteira não tem custo conhecido: entra por um ajuste manual.

## Investimentos

É um módulo que vem **desligado** (Perfil → Preferências → "Usar o módulo de investimentos", ou `set_investments_module`
no MCP), para o app continuar simples para quem só quer o caixa. Desligado, somem o menu Investimentos, a aba Perfil →
Binance e o link do "Caixa hoje"; o que já foi cadastrado fica guardado. Ligado, `/investimentos` mostra o patrimônio: o caixa de liquidez diária (o "Caixa hoje" da home, que leva para lá), a cripto
com investido e ganho em R$ e %, e outros bens informados à mão (apartamento, carro...) com valor numa data e
valorização anual, estimados dia a dia até hoje. Só o caixa entra no fluxo e na projeção. No MCP: `get_investments`,
`save_asset`, `delete_asset` e `set_crypto_adjustment`.
O secret é cifrado com `APP_DATA_KEY`, como o da Pluggy, e cadastrar a chave é só pela web.

## Rodar localmente

Requer Go 1.26+ e PostgreSQL 15+ (um container serve).

```sh
docker run -d --name cg-pg -e POSTGRES_PASSWORD=dev -p 55432:5432 postgres:17-alpine
# o app não pode usar superuser (o RLS não se aplicaria): crie um papel comum
docker exec cg-pg psql -U postgres -c "CREATE ROLE cg LOGIN PASSWORD 'cg'" -c "CREATE DATABASE cg OWNER cg"
export DATABASE_URL='postgres://cg:cg@localhost:55432/cg?sslmode=disable'

# os testes criam um banco por teste a partir de uma conexão admin
TEST_DATABASE_URL='postgres://postgres:dev@localhost:55432/postgres?sslmode=disable' go test ./...
go build -o bin/app ./cmd/app

# importar a planilha antiga (opcional; confere os totais com a aba Dashboard)
./bin/app import "Controle Gastos.xlsx"

# servidor com login de desenvolvimento (botão "Entrar como dev"; só em localhost)
APP_INSECURE_NO_AUTH=1 ADDR=127.0.0.1:8080 ./bin/app serve   # http://localhost:8080
```

Variáveis de ambiente:

| variável | padrão | uso |
|---|---|---|
| `GOOGLE_CLIENT_ID`, `GOOGLE_CLIENT_SECRET` | — | cliente OAuth do Google (tipo "Aplicativo da Web") |
| `APP_AUTH` | `google` | `google` (Login com Google) ou `password` (e-mail e senha, para instalar sem Google) |
| `APP_BASE_URL` | — | URL pública https (http só para `localhost`); o redirect autorizado no Google é `<APP_BASE_URL>/auth/google/callback` |
| `APP_SIGNUP` | `approval` | `approval`: contas novas aguardam aprovação de um admin em `/admin`; `closed`: só a lista abaixo e quem já tem conta |
| `APP_ALLOWED_EMAILS` | — | aprovados na hora (vírgulas). `*` aprova qualquer conta Google verificada: não recomendado |
| `APP_CONTROLLER_NAME`, `APP_CONTACT_EMAIL` | — | controlador e canal do titular mostrados em `/privacidade` e `/termos` (LGPD) |
| `APP_SECRET` | aleatório | assina o cookie temporário do login (32+ chars) |
| `DATABASE_URL` | — | conexão PostgreSQL (papel comum, sem superuser/BYPASSRLS) |
| `ADDR` | `:8080` | endereço HTTP |
| `APP_TZ` | `America/Sao_Paulo` | fuso usado para "hoje" |
| `APP_DATA_KEY` | — | chave (64 hex: `openssl rand -hex 32`) que cifra no banco as credenciais Pluggy e a chave da Binance de cada carteira; sem ela, o Open Finance e a Binance ficam indisponíveis. Trocar a chave invalida as credenciais salvas |
| `METRICS_ADDR` | — | endereço das métricas Prometheus (`/metrics`), só loopback, ex.: `127.0.0.1:9091`; vazio = desligado |
| `APP_INSECURE_NO_AUTH` | — | `1` liga o login de desenvolvimento (recusado fora de localhost) |

## Instalação simples (sem Google)

Para usar só você (ou sua família) sem configurar o Google: Docker, login por e-mail e senha.

```sh
cp deploy/selfhost.env.example .env    # preencha os 3 segredos: openssl rand -hex 32
docker compose up -d --build
docker compose exec app /controle-gastos set-password voce@exemplo.com   # pede a senha (mín. 12)
```

Abra http://localhost:8080. Cada e-mail com senha tem a própria carteira. A senha só é definida pela
linha de comando (nunca por argumento ou variável de ambiente), fica guardada como hash argon2id, e
5 tentativas erradas bloqueiam a conta por 15 minutos. O app só escuta em `127.0.0.1`: para acessar de
outro computador ou do celular, coloque um proxy HTTPS na frente (ex.: Caddy) e use
`APP_BASE_URL=https://...`; o app se recusa a iniciar com `http://` fora de `localhost`.
Backup: `docker compose exec db pg_dump -U postgres -Fc controle > backup.dump`.

## Administração (instância pública)

Com `APP_SIGNUP=approval` (padrão), quem entra com uma conta Google nova vê "aguardando aprovação" e
nenhuma carteira é criada. Dê o papel de admin pela linha de comando no servidor
(`controle-gastos grant-admin voce@gmail.com`) e aprove, recuse ou suspenda contas em `/admin`. Essa
página não mostra dados financeiros e exige um login de menos de 12 horas. Detalhes em
[docs/SECURITY.md](docs/SECURITY.md).

## Hospedagem gratuita

O volume de dados é minúsculo (~300 lançamentos/ano por carteira), então o PostgreSQL roda na
mesma VM grátis, só no socket local. O app roda como um único serviço:

1. Crie uma VM no **Oracle Cloud Always Free** (VM e IP público grátis, sem prazo):
   região home *Brazil East (São Paulo)*, imagem *Canonical Ubuntu 24.04*, shape
   `VM.Standard.E2.1.Micro` (x86 — o CI compila linux/amd64), sub-rede pública com IPv4 público.
   Na *Security List* da VCN, libere entrada TCP 80 e 443 de `0.0.0.0/0`
   (o firewall interno da VM o `setup-vm.sh` abre sozinho).
2. Aponte um domínio para o IP da VM. Grátis: um subdomínio no [DuckDNS](https://www.duckdns.org).
   Se você já tem domínio na Cloudflare, pode usar Cloudflare Tunnel no lugar do Caddy.
3. Na VM (usuário `ubuntu`):
   ```sh
   git clone https://github.com/<você>/controle-gastos && cd controle-gastos
   sudo sh deploy/setup-vm.sh seu-subdominio.duckdns.org
   sudo nano /etc/controle-gastos.env   # GOOGLE_CLIENT_ID/SECRET e APP_ALLOWED_EMAILS
   ```
4. (Opcional) Leve seus dados. Do banco SQLite da versão anterior do app (copia tudo para a carteira,
   numa transação só):
   ```sh
   scp app.db vm:/tmp/ && ssh vm 'sudo -u controle-gastos env $(sudo cat /etc/controle-gastos.env | xargs) \
     controle-gastos migrate-sqlite /tmp/app.db'
   ```
   Depois reserve essa carteira para a sua conta Google (o primeiro login com esse e-mail entra nela):
   `controle-gastos claim-ledger voce@gmail.com` (com o mesmo `env`).
   Confira os totais do dashboard antes e depois; guarde o `.db` antigo como backup.
5. No GitHub, em *Settings → Secrets and variables → Actions*, crie:
   - `DEPLOY_HOST` — IP ou domínio da VM
   - `DEPLOY_USER` — usuário SSH com `sudo` sem senha (`ubuntu` na Oracle)
   - `DEPLOY_SSH_KEY` — chave privada (gere uma só para deploy e adicione a pública na VM)
   - `DEPLOY_KNOWN_HOSTS` — saída de `ssh-keyscan <host>`

A cada push na `main`, o workflow [`ci.yml`](.github/workflows/ci.yml) roda `gofmt`, `go vet` e os testes,
compila o binário estático linux/amd64, copia para a VM e reinicia o serviço (com health check).
Sem os secrets, o deploy é pulado e só o CI roda.

Backups: `controle-gastos-backup.timer` faz `pg_dump -Fc` diário (3 cópias locais em
`/var/backups/controle-gastos`) e envia ao OCI Object Storage com restic, criptografado (7 diárias +
4 semanais); `controle-gastos-restore-check.timer` testa a restauração do backup remoto todo mês. Os
dois avisam o Healthchecks.io. Configuração em `/etc/controle-gastos-backup.env`
([exemplo](deploy/controle-gastos-backup.env.example)).

Monitoramento: o app expõe métricas em `127.0.0.1:9091` e o Grafana Alloy
([config](deploy/monitoring/config.alloy)) as envia, com as da VM, do Postgres e os eventos de
auditoria sem IP, ao Grafana Cloud (free tier); alertas em
[`deploy/monitoring/alerts.yml`](deploy/monitoring/alerts.yml). Credenciais em
`/etc/alloy/grafana-cloud.env` ([exemplo](deploy/alloy.env.example)). O `setup-vm.sh` instala tudo
(e 1 GB de swap) e pode ser rodado de novo numa VM existente.

Procedimentos de segurança, recuperação, incidentes, monitoramento e LGPD:
[docs/SECURITY.md](docs/SECURITY.md).

## Estrutura

```
cmd/app/            main: serve | import | migrate-sqlite | claim-ledger | set-password | suspend-user | unsuspend-user
                    | delete-user | grant-admin | revoke-admin
internal/finance/   regras puras (meses, recorrências, resumo, fluxo de caixa) + testes
internal/db/        PostgreSQL, migrations embutidas, RLS por carteira, Store (dbtest: banco por teste)
internal/app/       a API do app: regras de negócio e validação (usada pela web e pelo MCP) + testes
internal/web/       handlers HTTP finos, login com Google (OIDC + PKCE), templates e estáticos embutidos
internal/mcpserver/ ferramentas MCP (finas, sobre internal/app) + teste em memória
internal/importer/  leitura da planilha .xlsx (stdlib) e conferência
deploy/             systemd, Caddy, backup (restic), setup da VM; monitoring/ (Alloy, alertas); selfhost/ (Docker, modo senha)
internal/metrics/   métricas Prometheus (rotas, ferramentas MCP, pool do banco), listener só local
```

## Roadmap

- Integração com Open Finance (o modelo já tem `source`/`external_id` nos lançamentos).

## Licença

MIT
