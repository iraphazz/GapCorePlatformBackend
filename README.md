# GapCore Platform — Backend

API do GapCore (CRM + Prospecção + Social). Front-end: repositório **GapCorePlatform**.
Estrutura do banco (migrations): repositório **GapCorePlatformDatabase**, importado aqui numa
versão fixa (veja o `go.mod`).

**Go + PostgreSQL, monolito modular.**

- 🔑 **Autenticação segura** — Argon2id, sessões em cookie `HttpOnly`, login com Google
- 🛡️ **Proteção por padrão** — CSRF, limite de tentativas por IP/conta, headers restritivos, HSTS
- 🗃️ **API REST** para CRM, Prospecção, Social e gestão de equipe/convites
- 🐘 **PostgreSQL** via `pgx`, sem ORM, com migrations versionadas
- 📬 **Integrações** — WhatsApp (WAHA, Meta ou API própria), webhooks de entrada/saída, importação de planilhas
- 🧱 **Monolito modular** — um deploy, um banco, pacotes isolados por domínio

## Por que esta arquitetura

| Critério | Escolha | Motivo |
|---|---|---|
| Desempenho | **Go** | Compilado, concorrência nativa, binário único de ~15 MB, baixo uso de memória. |
| Segurança | **Go stdlib + poucas dependências** | `net/http` maduro e auditado; só 3 dependências diretas (pgx, x/crypto, x/time) = superfície de ataque pequena. |
| Manutenção | **Monolito modular** | Um deploy, um banco, sem rede entre serviços. Cada área (`auth`, depois `crm`, `prospect`, `social`) é um pacote isolado com handler → service → store, espelhando os módulos do front. Dá para extrair um serviço no futuro sem reescrever. |
| Dados | **PostgreSQL** | Transações, integridade referencial, `citext`, JSONB e busca textual — tudo que um CRM precisa. SQL explícito com `pgx`, sem ORM. |

### Segurança já implementada

- **Senhas:** Argon2id (parâmetros OWASP), comparação em tempo constante; e-mails inexistentes
  custam o mesmo tempo que os existentes (não dá para descobrir quem tem conta).
- **Sessões no servidor**, não JWT: token aleatório de 256 bits num cookie `HttpOnly`,
  `SameSite=Lax`, `Secure` + prefixo `__Host-` em produção. O banco guarda só o **SHA-256** do token.
  Sessões são revogáveis (logout apaga) e deslizantes (renovam com o uso).
- **CSRF:** requisições que alteram estado exigem `Origin` na lista `ALLOWED_ORIGINS`.
- **Força bruta:** limite por IP e por conta no login (`429`).
- **Entrada:** JSON estrito (tamanho máximo, campos desconhecidos rejeitados).
- **Cabeçalhos:** `nosniff`, `X-Frame-Options: DENY`, CSP restritiva, `no-store`, HSTS em produção.
- **Google:** o navegador só recebe um código de uso único; o servidor troca pelo `id_token`
  com o client secret e valida emissor, audiência, expiração e e-mail verificado.
- **Servidor HTTP** com timeouts (proteção contra slowloris), desligamento gracioso e
  container *distroless* rodando como usuário não-root.

## Rodando em desenvolvimento

Pré-requisitos: Go 1.27+, Docker, GitHub CLI logado (`gh auth login`).

Uma vez por máquina — o módulo do banco é privado:

```bash
go env -w GOPRIVATE=github.com/Gapcore/*
gh auth setup-git      # deixa o git (e o Go) usar o login do GitHub CLI
```

```bash
cp .env.example .env
docker compose up -d db mailpit  # PostgreSQL em localhost:5433 + caixa de e-mail de teste
go run ./cmd/api                 # API em http://localhost:8080 (aplica as migrations)
```

O **Mailpit** recebe todo e-mail que a API envia (convites): abra http://localhost:8025.

Depois, no repositório do front: `npm run dev` → http://localhost:5173 (o Vite encaminha `/api`
para a API).

Tudo em containers: `GH_TOKEN=$(gh auth token) docker compose --profile full up -d --build`
(o token só é usado no build para baixar o módulo do banco e não fica na imagem).

### Empresas, papéis e usuários

Cada usuário pertence a **uma empresa** e tem **um papel**:

| Papel | Pode |
|---|---|
| `admin` (Administrador) | Tudo: convidar, mudar papéis, desativar, escolher quais papéis veem cada módulo. |
| `manager` (Gestor) | Ver a equipe e os convites; usar os módulos liberados para gestores. |
| `seller` (Vendedor) | Usar os módulos liberados para vendedores. |

A empresa tem os módulos contratados (`crm`, `prospect`, `social`, `world`); o admin escolhe quais papéis
veem cada um (tela **Equipe → Módulos**). O `/api/auth/me` devolve só os módulos que o usuário pode
abrir, e o front mostra apenas esses.

