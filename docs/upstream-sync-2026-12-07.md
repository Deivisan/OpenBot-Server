# Sync com `upstream/main` — 2026-12-07

> **Snapshot — not a living document.** 2026-12-07 upstream sync. Statements here were true
> (or believed) at that date/commit and may be superseded. Current state:
> [`README.md`](README.md) index in `docs/` (living vs snapshot), root
> `README.md`, `ROADMAP.md`, `CHANGELOG.md` Unreleased.


Base do branch: `v0.85.0` (26640e5dc5, 2026-12-05). `upstream/main` estava **94 commits**
à frente (f0e05f8ef1, 2026-12-07). Merge feito em `78844db8ce`; nenhum conflito, porque o
layer headless é **aditivo** (`packages/server-headless/**`, `docs/**`, `bun.lock`).

## O que mudou no que o headless espelha

| Arquivo | Δ | Impacto |
|---|---|---|
| `src/main/team-webrtc-host-gateway.ts` | +83 | **health-check HTTP do Signal** (opcional via `signalUrlAnswers`) |
| `src/main/team-webrtc-host-peer.ts` | +18 | herdado de graça (`requestId` em download, `queue-welcome`) |
| `src/main/team-webrtc-file-transfer.ts` | +7 | herdado de graça |
| `src/main/team-webrtc-bridge.ts` (Electron) | 0 | contrato do bridge inalterado |
| `src/renderer/.../team-webrtc.ts` | 0 | sem impacto |
| `src/main/team-api-server.ts` | +42 | 3 rotas novas + filtros de capability |
| `src/main/server-mode.ts` | 0 | sem impacto |
| `packages/contracts/signal-protocol/**` | 0 | **zero drift de Signal** |
| `packages/contracts/team-protocol/**` | +188 | sem código novo no bridge (transporte opaco) |

## O que foi ligado (commit `7ca17a9b41`)

1. **`signalUrlAnswers`** no gateway: `GET <origin>/health/ready` a cada 60 s, timeout de
   10 s, 3 falhas → move de home (reusa `renewSignal`). Sem isso o host headless ficava
   preso a um home morto até o socket cair.
2. **`routineRunPlaces: agentService.routineRecords`**: as rotas
   `routine-check-scripts-v1` passam a ser servidas (só precisam de `list`/`get`).
3. **`SIGNAL_HOME_WATCH_CAPABILITY` importado**: era um `ReferenceError` latente em
   `host-waiting`.
4. **`pathRestored`** emitido ao reconectar; o peer usa para limpar o estado de caminho.

## O que ainda separa o headless da paridade

| Item | Custo | Observação |
|---|---|---|
| `sidebarPins` + `folderItems` (`sidebar-folder-pins-v1`) | M | store de arquivo + adapter de 4 métodos; sem Electron |
| `contextCompactionSizes` (`context-compaction-sizes-v1`) | M | store + control + passar a preferência ao `AgentService` |
| `whatsapp-every-message-v1` **anunciada sem conectores** | S (upstream) | falha de gate de capability no `team-api-server`; hoje o app mostra o controle e a rota responde 400 |
| `provider-account-api-keys-v1` | — | depende de `providerAccounts`, fora do headless |

## Riscos anteriores à atualização que continuam válidos

- `main.ts` usa `as never` em três construtores: opção nova **obrigatória** passaria
  batida e só quebraria em produção. O typecheck do pacote (41 erros hoje, a maioria
  Effect/werift e `src/backend` por causa do stub do Electron) é o gate que fecha isso.
- `pathRestored` era a única lacuna de eventos do bridge em relação ao Electron;
  `signalOpen`, `signalHeld`, `progress` e `egress*` continuam ausentes (sem consumidor
  no headless hoje).
