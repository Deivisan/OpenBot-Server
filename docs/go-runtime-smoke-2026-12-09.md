# Auditoria de execução do host Go — 2026-12-09

Objetivo: aplicar a auditoria no tip `0043843` (branch `go`) e responder se o host Go com **127 capabilities anunciadas** entrega desempenho e compatibilidade, e quanto demora reexecutar.

Ambiente: mesmo aparelho (Linux arm64, proot Arch), `go1.27.4-X:nodwarf5`, build e execução com `GOMAXPROCS=2 taskset -c 0-3`, userData/control/workdir descartáveis em `/tmp/opencode`. Nenhum host de produção foi parado, reiniciado ou alterado; o smoke rodou assinado para fora (`account=signed_out`).

## 1. Gate de código (tip `0043843`)

| Verificação | Resultado |
|---|---|
| `gofmt -l ./cmd ./internal` | limpo (sem saída) |
| `go vet ./...` | limpo (exit 0) |
| `go test -count=1 ./...` | **29 pacotes ok**, 0 FAIL (inclui `teamapi`, `remote`, `connectors`, `daemon`, `turns`, `queue`, `routines`, `push`, `acp`, `webrtc`, `e2e`) |
| `go build -trimpath ./cmd/openbot-go-hostd` | binário **41 MB**, build local **75 s** (cold-ish; CI faz o build no push) |

## 2. Runtime medido (host completo, sem turno)

| Métrica | Valor |
|---|---|
| Startup até o control socket | **109–111 ms** |
| RSS idle (15 s) | **30,5–30,9 MB** (`VmRSS` 31.264 kB; `VmHWM` igual) |
| Threads | 12 |
| File descriptors | 8 |
| CPU idle (15 s) | 4 ticks (~40 ms) |
| Capabilities anunciadas | **127** (sem conta; 128 com a ponte remota/`sync-v1`) |
| Control socket | `/v1/status` e `/v1/health` respondendo (`ok:true`) |

Comparação: o baseline Bun consolidado fica em **~418–470 MB settled** / ~500 MB no boot (doc de migração, medição pós-wave2). O host Go completo agora idle em **~30 MB** — ~14× menos RSS — com 12 threads e 8 FDs. Observação: o P0 antigo media 17,6 MB/5 threads; o valor atual inclui a montagem completa (SQLite, WhatsApp/whatsmeow, conectores, push, filas).

## 3. Compatibilidade com 127

Régua do dono (2026-12-09): 100% = capabilities que o Bun headless propõe. Medição no pin `5221b9a222` (`docs/bun-proposed-capabilities.md`):

| | Protocolo 9 | Protocolo 10 |
|---|---|---|
| Bun propõe | 135 | 194 |
| Go anuncia (+2 absent) | 127 | 127 |
| Cobertura anunciada | **41,5%** | **41,2%** |
| Faltam | **79** | **114** |
| Go extras (Bun gateia) | 73 | 49 |

**O que está coberto e deve funcionar:** chat/stream, threads e páginas de thread, `agent-tasks`, fila/edit/update, `/v1/agents` e settings de sessão, push (registro, threads, voice-call), canais base (4 de 9), skills (6), vault (v1–v4 + import), memórias (5 de 7), storage (3 de 4), workflows core (3), side questions, subagents, WhatsApp read-only/every-message, sound transcription, anexos (preview/ranges/inline/dims/thumbhash), feedback cards.

**O que falta (p9, 79) e o app pode esconder/degradar:**
- **Marcadores de baseline** que o app usa para habilitar UI: `conversation-pagination`, `conversation-unread`, `direct-messages`, `sidebar-layout`, `agent-activity`, `agent-analytics`, `host-analytics`, `opencode`, `local-providers`/`local-providers-v2/v3`, `installed-skills`, `queue-window-v1`, `model-scoped-usage`, marcadores de anexo (`any-file-attachments`, `eml/mp4/svg/zip-attachments`, `media-attachments`). O host pode já servir parte disso, mas sem a string o app não anuncia o recurso.
- **Rotinas recorrentes:** `routine-pause-reasons`, `routine-run-place`, `routine-check-scripts` (+ no p10: quiet-answers, thread-turn, flows/stop). Só `routines-once-v1` está DONE.
- **Usage/credits:** `usage-credits`, `usage-tertiary`, `context-usage`, `usage-groups`, `usage-read-failed(+reason)`.
- **UI/blocos/prompt/modelo:** `ui-blocks`, `ui-block-auto-answer/preview-edit/vault` (+ health/location no p10), `prompt-multi-select`, `prompt-detail`, `reasoning-efforts`, `context-compact/reset`, `setting-link-markers`, `video-generation`.
- **Agentes:** `agent-welcome`, `agent-waits`, `agent-create-operation`, `agent-background-work`, `agent-error-link`, `agent-plan-steps`, `agent-import/publish/usage-limit/turn-retry`.
- **Conectores admin:** `bitwarden`, `onepassword`, `password-managers`, `discord-access`, `whatsapp-agent`, `whatsapp-status-reactions`, `whatsapp-working-message`.
- **Canais extras:** `channel-attention`, `channel-picture`, `channel-seen-subtasks`, `channel-task-starts`, `channel-task-waits`.
- **Browser/voz/feedback:** `browser-secret-vault`, `browser-vault-skip`, `agent-voices`, `host-voice-model`, `feedback-withdraw`, `phone-feedback`, `memory-changes`, `library-folders-events`, `chat-history`, `conversation-file-search`, `message-client-id`.

O que o Go tem **a mais** que o Bun headless (49 no p10): `agent-tasks`/threads/queue, workflows core, host admin/timezone/turn-limits, storage disk/user-files/channel, hidden agents, session settings, local servers, machine resources etc. Isso ajuda no core, mas não compensa as strings que o app espera.

## 4. Veredito

- **Desempenho: aprovado com folga.** ~30 MB idle, 12 threads, 0,1 s de startup, ~40 ms de CPU em 15 s. O Go não é o gargalo; a diferença para o Bun é de ~14× em RSS.
- **Compatibilidade: parcial, não substituição limpa ainda.** Com 127 o app deve funcionar no core (chat, threads, fila, push, settings, skills, vault, memórias, canais base), mas várias telas/recursos ficam escondidos porque as capabilities do Bun não estão anunciadas — inclusive marcadores de baseline que habilitam UI. Ir para o Go agora serve para um smoke controlado no aparelho, não para trocar o Bun como host diário sem aceitar regressões visíveis.
- **Reexecutar demora?** O host sobe em ~0,1 s. O build local leva 75 s (o CI já entrega o binário pronto no push). A troca de modo (`openbot-host-mode go`) é um restart de serviço (parar o host atual + subir o Go + health check), na ordem de segundos — não é uma recompilação no aparelho.

## 5. Próximo passo recomendado

1. Fechar primeiro o **p9 baseline + rotinas + usage + ui-blocks** (as strings que o app usa para habilitar UI) antes de um cutover diário; são anúncios/shapes honestos com testes, não implementações gigantes na maioria.
2. Smoke on-device com conta injetada: subir o Go com o userData real, medir RSS com turno e conferir no app quais telas somem (a lista acima é a hipótese).
3. O switch de produção continua exigindo decisão explícita do dono (item destrutivo); este documento só mediu localmente.
