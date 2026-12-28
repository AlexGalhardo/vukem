# STATUS

Contexto para continuar em outra sessão ou em outro computador, sem depender da conversa anterior. **Última atualização: 2026-12-28, 16:36.**

Este arquivo é um retrato do momento em que foi escrito. Antes de agir, rode os comandos de "Como retomar".

## Em uma frase

Evoluir em paralelo o **Transylo** (antigo vukem-tools, caixa de ferramentas de arquivos para desktop e web) e o **Vukem** (framework Go em que ele é feito). O pedido original está em `TODO.md`.

**Nenhum agente ficou rodando e nenhum trabalho ficou pela metade:** tudo o que foi feito está commitado e enviado para os PRs (`#250` no Vukem e `#63` no Transylo).

## Comece por aqui: fechar o PR #250 do Vukem

O dono quer ser avisado quando estiver 100% pronto. Ele faz o merge por rebase, sai a release `0.50.0`, o Transylo passa a usar essa versão e vira o foco.

### O que foi concluído no PR #250

- **Todos os 23 planos do Laravel Go (`001` a `023`) estão implementados, revisados e commitados** em `release/v0.50.0`:
  - `001`–`015`, `016` (`b18cb490`), `019` (`f27378d4`), `020` (`f579b49d`), `021` (`6c4a3a1a`) — todos auditados.
  - `018` protocolo Pusher Channels v7 (`313602b2`) em `drivers/websocket` (HMAC-SHA256 em tempo constante, `Origin`, rate limit, canais públicos/privados/presence, `GOWORK=off` verde).
  - `017` Inertia v3 `liveProps` + guia `usePoll` (`d6a361ff`) em `inertia/`.
  - `023` Read replicas (`ba97d6bd`): `DB_READ_URLS`, `WithReadReplicas`, `WithPrimary`, `WithStickyReads`, `(*DB).Primary()` aplicado nos stores do framework, failover com cooldown.
  - `022` Relações polimórficas (`3ec3c0ef`): `MorphMany`, `MorphOne`, `Morpher`, `MorphParent` tipado fail-closed, `openapi/schema.go` e `database/dbtest/morph.go`.
- **Todos os 9 feedbacks do `vukem-feedback.md` (`TL-1` a `TL-9`) estão corrigidos na branch do PR #250:**
  - `TL-1` (`70ee6dd7`), `TL-2` (`931577c5`), `TL-3` (`f27378d4`), `TL-4` (`6913523b`).
  - `TL-5` (`8f699a3b`): seção Stability do `README.md` alinhada com pré-1.0.
  - `TL-6` (`332ed92b`): `docs/architecture.md` descreve o ciclo real de `boot.go` (sem `errgroup`).
  - `TL-7` (`cbc156f2`): `codegen:client` grava `-prefix` no header TS/Go e o cita no erro de `-check`.
  - `TL-8` (`55adf806`): `vukem.WithOpenAPIHook` compartilhado entre `/openapi.json`, `openapi:export` (agora com `-o`) e `codegen`.
  - `TL-9` (`004aafa5`): `auth.RememberStore` exporta `Issue`, `Redeem`, `RedeemWithVersion`, `Revoke`, `RevokeAll` e `Now`.
- **Correções de CI e UX feitas no PR #250:**
  - `5cc2c050`: `queue/database.go` e `queue/database_debounce.go` detectam conflito de PK no MySQL/MariaDB via `UniqueViolation` sob `clientFoundRows=true` (corrige falhas de `Debouncer` e `DispatchTxFollowsTheTransaction` no CI do MySQL 8.4 / MariaDB 11.8).
  - `21de3009`: `orm.JSON[T].Value()` usa `SetEscapeHTML(false)` (corrige `contains markup` no MariaDB 11.8).
  - `332d7bcf`: removidos os 5 hard tabs em blocos SQL de `docs/database.md` (`Lint (Markdown)`).
  - `328edf9c`: corrigidos todos os 67 apontamentos de `golangci-lint` (`bodyclose`, `errcheck`, `fatcontext`, `gocognit`, `gocritic`, `golines`, `modernize`, `musttag`, `nilerr`, `perfsprint`, `revive`, `sqlclosecheck`, `staticcheck`, `thelper`, `unparam`) sem adicionar nenhum `//nolint`.
  - `d6bc9dc6`: abas de exemplos de código da landing page (`site/src/pages/index.astro`) agora quebram em linhas (`flex-wrap`) sem scroll horizontal oculto.
  - `f1e394f0`: `contrib/workflow` adicionado na matriz semanal do `.github/workflows/vuln.yml`.
  - `site/content/last-updated.json` atualizado com `bun run last-updated`.

