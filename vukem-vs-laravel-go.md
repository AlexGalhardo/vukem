# Vukem × Laravel Go

Data da análise: 2026-12-28. Versões comparadas: **Vukem v0.49.0** e **Laravel Go (`go.laravel.com`) v0.7.0** ([repositório](https://github.com/laravel/go-framework), MIT; [site](https://laravel.com/go)).

## Conclusão

- **O Vukem não está atrás como framework web.** Ganha em contrato de API (OpenAPI, clientes gerados, schemas `z`), protocolos (GraphQL, gRPC, JSON-RPC, HTTP/3, MCP), segurança (passkeys, JWT, servidor OAuth 2.1, cliente HTTP anti-SSRF), painel admin, isolamento de dependências, `DispatchTx` transacional de verdade e progresso/cancelamento por job.
- **O Laravel Go ganha em orquestração de trabalho assíncrono** (cadeias, lotes, middleware de job, debounce, workflows duráveis, propagação de contexto para o job), em **utilitários de concorrência** (`task`), em **cache** (stale-while-revalidate, failover), em **IA e busca** e em alguns recursos de ORM (polimórficas, has-many-through, JSON, réplicas de leitura).
- **O que vale trazer primeiro** é pequeno e aditivo: `queue.RetryAfter`, um pacote `task`, ticks em processo, `cache.Flexible` e middleware de job. Depois, cadeias de jobs. Workflows e SDK de IA ficam para quando houver um segundo consumidor real.
- **Ressalva:** o Laravel Go é **beta** e a API ainda muda. O [guia de upgrade](https://github.com/laravel/go-framework/blob/v0.7.0/docs/upgrade.md) registra quebras em várias versões, e o [changelog](https://github.com/laravel/go-framework/blob/v0.7.0/CHANGELOG.md) mostra quatro versões entre 16 e 26 de dezembro de 2026. Copie ideias, não assinaturas.

## Método e limites

- Vukem: código local, `README.md`, `AGENTS.md`, `docs/architecture.md`, `docs/database.md`, `docs/subsystems.md`, `docs/stability.md` e `go doc`.
- Laravel Go: código, `docs/` e `go.mod` da v0.7.0, lidos em uma cópia local. Os caminhos prefixados com `lgo:` são relativos a esse [repositório](https://github.com/laravel/go-framework/tree/v0.7.0).
- **Não verificado:** nenhum dos dois frameworks foi executado para esta comparação; não há benchmark; a qualidade dos recursos do Laravel Go foi julgada pela documentação e pelas assinaturas, não por uso. "Não encontrado" significa busca por várias grafias em código Go e Markdown, não prova de inexistência em pacotes externos.
- A coluna "Melhor implementado" é **opinião**; as colunas de recurso são **fatos** com o caminho de evidência.

## Comparação por área

### Filas e trabalho em segundo plano

| Recurso | Vukem | Laravel Go | Melhor implementado | Por quê |
| --- | --- | --- | --- | --- |
| Jobs tipados | Sim: `Kind()` + `queue.Handle` (`queue/queue.go`) | Sim: struct com `Handle(ctx)` (`lgo: queue/job.go`) | Empate | Vukem registra o handler explicitamente; o Laravel Go é mais curto |
| Drivers | sync, memory, database; Redis por `drivers/redis` | sync, database, Redis, SQS, Cloud (`lgo: docs/queues.md`) | Laravel Go (variedade) | SQS e filas gerenciadas não existem no Vukem |
| Enfileirar dentro da transação | `DispatchTx` grava o job **na mesma transação** com o driver database (`queue/queue.go`) | `Dispatch` espera o commit e só então envia (`lgo: queue/queue.go`, `dispatchAfterCommit`) | **Vukem** | No Laravel Go, se o envio falhar depois do commit, o dado fica gravado e o job não entra na fila (a doc admite; o erro volta para quem chamou) |
| Jobs únicos | `queue.Unique(key)` pela chave primária da tabela; o driver Redis recusa (`queue/queue.go`) | `Unique`/`UniqueFor` por lock de cache, em qualquer conexão (`lgo: queue/unique.go`) | Empate | Vukem não tem janela de corrida; o Laravel Go cobre mais drivers e permite TTL |
| Debounce | Não encontrado | `DebounceFor` + `MaxWait` (`lgo: queue/debounce.go`) | Laravel Go | |
| Retentativas | 3 por padrão, `Backoff`, `Jitter`, `ErrPermanent` (`queue/queue.go`) | 1 tentativa por padrão, `Backoff`, `RetryFor`, `MaxErrors` (`lgo: docs/queues.md`) | Empate | Padrões diferentes |
| Atraso escolhido pelo erro (ex.: `Retry-After`) | **Não**: o backoff depende só do número da tentativa (`queue/queue.go`, `process`) | `queue.Release(delay)` (`lgo: docs/queues.md`) | Laravel Go | Importa para APIs com rate limit |
| Middleware de job | Não; dá para decorar a função do handler à mão | `queue.Middleware` por job (`lgo: docs/queues.md#job-middleware`) | Laravel Go | |
| Cadeias | Não encontrado | `queue.NewChain(...).Catch(...)` (`lgo: queue/chain.go`) | Laravel Go | |
| Lotes | Não encontrado | `queue.NewBatch` com `Then`/`Catch`/`Finally`, progresso e cancelamento (`lgo: queue/batch.go`) | Laravel Go | |
| Progresso de um job | `queue.Progress` + `WithProgress` (`queue/control.go`) | Não encontrado por job; só o percentual do lote | **Vukem** | |
| Cancelar um job em execução | `Queue.Cancel(id)`, só no mesmo processo (`queue/control.go`) | Não encontrado por job; só `CancelBatch` | **Vukem** | |
| Workflows duráveis | Não encontrado | `workflow.Run`: `Step`, `Sleep`, `WaitFor`, `Inbox` (`lgo: workflow/run.go`, `docs/workflows.md`) | Laravel Go | É a maior diferença de capacidade |
| Contexto propagado ao job | Não: `queue.Message` não tem metadados; `tenancy.With` é manual | Valores de log e ocultos acompanham o job (`lgo: docs/context.md`) | Laravel Go | |
| Trabalho após a resposta | Listeners assíncronos (`events.OnAsync`) | `laravel.Background`/`r.Background`, drenado no shutdown (`lgo: background.go`) | Laravel Go (ergonomia) | |

### Agendamento e concorrência

| Recurso | Vukem | Laravel Go | Melhor implementado | Por quê |
| --- | --- | --- | --- | --- |
| Cron no processo, sem sobreposição, um servidor | Sim (`schedule/schedule.go`) | Sim (`lgo: docs/scheduling.md`) | Empate | |
| Intervalo menor que 1 minuto | Não: `Every` exige minutos inteiros (`schedule/schedule.go`) | `EverySecond`, `EveryTenSeconds` etc. | Laravel Go | |
| Tick por processo, com execução final no shutdown | Não pronto; montável com `WithRunner` e `App.OnShutdown` | `Ticks` (`lgo: ticks.go`, `docs/tasks.md`) | Laravel Go | `cache.Buffer` do Vukem pede flush manual |
| Utilitário de concorrência | Não encontrado (`sync.WaitGroup` da stdlib) | `task.Run`, `Both`, `First`, `Map`, `Each`, `Timeout`, `Go` (`lgo: task/task.go`) | Laravel Go | Cancela os irmãos no primeiro erro e converte panic em erro |
| Quota de CPU do contêiner | `cpu.Count()` e `cpu.Limit()` (`cpu/`) | Não encontrado | **Vukem** | |
| Subprocessos | `contrib/engine`: ambiente limpo, limites, kill da árvore | `process` (`lgo: docs/processes.md`) | Vukem para código não confiável | Limites de recurso (no macOS não há) |

### Banco de dados e ORM

| Recurso | Vukem | Laravel Go | Melhor implementado | Por quê |
| --- | --- | --- | --- | --- |
| SQLite puro Go, PostgreSQL, MySQL/MariaDB | Sim; drivers em módulos separados | Sim, no mesmo módulo (`lgo: go.mod`) | Vukem | Menos dependências para quem não usa |
| MongoDB, Turso | Sim (`drivers/mongo`, `drivers/turso`) | Não encontrado | Vukem | |
| Query builder tipado | `orm.Query[T]` genérico, coluna validada contra o modelo | `model.Query[T]` e `db.Table` | Empate | O Laravel Go tem mais cláusulas (uniões, datas, full-text, vetores; `lgo: docs/queries.md`) |
| Relações has-one, has-many, belongs-to, muitos-para-muitos | Sim (`orm/relation.go`, `orm/pivot.go`) | Sim | Empate | |
| Polimórficas e has-many-through | Não (`docs/database.md`, "Not supported yet") | Sim (tags `morph_*`, `has_many_through`) | Laravel Go | |
| Limite por pai no eager load | Não | `LimitPer` | Laravel Go | |
| Predicados em coluna JSON | Não; há o tipo `orm.JSON[T]` e SQL cru | `->`, `WhereJSONContains`, `WhereJSONLength` (`lgo: docs/queries.md#json-columns`) | Laravel Go | |
| Réplicas de leitura | Não; `database.Manager` é só um registro de conexões | `DB_READ_HOSTS`, leitura após escrita no primário (`lgo: docs/database.md`) | Laravel Go | |
| Lock otimista | `orm:"version"` e `orm.ErrStale` | Não encontrado | **Vukem** | |
| N+1 | Sem lazy loading **e** detector no `devtools` | Sem lazy loading | Vukem | |
| Migrations | Builder, rebuild no SQLite, `migrate:check`, `migrate:diff`, `db:pull` | Builder, dumps de schema | Vukem | `diff` e `pull` |

### Cache, e-mail, notificações e armazenamento

| Recurso | Vukem | Laravel Go | Melhor implementado | Por quê |
| --- | --- | --- | --- | --- |
| Cache com proteção de stampede | `cache.Remember` junta chamadas simultâneas no processo (`cache/cache.go`) | `cache.Remember` não junta; a doc manda usar lock (`lgo: docs/cache.md`) | **Vukem** | |
| Stale-while-revalidate | Não | `cache.Flexible` (`lgo: cache/context.go`) | Laravel Go | |
| Failover de cache | Não | `CACHE_STORE=failover` (`lgo: cache/failover.go`) | Laravel Go, com ressalva | Locks não fazem failover, e valores não são copiados |
| Transportes de e-mail | SMTP, Resend, Mailtrap, log, array | Resend, SES, failover, log; SMTP não encontrado (`lgo: docs/mail.md`) | Empate | SMTP de um lado, SES e failover do outro; o Vukem cifra o payload do e-mail na fila |
| Canais de notificação | database, broadcast, mail, Telegram (`notify/`); canal próprio é uma função | database, mail, SMS (Telnyx), Slack com botões (`lgo: sms/`, `slack/`) | Laravel Go | SMS é não-objetivo declarado no Vukem (`docs/subsystems.md`) |
| Disco local e S3 | Sim; S3 sem SDK | Sim; disco read-through e URLs temporárias | Empate | |
| Uploads retomáveis, antivírus | Sim (tus, direct-to-S3, scan) | Não encontrado | **Vukem** | |
| Feature flags | Tipadas, com admin e auditoria | Com escopos e valores ricos | Empate | |

### HTTP, API e protocolos

| Recurso | Vukem | Laravel Go | Melhor implementado | Por quê |
| --- | --- | --- | --- | --- |
| Validação | Schemas `z` (estilo Zod), exportáveis para JSON Schema, TS e Zod | `Rules()` com ponteiro para o campo, erro de grafia não compila | Vukem para APIs; Laravel Go na leveza | |
| Route model binding | Não; `c.ParamInt` + `orm` | `model.FromRoute[T]` | Laravel Go | |
| OpenAPI 3.1 e clientes Go/TS gerados | Sim (`openapi/`, `apidocs/`) | Não encontrado | **Vukem** | |
| GraphQL, gRPC, JSON-RPC, HTTP/3 | Sim (`contrib/`, `jsonrpc/`) | Não encontrado | **Vukem** | |
| MCP e OAuth 2.1 para proteger MCP | `mcp/`, `oauth/`, `vukem boost:install` | Não encontrado servidor MCP; há skills de agente | **Vukem** | |
| Idempotency keys | Sim (`api/`) | Não encontrado para requisições recebidas | Vukem | |
| Cliente HTTP | `httpclient.Safe` (anti-SSRF), retry, circuit breaker, throttle | Retry com `Retry-After`, fakes; anti-SSRF e breaker não encontrados | **Vukem** em segurança | |

### Autenticação e segurança

| Recurso | Vukem | Laravel Go | Melhor implementado | Por quê |
| --- | --- | --- | --- | --- |
| Sessão, tokens de API, verificação de e-mail, reset, 2FA TOTP | Sim (`auth/`) | Sim (`lgo: auth/`, `docs/two-factor-authentication.md`) | Empate | |
| Passkeys (WebAuthn) e JWT/JWKS | Sim (`auth/webauthn`, `auth/jwt`) | Não encontrado | **Vukem** | |
| Login social | Google, GitHub, Apple, LinkedIn, X, OIDC genérico | Google, GitHub, Microsoft | Vukem | |
| Testes de segurança como contrato | `TestSecurity_*` obrigatório por padrão (`AGENTS.md`) | Não encontrado como regra | Vukem | |

### Frontend

| Recurso | Vukem | Laravel Go | Melhor implementado | Por quê |
| --- | --- | --- | --- | --- |
| Inertia (deferred props, SSR) | Sim (`inertia/`) | Sim, mais **live props** e polling (`lgo: docs/inertia.md`) | Laravel Go | |
| HTMX, templ, views tipadas | Helpers de htmx, templ, `view:check` | Views com fragments usáveis com htmx; sem pacote de helpers (`lgo: docs/views.md`) | **Vukem** | |
| Tempo real | SSE, broadcast, WebSocket com protocolo próprio | Reverb em Go, protocolo Pusher, compatível com Laravel Echo | Laravel Go (ecossistema de cliente) | |
| Metadados `<head>` | Não encontrado como pacote; há sitemap, `robots`, `llms.txt`, SSG | Pacote `head` com JSON-LD | Empate | Cada um cobre uma parte de SEO |

### IA e busca

| Recurso | Vukem | Laravel Go | Melhor implementado | Por quê |
| --- | --- | --- | --- | --- |
| SDK de IA (texto, agentes, tools, imagem, áudio, transcrição, embeddings) | Não | `ai/` com Anthropic, OpenAI, Gemini, ElevenLabs, xAI, Ollama e outros (`lgo: docs/ai.md`) | Laravel Go | O escopo é enorme e muda a cada release de provedor |
| Busca full-text e semântica | Só tabela virtual FTS5 (`schema.VirtualTable`) | `search/`: banco, Meilisearch, Typesense, Turbopuffer, híbrida | Laravel Go | |

### Operação, testes, dependências e estabilidade

| Recurso | Vukem | Laravel Go | Melhor implementado | Por quê |
| --- | --- | --- | --- | --- |
| Tracing OpenTelemetry | Opt-in (`drivers/otel`) | Automático, inclusive cache e jobs | Laravel Go na conveniência; Vukem no peso | |
| Painéis: admin, devtools, studio, `bench` | Sim | Não encontrado | **Vukem** | |
| Testes | `vukemtest`, `FakeClock`, fakes de fila e eventos, `RefreshDatabase` | Fakes por subsistema, `client.Travel`, banco por teste | Laravel Go (cobertura de fakes) | |
| Dependências do core | 3 diretas (`go.mod`); o resto em módulos | Um módulo só com pgx, MySQL, Redis e OTel (`lgo: go.mod`) | **Vukem** | |
| Estabilidade | 0.x, com política para 1.0 e gate `apidiff` | Beta, quebras documentadas | **Vukem** | |

## O que trazer para o Vukem

Ordem por **valor ÷ esforço** (opinião). Esforço: S = até 2 dias, M = até 1 semana, L = várias semanas. Todas as assinaturas são **esboços**, não código existente. Todas seguem as regras do Vukem: `net/http`, sem globais, sem DI por reflexão, stdlib primeiro, core sem importar `drivers/` nem `contrib/`.

| # | Item | Onde | Esforço | Risco de compatibilidade | Transylo |
| --- | --- | --- | --- | --- | --- |
| 1 | `queue.RetryAfter` | `queue/` | S | Baixo (aditivo) | **Usa primeiro** (transcrição com 429) |
| 2 | Pacote `task` | `task/` (novo) | S | Nenhum (pacote novo) | **Usa primeiro** (chunks e lotes em paralelo) |
| 3 | Ticks em processo | `boot.go` | S | Nenhum | Limpeza de resultados expirados |
| 4 | `cache.Flexible` | `cache/` | S | Baixo | Pouco |
| 5 | Middleware de job | `queue/` | S | Baixo | Rate limit por provedor de IA |
| 6 | Cadeias de jobs | `queue/` | M | **Médio** (formato da tabela `jobs`) | Extrair áudio → transcrever → resumir |
| 7 | Propagação de contexto | `queue/` | M | **Médio** (formato da tabela) | Request id e usuário nos logs |
| 8 | Lotes | `queue/` | M–L | Médio (tabelas novas) | "Converter 200 arquivos" |
| 9 | Debounce | `queue/` | S–M | Médio (muda o contrato de driver) | Pouco |
| 10 | `has-many-through` e `WhereJSON` | `orm/` | M | Baixo | Não |
| 11 | Failover de e-mail | `mail/` | S | Baixo | Não |
| 12 | Workflows | `contrib/workflow` | L | Baixo para o core | Não por enquanto |

### 1. `queue.RetryAfter`

```go
// Ainda consome uma tentativa; ignorado pelo driver sync.
return queue.RetryAfter(wait, fmt.Errorf("transcribe chunk %d: %w", n, err))
```

`process` detecta o erro com `errors.AsType` e usa `wait` no lugar do backoff ao chamar `Release`, que já grava `AvailableAt`. Nenhuma mudança de esquema nem de `Driver`.

### 2. Pacote `task`

```go
parts, err := task.Map(ctx, chunks, cpu.Count(), func(ctx context.Context, c Chunk) (Part, error) {
	return transcribe(ctx, c)
})

err = task.Run(ctx, loadUsers, loadOrders) // o primeiro erro cancela os outros
```

Só stdlib (`sync.WaitGroup.Go`, `context.WithCancelCause`), com `recover` transformando panic em erro. `golang.org/x/sync/errgroup` resolve parte disso, mas não está na lista de dependências permitidas e não converte panic em erro.

### 3. Ticks

```go
vukem.WithRunner("flush-views", vukem.Tick(10*time.Second, flushViews, vukem.TickOnStop()))
```

`Tick` devolve um `Runner` comum, então não há subsistema novo. O intervalo conta a partir do fim da execução anterior, sem sobreposição.

### 4. `cache.Flexible`

```go
n, err := cache.Flexible(ctx, c, "posts:count", 5*time.Minute, 10*time.Minute, countPosts)
```

Guardar em um espaço de chaves próprio, para não mudar o formato que `Remember` já grava. A atualização em segundo plano precisa ser drenada no shutdown (`App.OnShutdown`) e reaproveitar o agrupamento de chamadas que `Remember` já tem.

### 5. Middleware de job

```go
queue.Handle(h.Transcribe, queue.Use(
	queue.Throttle(limiter, "openai"),      // devolve RetryAfter quando estourar
	queue.WithoutOverlapping(appCache, key),
))
```

`type Middleware func(ctx context.Context, next func(context.Context) error) error`. Como `WithProgress`, é opção de handler, não de dispatch. Os helpers usam `ratelimit` e `cache`, que já são do core. **Honestidade:** hoje já dá para envolver a função do handler; o ganho real é padronizar.

### 6. Cadeias

```go
err := q.DispatchChain(ctx, queue.Chain(Extract{ID: id}, Transcribe{ID: id}, Summarize{ID: id}),
	queue.OnQueue("media"))
```

Os passos restantes viajam com a mensagem (coluna nova, seguindo o precedente da coluna `seq`). Como em `Unique`, um driver que não declare suporte deve **falhar fechado** em vez de descartar a cadeia. Com o driver database, o `Ack` do passo e o envio do próximo devem ficar na mesma transação.

### 7. Propagação de contexto

```go
vukem.WithQueuePropagator(queue.Propagator{
	Key:     "tenant",
	Extract: tenantFromContext, // func(context.Context) (string, bool)
	Inject:  tenancy.With,      // adaptado para string
})
```

Registro explícito, sem globais. Precisa de coluna de metadados. Nunca propagar segredo em claro.

### 8. Lotes

```go
id, err := q.DispatchBatch(ctx, queue.Batch{Jobs: jobs, Then: Notify{}, AllowFailures: true})
status, err := q.BatchStatus(ctx, id) // Total, Pending, Failed
```

**Ressalva:** o Transylo já guarda uma linha por conversão. Um `group_id` na tabela dele resolve o "3 de 200" sem tocar no framework. Só vale no Vukem se outro app pedir.

### 9 a 12

- **Debounce:** `queue.Debounce(key, 30*time.Second)`. No driver database exige atualizar o job pendente, ou seja, um método opcional novo no driver.
- **ORM:** começar por `WhereJSON("options", "language", "=", "pt")` com os três dialetos no `database/dbtest`, e `has-many-through`. Polimórficas brigam com o princípio de tipagem do ORM (`docs/database.md`, "Design principles"): adiar.
- **Failover de e-mail:** `mail.Failover(primary, backup)`, trocando **só** quando o erro garante que nada foi enviado, para não duplicar.
- **Workflows:** módulo `contrib/workflow` sobre `queue` e `database`, com `Step` e `Sleep`. É o item mais caro e o mais fácil de errar (determinismo, mudança de código com execuções em andamento). Fazer só com um caso de uso concreto.

### Compatibilidade

O Vukem é usado por outros apps do dono, então:

- Itens 1 a 5 são aditivos e podem sair em qualquer minor.
- Itens 6, 7 e 9 tocam a tabela `jobs` e/ou a interface de driver. `docs/stability.md` inclui os formatos em disco no compromisso de estabilidade. Usar coluna opcional, criada por `CreateTables` e por `queue.Migrations`, e interface opcional no driver, nunca método obrigatório novo.
- Fazer esses três **antes** de marcar `v1.0.0` sai mais barato.

## O que NÃO trazer e por quê

| Recurso | Motivo |
| --- | --- |
| Funções que leem a aplicação do `context` (`services.From`, `model.Create(ctx)`, `cache.Put(ctx)`) | Contraria "sem globais, dependências explícitas"; no Vukem o receptor é visível |
| SDK de IA no core | Superfície enorme, preços e modelos mudam toda semana, e o core ganharia um compromisso de estabilidade que não dá para cumprir. Escrever a interface de transcrição no Transylo; promover a `contrib/` só com um segundo consumidor |
| Drivers Meilisearch, Typesense, Turbopuffer | Nenhum app conhecido pede; FTS5 cobre o Transylo |
| Módulo único com todos os drivers | Seria regressão |
| SQS, filas gerenciadas, integrações com nuvem proprietária | Sem demanda; se vier, é um `drivers/sqs` |
| Slack com botões e SMS no core | `notify.Channel` é uma função; cada app escreve o seu |
| Failover de cache | Sessões, flags e locks atrás de um cache que troca sozinho geram estado inconsistente e difícil de diagnosticar |
| `Tries = 1` por padrão, nomes e convenções Artisan | Mudança de comportamento sem ganho |

## Onde o Vukem já é melhor

1. **`DispatchTx` de verdade:** job e dado entram na mesma transação com o driver database.
2. **Progresso e cancelamento por job**, o que o Transylo precisa.
3. **Contrato de API:** OpenAPI, clientes gerados e schemas `z`.
4. **Protocolos:** GraphQL, gRPC, JSON-RPC, HTTP/3, MCP e servidor OAuth 2.1.
5. **Segurança:** passkeys, JWT, anti-SSRF, padrões com teste obrigatório.
6. **Módulos separados** e core com três dependências diretas.
7. **Ferramentas:** admin, devtools com detector de N+1, studio, `bench`.
8. **Estabilidade:** política escrita e gate de API, contra um framework em beta.

## Correções ao primeiro levantamento

- "Não tem helper de concorrência, ticks, cadeias, lotes, middleware, debounce, IA, busca, Slack, SMS, SQS, réplicas, polimórficas, has-many-through, SWR, failover, predicados JSON" no Vukem: **confirmado**, com duas nuances: há FTS5 como tabela virtual, e há `cache.Remember` com proteção de stampede.
- "Laravel Go não tem OpenAPI, GraphQL, gRPC, JSON-RPC, HTTP/3, passkeys, JWT, admin, sitemap, lock otimista, servidor MCP": **confirmado** pela busca.
- "Laravel Go não tem detecção de N+1": correto como **detector**, mas ele evita N+1 por não ter lazy loading, como o Vukem.
- MCP aparece no Laravel Go apenas como exemplo de tool dinâmica **consumida** por um agente (`lgo: docs/ai.md`).

## Atrito encontrado na documentação do Vukem

- `docs/database.md`, "Not supported yet" (conferido na v0.40.0) lista como ausentes o rebuild no SQLite, a troca de tipo de coluna, a leitura de schema, a migration por diff e o Turso, que já existem.
- `docs/subsystems.md`, "Queue", se contradiz: um item diz que não há progresso nem cancelamento, o seguinte documenta `queue.Progress` e `Cancel`, e um terceiro afirma que progresso não é recurso da fila.
- `README.md` fala da promessa de compatibilidade "Vukem 1.x" com a versão publicada em 0.49.0.
- `docs/architecture.md` diz que os runners sobem sob um `errgroup`; não há `errgroup` no código.