Não há cadastro público: pessoas entram **por convite** (tela **Equipe** no app, ou a API abaixo). O
convidado recebe um link por e-mail (válido por 7 dias), escolhe nome e senha — ou entra com o Google
usando o e-mail convidado. Sem `SMTP_HOST`, o link aparece na tela para o admin copiar e só vai para
o log.

Comandos de administração da plataforma (criar a empresa de um cliente e seu primeiro admin):

```bash
go run ./cmd/api create-company -name "Acme" -slug acme -modules crm,prospect
go run ./cmd/api create-user -company acme -role admin -email ana@acme.com -name "Ana" -password "senha-com-8+"
go run ./cmd/api set-modules -company acme -modules crm,prospect,social,world
```

(`-company` pode ser omitido quando só existe uma empresa.)

Usuário de desenvolvimento no banco local: `davi.teixeira@gapcore.com` / `gapcore123`
(admin da empresa **GapCore**; apenas para desenvolvimento).

### Login com Google

1. No [Google Cloud Console](https://console.cloud.google.com/apis/credentials), configure a
   **Tela de consentimento OAuth** (tipo *Externo*; em teste, adicione seu e-mail como usuário de teste).
2. **Criar credenciais → ID do cliente OAuth → Aplicativo da Web**, com
   `http://localhost:5173` em **Origens JavaScript autorizadas**.
3. Cole `GOOGLE_CLIENT_ID` e `GOOGLE_CLIENT_SECRET` no `.env` e reinicie a API.

O front descobre o Client ID sozinho por `GET /api/auth/config`. Quem pode entrar pelo Google:
contas já existentes com o mesmo e-mail (são vinculadas) e pessoas com **convite aberto** para o
e-mail que o Google confirmou (a conta é criada na empresa e no papel do convite). As antigas
`GOOGLE_AUTO_SIGNUP` / `GOOGLE_ALLOWED_DOMAINS` foram removidas: com várias empresas, não havia como
saber em qual empresa colocar uma conta nova.

## API

Erros sempre no formato
`{"error": {"code": "invalid_credentials", "message": "E-mail ou senha incorretos.", "field": "password"}}`.

| Método | Rota | Descrição |
|---|---|---|
| GET | `/api/health` | Status da API e do banco |
| GET | `/api/auth/config` | O que o login suporta (`google.enabled`, `google.clientId`) |
| POST | `/api/auth/login` | `{email, password, remember}` → `{user}` + cookie de sessão |
| POST | `/api/auth/google` | `{code, remember}` → `{user}` + cookie de sessão |
| GET | `/api/auth/me` | `{user, company, modules}` da sessão atual, ou `401` |
| POST | `/api/auth/logout` | Encerra a sessão (`204`) |
| GET | `/api/invites/{token}` | Público: para quem é o convite (`email`, `role`, `company`) |
| POST | `/api/invites/{token}/accept` | Público: `{name, password, remember}` → cria a conta + sessão |
| GET | `/api/home?range=day\|week\|month` | Números da home por módulo (`null` = sem dados ainda) |
| GET | `/api/team` | Admin/gestor: `{members, invites}` da empresa |
| POST | `/api/team/invites` | Admin: `{email, role}` → `{invite, link, emailSent}` |
| POST | `/api/team/invites/{id}/resend` | Admin: novo link e nova validade |
| DELETE | `/api/team/invites/{id}` | Admin: cancela o convite |
| PATCH | `/api/team/members/{id}` | Admin: `{role}` e/ou `{status: "active"\|"disabled"}` (desativar encerra as sessões) |
| GET | `/api/team/modules` | Admin: módulos da empresa e papéis que veem cada um |
| PUT | `/api/team/modules/{module}` | Admin: `{roles}` (admin sempre incluído) |

### CRM (`/api/crm`, módulo `crm`)

Vendedores só veem e mudam as **próprias** negociações; gestores e admins veem tudo. Contatos e
empresas são da empresa toda. Toda mudança grava um evento em `crm_events` (o histórico).

| Método | Rota | Descrição |
|---|---|---|
| GET | `/api/crm/bootstrap` | Funis + etapas, fontes, motivos de perda, pessoas e `seesAll`. Cria o funil padrão no primeiro acesso |
| GET | `/api/crm/deals?pipelineId&status&q&contactId&organizationId` | Negociações (busca sem acento por título, cliente ou telefone) |
| POST | `/api/crm/deals` | Cadastro rápido: `{contact:{name,phone}}` ou `{contactId}`, `valueCents`, e opcionais (`organization`/`organizationId`, `stageId`, `sourceId`, `expectedCloseOn`, `rating`, `ownerId`) |
| GET / PATCH | `/api/crm/deals/{id}` | Ler / alterar (etapa e ordem no quadro com `stageId` + `position`) |
| POST | `/api/crm/deals/{id}/win` · `/lose` · `/reopen` | Marcar venda, marcar perda (`{lossReasonId, note}`), reabrir |
| DELETE · POST | `/api/crm/deals/{id}` · `/restore` | Lixeira e **Desfazer** (o mesmo para contatos e empresas) |
| GET / POST / PATCH | `/api/crm/contacts[/{id}]`, `/api/crm/organizations[/{id}]` | Contatos e empresas (`?q=` busca) |
| POST | `/api/crm/organizations/{id}/enrich` | "Buscar dados": roda o auto-preenchimento agora |
| GET | `/api/crm/cnpj/{cnpj}` | Consulta o CNPJ na Receita (BrasilAPI) para preencher o formulário |
| GET · POST | `/api/crm/{deals,contacts,organizations}/{id}/timeline` · `/notes` | Histórico + anotações; nova anotação |

**Central de integrações** (admins e gestores):

| Método | Rota | Descrição |
|---|---|---|
| GET | `/api/crm/integrations` | Conexões, Receita ligada/desligada, prefixo do link, eventos e campos disponíveis |
| POST | `/api/crm/integrations` | `{kind: "webhook_in" \| "webhook_out", name, config}` — `webhook_in` devolve o `link` (mostrado uma vez) |
| PATCH / DELETE | `/api/crm/integrations/{id}` | Nome, `status` (`active`/`paused`), `config` (mesclado: `fieldMap`, `createDeal`, `stageId`, `sourceId`, `url`, `events`) |
| POST | `/api/crm/integrations/{id}/rotate` · `/test` | Gerar novo link · enviar aviso de teste |
| GET | `/api/crm/integrations/{id}/logs` | Últimos recebimentos/envios |
| PUT | `/api/crm/integrations/receita` | `{on}` liga/desliga o preenchimento pela Receita |
| POST | `/api/crm/import` | Linhas de planilha já mapeadas (até 500 por chamada) |
| POST | `/api/crm/preview-fields` | Como cada campo de um exemplo seria lido |
| POST | `/api/hooks/{token}` | **Público** (fora do CSRF; o token do link é a credencial, com limite por link): JSON (objeto ou lista de até 100) ou formulário |

**Intake** (`intake.go`) é o caminho único de entrada de dados externos (link, planilha e as próximas
integrações): reconhece campos por nome em português/inglês ("telefone", "whatsapp", "phone"…; o
mapeamento pode ser ajustado por conexão), encontra o cliente existente (id externo, telefone com ou
sem 55, e-mail, CNPJ, nome da empresa) em vez de duplicar, só completa campos vazios (com origem em
`filled_by`), não cria duas negociações para o mesmo cliente e fonte em 24 h, e guarda em anotação
tudo que não tem campo próprio. **Avisos** (`dispatch.go`): um laço em segundo plano entrega os
eventos de `crm_events` em ordem, com `X-GapCore-Signature: sha256=<HMAC do corpo>`, novas
tentativas de 30 s a 30 min e bloqueio de endereços de rede interna em produção (SSRF).

**WhatsApp** (`whatsapp*.go`, conexão `kind: "whatsapp"`, `config.provider`):

| Provedor | Como conecta | Recebe | Envia |
|---|---|---|---|
| `waha` — QR code | Servidor WAHA da plataforma (`WAHA_URL`, `WAHA_API_KEY`, `WAHA_WEBHOOK_BASE`; `docker compose --profile whatsapp up -d waha`). A tela mostra o QR e o status. Não oficial: evitar envios em massa. WAHA Core: um número por servidor. | webhook do WAHA (`message.any`, `message.ack`) | `/api/sendText` |
| `meta` — API oficial | ID do número + token (+ chave secreta do app, que valida `X-Hub-Signature-256`). O link responde à verificação `GET ?hub.challenge`. Mensagem livre só até 24 h após a última do cliente. | webhook da Meta | Graph API `/{phone-id}/messages` |
| `custom` — API própria | Evolution, Z-API, Twilio ou qualquer sistema: URL, cabeçalhos e corpo com `{{telefone}}`, `{{mensagem}}`, `{{nome}}`. | link da conexão; formatos comuns reconhecidos sozinhos, ou caminhos escolhidos na tela (`inPhone`, `inText`, `inName`) | a requisição configurada |

Quem escreve vira contato pelo telefone (com ou sem 55) e, se novo, pode ganhar uma negociação. Respostas
saem pela conexão por onde o cliente falou por último. Segredos (`accessToken`, `appSecret`,
`sendHeaders`) nunca voltam para o navegador.

| Método | Rota | Descrição |
|---|---|---|
| GET · POST | `/api/crm/integrations/{id}/whatsapp` · `/connect` · `/logout` · `/test` | Status/QR, gerar QR, desconectar, mensagem de teste |
| GET · POST | `/api/crm/contacts/{id}/messages` | Conversa do contato · enviar mensagem |
| GET | `/api/hooks/{token}` | Público: verificação de webhook da Meta |

**Auto-preenchimento (enriquecimento).** `crm.OrganizationEnricher` é uma fonte que completa uma
empresa sozinha; a primeira é `crm.Receita` (CNPJ → razão social, telefone, endereço, segmento…).
Roda em segundo plano ao salvar (salvar nunca espera a fonte externa). O store garante as regras
para qualquer fonte: **só preenche campos vazios**, nunca sobrescreve o que uma pessoa digitou,
marca a origem em `filled_by` e registra o evento `organization.enriched` (ator = a integração).
Quando alguém edita um campo, ele deixa de ser "preenchido automaticamente".

Login, Google e aceite de convite respondem o mesmo `{user, company, modules}` do `/me`.

## Estrutura

```
cmd/api/                     main: servidor + comandos create-company, create-user, set-modules
internal/
  config/                    variáveis de ambiente (+ .env em dev)
  platform/
    db/                      pool PostgreSQL + aplicação das migrations do GapCorePlatformDatabase
    httpx/                   JSON, formato de erro, middlewares, rate limit
    mail/                    envio de e-mail (SMTP; sem SMTP_HOST só registra no log)
  auth/                      identidade e acesso: usuários, empresas, papéis, módulos, sessões,
                             Google, aceite de convite; RequireUser/RequireRole/RequireModule
  team/                      equipe: listar, convidar, mudar papel, desativar, módulos × papéis
  home/                      GET /api/home: cada módulo registra seus números da home
  crm/                       CRM: funis, negociações, contatos, empresas, histórico,
                             auto-preenchimento (enrich.go) e números da home (home.go)
  server/                    monta os módulos num único http.Handler
```

### Adicionando um módulo (ex.: CRM)

1. `internal/crm/` com `model.go` (tipos + interface `Store`), `store_pg.go`, `service.go`
   (regras de negócio) e `handler.go` (`Routes(mux)`).
2. Tabelas numa nova migration no repositório **GapCorePlatformDatabase**
   (`migrations/0003_crm.sql`), publicada com uma tag (`v0.4.0`). Aqui:
   `go get github.com/Gapcore/GapCorePlatformDatabase@v0.4.0`. A API aplica as novas
   migrations sozinha ao iniciar.
3. Em `internal/server/server.go`, construa o módulo e registre as rotas com
   `authHTTP.RequireModule("crm")` (sessão válida + empresa tem o módulo + o papel pode usá-lo).
   Dentro do handler, `auth.UserFrom(ctx)` dá o usuário logado: **toda tabela de negócio tem
   `company_id` e toda consulta filtra por `UserFrom(ctx).CompanyID`**. Para regras por papel,
   `authHTTP.RequireRole(auth.RoleAdmin, auth.RoleManager)`.
4. Números da home: `homeHTTP.Register("crm", func(ctx, u, rng) (any, error) {…})`. O formato que o
   front espera está em `src/modules/<id>/home.ts` do repositório GapCorePlatform; enquanto o
   provider devolve `nil`, os widgets mostram "Sem dados ainda".

## Testes

```bash
go test ./...        # sem banco: usam um store em memória
```

No Windows com Controle de Aplicativo inteligente, os executáveis de teste (gerados na pasta temp)
podem ser bloqueados; rode num container:
`docker run --rm -v "$PWD:/src" -w /src golang:1.27-alpine go test ./...`.

A CI (`.github/workflows/ci.yml`) roda gofmt, `go vet`, testes com `-race` e build.

### CI e o módulo privado do banco

A CI precisa ler o repositório **GapCorePlatformDatabase**. Configure uma vez:

1. GitHub → Settings → Developer settings → **Fine-grained tokens** → *Generate new token*:
   *Resource owner* **Gapcore**, acesso só ao repositório `GapCorePlatformDatabase`, permissão
   **Contents: Read-only**. Um owner da organização precisa aprovar o token (Gapcore → Settings →
   Personal access tokens → Pending requests).
2. No repositório do backend: Settings → Secrets and variables → Actions → *New repository
   secret* chamado `GH_MODULES_TOKEN` com esse token
   (ou `gh secret set GH_MODULES_TOKEN -R Gapcore/GapCorePlatformBackend`).

## Produção (resumo)

- `APP_ENV=production` (força cookie `Secure`, HSTS e logs JSON).
- Sirva front e API **no mesmo domínio** atrás de um proxy reverso com HTTPS (`/api` → API),
  e ligue `TRUST_PROXY_HEADERS=true` só se esse proxy for seu.
- Com mais de uma instância, troque o rate limit em memória por Redis.