### O que ainda falta antes do merge do PR #250

1. **Remover arquivos de trabalho da raiz do Vukem antes do merge:** `STATUS.md`, `features.md` e `vukem-vs-laravel-go.md` foram incluídos temporariamente na branch `release/v0.50.0` a pedido do dono para puxar em outro computador; remover antes do merge final na `main`.
2. **Módulos que usam API do core ainda não publicada (`modcheck`, `OpenTelemetry driver`, `API compatibility`):** `contrib/workflow` (usa `queue.Carried`/`queue.ErrValuesLost`) e `drivers/otel` (usa `cache.Observer`/`queue.Propagator`/`vukem.Instrumentation.Cache`) exigem core `v0.48.0`/`v0.49.0` no `go.mod`, então falham com `GOWORK=off` até `v0.50.0` existir no proxy Go. Ver `vukem/docs/tooling.md` ("Release order for multi-module changes: core -> update drivers' go.mod -> tag drivers") e decidir se o core `v0.50.0` sai antes das mudanças desses dois módulos ou com ajuste de sequência.
3. **Conferir o CI verde do novo push** (especialmente `MySQL driver`, `Lint (Go)`, `Lint (Markdown)`, `Test (ubuntu/windows/macos)` — re-rodar jobs macOS se der timeout de runner).
4. **Changelog:** regenerar a seção `0.50.0` do `CHANGELOG.md` com `git-cliff` (`go run ./internal/tools/release -prepare v0.50.0` no computador que tiver `git-cliff` instalado), pois entraram todos os planos e correções depois do `chore(release): v0.50.0` inicial.
5. **Conferir limite de 100 commits do rebase merge no GitHub:** se o PR #250 passar de 100 commits, o GitHub recusa `gh pr merge --rebase` (ver `vukem/docs/maintenance.md`).
6. **Avisar o dono.** Não fazer o merge.

## Transylo: UI nativa em `internal/desktopui`

