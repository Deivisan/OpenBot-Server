# Monitor virtual (virtual-display) — estratégia de teste no aparelho

Como dirigir o app OpenBot no POCO X7 Pro sem tocar no aparelho físico.
Método usado em todas as evidências VD citadas no tracker (`bugs-current.md`).

## Peças

- **Servidor**: MCP do NetHunTech em
  `~/Projetos/NetHunTech/tools/virtual-display-mcp/src/server.py`
  (stdio JSON-RPC; o nome do argumento é `package`, não `pkg`).
- **Driver**: `~/.cache/openbot-debug/vdplan.py` — lê um plano JSON e
  executa ferramenta por ferramenta:
  `python3 ~/.cache/openbot-debug/vdplan.py OUTDIR plan.json`
- **Plano**: lista de passos
  `{"tool": "vd_start"|"vd_open_app"|"vd_tap"|"vd_text"|"vd_screenshot"|"vd_stop",
  "args": {...}, "sleep": N, "shot": "LABEL"}`.
  Shot copia o screenshot para `OUTDIR/<LABEL>.png`.
- **Estado**: `/tmp/opencode/vd-mcp/state.json` (display, `sf_id`,
  gravação `.mkv` em `/tmp/opencode/vd-mcp/record_*.mkv`); shots crus
  em `/tmp/opencode/vd-mcp/shots/`.
- Planos e shots moram em `~/.cache/openbot-debug/` (**fora do repo** —
  nada de `plan-*.json` ou `.png` commitado).

## Coordenadas (tela 1220×2712)

- Abrir chat: lista de agentes → tap no agente (Dev ≈ `(400,590)`
  single-pane; `(950,590)` com drawer aberto).
- Composer com teclado **fechado**: tap `(550,2575)`; `vd_text` exige
  o tap antes (foco do IME; sem IME visível o texto não entra).
- Enviar com teclado **aberto**: `(1138,1825)`.
- Com o teclado aberto o composer sobe (~y1825): tap em `(550,2575)`
  acerta teclas — conferir o shot antes de digitar.
- Fechar teclado: tap em área vazia do chat (NÃO usar `KEYCODE_BACK`
  após enviar — ele navega chat→lista).
- Paleta presa (estado de busca persiste entre sessões): sair pelo
  ícone do agente na linha Agent da paleta (Dev ≈ `(855,753)`
  full-res; `(983,753)` acerta o vizinho).

## Tela apagada e conflitos

- `ensure_awake()` (`cmd power wakeup`) acorda o lockscreen sem
  desbloquear, por ação — VD funciona com a tela principal apagada.
- Screencap direto em Dozing sai preto (o virtual pausa no sono
  profundo) — esperar o aparelho sair do Doze ou acordá-lo antes.
- VD e display físico mostram a **mesma activity**: nunca dirigir o
  VD enquanto o dono usa o telefone fisicamente.
- Nunca direcionar input adb pro display físico (a janela focada
  pode ser a própria sessão de TUI).

## Método de evidência (padrão dos vereditos B1/B2/B6/B8)

1. Scout: 1 shot do estado atual antes de digitar.
2. Enviar com `sleep` suficiente pro turno andar; shots seriados
   (~7–10 s) durante o turno + 1 no fim.
3. Correlacionar com o host (só leitura):
   - `curl --unix-socket /run/openbot-headless/control.sock http://openbot/v1/debug/events` (ring; `conversation-page` por
     flip, `conversation-invalidated` só no completion = sem salto);
   - `.../v1/debug/turns` (`turns.active[]` + `turns.lastStatus`);
   - DB read-only: `sqlite3 "file:/var/lib/openbot/.config/OpenBot/openbot.db?mode=ro"`.
4. O cartão do plano mid-turn só é conclusivo com o **teclado
   fechado** (correlação B8: teclado aberto congela a view do APK
   1.4.15 — shots sem cartão não provam nada).

## Armadilhas conhecidas

- O wrapper `~/.cache/tmp/opencode/vd-a7.py` troca
  `--display-ime-policy=local` por `hide`: o IME **nunca** aparece no VD e
  o app não vê teclado aberto. Para testar teclado aberto, use uma cópia
  sem esse override (`vd-b8.py`); o Gboard renderiza no VD e o composer
  sobe (~y1825). Foi assim que o B8 fechou (2026-12-12).

- Corrida com restart do host: peers reconectam (`remote_peers=0`
  transitório); conferir `/v1/status` antes do plano.
- Turno precisa de modelo pronto (`agent_state=ready`); após
  restart, o primeiro turno larga do `starting`.
- Sleeps curtos perdem flips; sleeps longos estouram o timeout do
  executor — planos longos vão em etapas (um `vdplan` por fase).
- Shots com teclado aberto escondem a cauda: fechar o teclado
  antes do shot final quando a âncora de scroll importa.