Estado em `feat/transylo` (PR [#63](https://github.com/AlexGalhardo/transylo/pull/63), tudo enviado até `827bfed`):

| # | Item | Estado |
| --- | --- | --- |
| 1 | A janela nova tinha substituído a antiga com 5 das 54 ferramentas | `138df39`: `cmd/desktop` é a antiga (Wails), e a nativa é `cmd/transylo-desktop` |
| 2 | Trava de instância única | `bf2669d` |
| 3 | "Lembrar de mim" falsificável, e dados de uma conta visíveis para outra | `80144c0` (auditado: SHA-256 + `SessionVersion`, tempo constante, cofre do sistema, rate limit) |
| 4 | Conversões e histórico fora do pipeline e do SQLite | `e9944f0` (auditado: usa ingestão, validação, fila e histórico SQLite do app web) |
| 5 | Conversor de dados sem limites e sem aviso de fórmulas em CSV | `9e3131d` |
| 6 | Tradução: pt-BR, inglês e espanhol, com teste que falha se faltar uma chave | `fffd7b0` (catálogo zero-dep `en`/`pt-BR`/`es`, troca reativa via `ui.DynamicOn`, teste de paridade de chaves e verbos `fmt` + `ui.Tester`) |
| 7 | Fontes embutidas, changelog embutido, páginas reais de PDF | `827bfed` (`changelog_embed.go` embutido, `fonts.go` plug-and-play com `//go:embed fonts/*` pronto para receber `.ttf`/`.otf` OFL de Inter e Liberation Mono, contador real de PDF 1.5/ObjStm + `qpdf --show-npages`) |
| 8 | Usar todos os núcleos por padrão | `d57a806` |

- **O app nativo abre numa janela real e o QA `go run ./rpa` passa** (`first-run`, `theme`, `settings`, `sign-in`).
- **Falta no Transylo:**
  - Baixar/adicionar os arquivos `.ttf`/`.otf` OFL de Inter e Liberation Mono em `internal/desktopui/fonts/` (hoje o carregador usa fallback seguro para fontes do sistema porque nenhum `.ttf`/`.otf` redistribuível estava no disco).
  - Comparar capturas do `rpa/` com `design/v1` e criar cenários para imagem, PDF, vídeo, dados e histórico.
  - Telas faltantes para paridade: 2FA, código de recuperação, lista de backup codes, download de mídia, transcrição, assistentes (MCP), atualização, tela cheia com barra de ícones e tela genérica para todas as ferramentas do catálogo.
  - Atualizar `docs/desktop-mygo.md`, `AGENTS.md` e `README.md` sobre o desktop.
  - Revisar `resources/js/lib/dev/convert.ts` na versão web (fórmulas em CSV, células sobrando, nomes XML inválidos).
- **Só trocar a janela antiga pela nativa quando houver paridade.**

## Decisões do dono (não perguntar de novo)

1. **Vukem:** tudo vai para o PR [#250](https://github.com/AlexGalhardo/vukem/pull/250), branch `release/v0.50.0`. Não abrir outros PRs. O merge é do dono.
2. **CI/CD:** features primeiro. O CI é a última tarefa antes do merge.
3. **Laravel Go:** trazer tudo o que ele faz melhor, menos a seção "O que NÃO trazer" de `vukem-vs-laravel-go.md`.
4. **Planos:** cada feature nova do Vukem tem um arquivo em `vukem/plans/`.
5. **Transylo:** a versão web continua e evolui junto com a desktop. Nada de web é removido. O estado antigo está na branch `legacy`.
6. **UI desktop:** nativa em Go, com o pacote `ui` do MyGo `1.0.0-beta.17`, sem webview. Telas de `transylo/design/v1` aprovadas. MyGo é a única pre-release permitida; trocar pela estável quando sair.
7. **Identidade:** A, Cobalt + Route (`#86abff` no escuro, `#2450c4` no claro, um T cuja barra é uma seta).
8. **Rust:** só com confirmação, caso a caso. **Confirmado:** vtracer (imagem colorida para SVG), binário pronto, versão e checksum fixos, como subprocesso.
9. **Dependências:** atualizar tudo para a última versão estável nos dois projetos, no final. Go 1.27.5 já está nos dois.
10. **Bun 1.5 obrigatório** nos dois sites. Feito nos dois repositórios e nesta máquina.
11. **Sites:** `alexgalhardo.github.io/vukem` e `alexgalhardo.github.io/transylo`. Já no código, só entram no ar com o merge. O domínio próprio volta depois.
12. **Novas dependências:** perguntar antes.
13. **Agentes:** três seniores em paralelo, e a sessão principal planeja, revisa, corrige e faz os pushes.
14. **Push do Transylo:** o hook do repositório exige gcc, que não existe nesta máquina. O dono autorizou `--no-verify` só no push e só em branches, nunca na `main`. Comando do dono: `git -C C:/dev/tools-project/transylo push --no-verify origin feat/transylo`.

## O que está no GitHub

- **Transylo (`feat/transylo`, PR #63):** sincronizado até `827bfed` (working tree limpa).
- **Vukem (`release/v0.50.0`, PR #250):** sincronizado com o push final desta sessão (incluindo todos os 23 planos, `TL-1`..`TL-9`, correções de CI/lint/landing e cópias temporárias de `STATUS.md`, `features.md` e `vukem-vs-laravel-go.md`).

## Perguntas abertas para o dono

1. **YAML:** posso adicionar `go.yaml.in/yaml/v3` ao Transylo? Sem ela, a UI nativa só gera YAML, não lê.
2. No desktop, os resultados ficam salvos numa pasta (na web somem em 5 minutos)?
3. A checagem de atualização ao abrir o app fica ligada?
4. Comprimir vídeo ganha um ajuste de qualidade?
5. Núcleos de CPU por padrão: todos, como no TODO, ou 6 de 8, como no desenho? Já implementado como no TODO; mudar só se o dono preferir o desenho.

## Tarefas do TODO

| # | Tarefa | Estado |
| --- | --- | --- |
| 2 | Renomear para Transylo, com a branch `legacy` | Feito. Falta o merge do #63 |
| 3 | Clonar o Vukem | Feito |
| 4 | Comparar com o Laravel Go | **Todos os 23 planos concluídos** no PR #250 |
| 5 | UI desktop com MyGo e FigCraft | Designs prontos; itens 1–8 da auditoria concluídos (faltam fontes OFL em disco, paridade de telas e mais cenários RPA) |
| 6 | Ferramentas do CloudConvert e iLovePDF, e transcrição | Pesquisa em `features.md`. Da transcrição, base pronta (`682db03`, `internal/transcribe`); motores e tela pendentes |
| 7 | Estudo mobile | Feito, em `transylo/docs/mobile-feasibility.md` |
| 8 | `/improve deep` no Transylo, gerando `transylo/plans/*.md` | Só no final das versões desktop e web |
| 9 | Site do Vukem 20% mais estreito | Feito (e abas da landing page sem scroll horizontal) |

## Depois da release 0.50.0

1. Atualizar o Transylo para o Vukem `v0.50.0` (e migrar `internal/desktopui/session.go` para usar `auth.RememberStore.Issue`/`RedeemWithVersion`/`Revoke` do `TL-9`, e `routes` para `vukem.WithOpenAPIHook` do `TL-8`).
2. Terminar a UI nativa e fazer a versão React das telas novas na web.
3. Backend: formatos fáceis de `features.md` (M4A, GIF para vídeo, OCR de imagem, 7z, RAR, SVG para PNG), motores da transcrição (`whisper.cpp` local e provedor de API) e `vtracer`.
4. Itens do TODO ainda sem início: auto update, 2FA e backup codes no desktop, README e site no padrão do [doclip](https://github.com/AlexGalhardo/doclip), landing page com efeitos 2D e 3D.
5. Atualizar as dependências dos dois projetos.
6. `/improve deep` no Transylo, e por fim o CI do #63.

## Cuidados no merge

- **Pages do Vukem:** remover o domínio `vukem.dev` das configurações **no mesmo momento** do merge do #250.
- **Pages do Transylo:** o mesmo com `tools.vukem.dev` no merge do #63.
- **Transylo:** antes do merge, criar o repositório `transylo` no Docker Hub, conferir `APP_NAME` e publicação no Railway, e confirmar o bundle id do macOS (`io.github.alexgalhardo.transylo`).
- **`vukem.dev`:** o DNS só tem registros AAAA; registros A necessários estão em `vukem/docs/site.md`.
- **`vukem-finances`:** precisa da correção de `931577c5` (teste com data vencida), senão a próxima sincronização do scaffold traz o erro de volta.

## Ambiente

- Windows 10, Go 1.27.5, Bun 1.5.0, Node 26, ffmpeg e `gh` autenticado. Docker instalado (daemon desligado).
- **Não instalados:** gcc (sem `go test -race`), golangci-lint, `task`, `git-cliff`, cargo, libvips, qpdf.
- O ffmpeg local não tem x264: 17 testes de `internal/editor` e `internal/video` do Transylo falham aqui e já falhavam antes.
- No Vukem, usar `go test -short`: sem isso, `internal/cli` passa de 30 minutos.
- No Transylo, o hook de commit leva mais de 2 minutos e roda `gofmt -w` na árvore toda.

## Como retomar

1. Ler este arquivo, `TODO.md`, `vukem/plans/README.md` e o `AGENTS.md` de cada repositório.
2. Conferir o estado real:

   ```bash
   git -C transylo status --short
   git -C transylo log --oneline origin/feat/transylo..HEAD
   git -C vukem status --short
   git -C vukem log --oneline origin/release/v0.50.0..HEAD
   gh pr checks 250 -R AlexGalhardo/vukem
   ```

3. Se houver arquivos modificados sem commit, compilar e testar antes de continuar.
4. Trabalhar um item por vez, com testes e um commit por item. Não usar `git stash`, `reset --hard`, `checkout -- .` nem force push.
5. Problemas do framework vão para `vukem-feedback.md`, com o prefixo `TL-`.
6. Atualizar este arquivo a cada entrega.
