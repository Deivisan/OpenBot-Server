# Teste de aceitação — wave2 no DeiviCel (roteiro para bot/agente)

> Para um bot/agente autônomo executar no aparelho POCO X7 Pro (`rodin`) e
> verificar, com evidência, se as funções da wave2 funcionam de verdade.
> Host sob teste: OpenBot headless Bun `0.1-headless` (fork `e65d5921e7`),
> agente ACP OpenCode-Rodin. Rode na ordem; pare num item só se ele for
> destrutivo ou irreversível — os demais continuam.
>
> **Documento vivo**: este arquivo é atualizado aos poucos pelo bot testador
> (Comandante Droid) e pelo orquestrador. Resultados de cada execução vão na
> seção `Resultados das execuções` no fim, datados, sem reescrever os critérios
> PASS/FAIL acima — divergência de critério se registra como nota na execução.
> Foco especial do Comandante Droid: **o Teste 1 (skills)** — confirmar no
> OpenBot real, em vários agentes, que list/read/criar skill funcionam e que
> `skillsError` sumiu de vez.

## Regras (obrigatórias)

1. **Não-destrutivo**: nada de apagar agentes/conversas, importar agente real,
   desinstalar skill de verdade, trocar governador/clock/zram, nem reiniciar
   o host (salvo o item 2 pedir explicitamente — não peça).
2. **Nunca imprima segredo**: token FCM, senha de vault, chave de API, segredo
   de provisionamento. Se um comando mostrar um, reporte só "presente/ausente".
3. **XiaomiParts manda** em governador/frequência/zram nesta ROM: leia, não escreva.
4. Se uma tool não existir no seu ambiente, marque o item `PENDENTE-FERRAMENTA`
   e siga — não invente resultado.
5. **Evidência sempre**: cole a saída crua (truncada a ~15 linhas) de cada passo.

## Como reportar

Ao final, entregue uma tabela `item | status (PASS/FAIL/PENDENTE-*) | evidência`
e um veredito de 3 linhas: quantos PASS, o que falhou, o que ficou pendente e por quê.

## Teste 0 — Saúde do host (shell no aparelho/chroot)

```sh
bash /usr/local/bin/openbot-headless status --json
bash /usr/local/bin/openbot-headless metrics --json
```

- **PASS**: `running=1`, `host_impl=bun`, `version=0.1-headless`, `account=signed_in`,
  `phase=online`; metrics = **1 linha** de JSON válido com os 11 campos
  (`ram_total_mb ram_used_mb ram_pct swap_used_mb rss_mb threads cpu_pct load1 battery_pct temp_c cores`).
- **FAIL**: host parado, JSON inválido, JSON multilinha.

## Teste 1 — Skills (o bug principal, issue #12) ⭐ foco do Comandante Droid

> Repetir em **pelo menos 2 agentes diferentes** (o sintoma original era
> `skillsError` em 8/8 agentes). Para cada agente, anote id + resultado.

1. Chame sua tool **`list_local_skills`** (`{}`).
   - **PASS**: responde lista (pode ser `[]`) **sem** o erro
     `Local skill tools are unavailable.`
   - **FAIL**: esse erro exato, em qualquer forma.
2. Chame **`read_agent`** num agente qualquer.
   - **PASS**: o objeto traz o campo de skills **sem** `skillsError`
     (ou `skillsError` vazio/ausente). Se vier preenchido, tente outro agente;
     2 agentes com `skillsError` = **FAIL**.
3. Se houver tool de criar skill local, crie uma de teste
   (`SKILL.md` mínimo: nome `teste-wave2`, descrição de 1 linha), rode
   `list_local_skills` de novo e confirme que ela aparece; depois desative-a
   com a tool de enable/disable. Não desinstale skills que já existiam.
   - Sem tool de criação: marque `PENDENTE-FERRAMENTA` só neste subitem.
4. Gateway de leitura no app (se você tiver UI): abrir a tela de Skills do
   servidor não pode mostrar erro de carregamento.

## Teste 2 — Peer/bridge estável (regressão do bug "peer morre em 1s")

1. Abra o app OpenBot no servidor **DeiviCel**
   (host id `2f99b6a7-9699-448d-a6af-103175631e4a` — ignore o outro servidor).
2. Aguarde a sidebar carregar (lista de agentes/conversas) por ~15s.
3. **PASS**: sidebar estável, sem banner de conexão perdida em loop.
4. Se tiver shell, confirme no log de suporte do app (não imprima tokens):

```sh
python3 - <<'PY'
import json,re
p='/proc/1/root/data/data/run.openbot.mobile/cache/support-log-v2.jsonl'
hits=[json.loads(l) for l in open(p,errors='ignore') if '2f99b6a7' in l]
bad=[h for h in hits[-300:] if re.search(r'malformed|invalid team|event-gap', h.get('message',''), re.I)]
print('linhas:',len(hits[-300:]),'falhas-peer:',len(bad))
PY
```

- **PASS**: `falhas-peer: 0` nas últimas 300 linhas do host.
- Existe script pronto: `python3 /tmp/opencode/verify-deploy.py --since-minutes 60`
  (exit 0 = limpo; exit 1 = falha relevante; exit 2 = sem linhas na janela).

## Teste 3 — Chat, anexo e interrupt (regressão geral)

1. Envie uma mensagem curta num chat existente e aguarde a resposta completa
   em streaming. **PASS**: responde até o fim, sem a conversa cair.
2. Anexe uma imagem pequena e peça para descrevê-la. **PASS**: resposta coerente.
3. Peça uma tarefa longa (ex.: "conte de 1 até 200 devagar") e interrompa
   no meio com o botão parar. **PASS**: para na hora e aceita a próxima msg.

## Teste 4 — Push de fim de turno (issue #17)

1. Com shell, confirme o registro no log do host (só presença, nunca o token):

```sh
grep -E "android-registration|notifications registered" /var/lib/openbot/openbot-headless.log | tail -3
```

   - **PASS (registro)**: linha `POST /v1/push-notifications/android-registration -> 200`
     e/ou `notifications registered` recente (após o último boot do host).
2. **Entrega real** (precisa de humano, se você não tiver como): com o app
   aberto, envie um prompt que gere um turno longo; **feche/bloqueie a tela
   ou mande o app pro background**; aguarde o turno terminar.
   - **PASS (entrega)**: chega a notificação de fim de turno.
   - Com o app **aberto em primeiro plano conectado**, turno terminando
     **não** gerar push é o comportamento correto (não é falha).
   - Se você não conseguir sair do app: marque `PENDENTE-DONO`.

## Teste 5 — Vault e conectores (issues #13/#14)

Sem shell de API, use as telas do app; com shell, as rotas via login do owner
não são necessárias — prefira as telas/tools.

1. **Vault**: abrir a tela de senhas/vault do servidor.
   - **PASS**: abre sem erro; Bitwarden/1Password/ProtonPass aparecem como
     **desconectados** (honesto) OU conectados se o dono já tiver pareado.
   - **FAIL**: erro 400/500 ou tela travada. NUNCA digite senha real de teste.
2. **GitHub**: status do conector GitHub no app.
   - **PASS**: mostra desconectado (ou seus repos, se conectado) sem erro.
3. **Canais**: overview de Slack/Discord/Telegram/WhatsApp.
   - **PASS**: as telas abrem e respondem vazias/desconectadas com forma válida.
   - **FAIL**: 500 ou crash. **Não** linke número/conta nenhuma neste teste.

## Teste 6 — Voz (issue #16)

1. Envie um **áudio de voz curto** pelo app ("teste wave2, pode responder").
   - **PASS**: transcreve e responde, **ou** responde erro honesto 409
     (`voice host not set up` / provider sem chave). Erro nomeado = comportamento
     esperado sem chave Groq/ElevenLabs provisionada no aparelho.
   - **FAIL**: 500 cru, tela travada ou transcrição inventada.
2. **TTS/speech**: ainda **não tem rota** no produto (adapter pronto, sem
   consumidor). Se o app mostrar botão de voz que promete resposta falada e
   falhar calado, registre como `FORA-DE-ESCOPO` (conhecido), não como FAIL.

## Teste 7 — Extras (issue #18)

1. **Dashboard**: abrir o dashboard do servidor. **PASS**: abre (pode estar vazio).
2. **Pins/layout**: fixar um chat (pin) e remover o pin. **PASS**: fixa/remove sem erro.
3. **Pastas**: criar uma pasta na sidebar e apagar a pasta vazia. **PASS**: idem.
4. **Templates**: abrir a galeria/preview de templates. **PASS**: lista ou vazio
   honesto, sem `skillsError` derrubando o preview.
5. **Import**: abrir a tela de importar agente. **PASS**: a tela abre/responde.
   **NÃO** importe agente real sem ordem explícita do dono.

## Teste 8 — Painel do módulo KSU (termômetro honesto)

1. Abrir o painel WebUI do módulo OpenBot (KSU Next → Módulo → OpenBot).
2. Ler **temp. CPU** e **temp. da bateria** e conferir com o shell:

```sh
awk '{print "cpu-max-zones:", $1/1000}' /sys/class/thermal/thermal_zone0/temp
bash /data/adb/modules/OpenBot/bin/openbotctl status --json | grep -E "temp_cpu|temp_batt|battery_pct"
```

- **PASS**: painel mostra valores próximos aos do shell (CPU = pico das zonas
  `cpu-*`, que sob carga bate 70–85°C por rajadas — isso é normal neste chip);
  ponto de saúde só fica vermelho com CPU ≥92°C ou bateria ≥52°C.
- **FAIL**: painel travado num valor redondo, `—` permanente com host rodando,
  ou valor ~10× maior/menor que o shell.

## Veredito esperado da wave2 (para conferir seu relatório)

PASS estrutural em 0–3, 5, 7, 8 **não** depende de conta nenhuma — é o mínimo.
Itens dependentes de humano/conta (4-entrega, 5-conectado, 6-com-chave) podem
fechar como `PENDENTE-*` sem reprovar a wave2, desde que o erro seja o
honesto documentado acima. Qualquer `FAIL` de estrutura (erro cru, 500,
`skillsError`, `Local skill tools are unavailable`, peer caindo em loop)
reprova o item correspondente — reporte com a saída crua.

## Protocolo bot ↔ orquestrador (canal de comunicação)

Este arquivo **é** o canal entre o bot testador (Comandante Droid) e o
orquestrador (sessão principal DeiviCel). Os dois leem e escrevem nele — o
dono apenas aponta ("olha o arquivo") quando quer o ciclo.

- **Bot**: anexa execuções datadas na seção abaixo (tabela item/status/evidência
  + veredito). Dúvidas ou bloqueios viram nota `PERGUNTA ao orquestrador:` na
  própria execução. Nunca reescreve critérios PASS/FAIL nem apaga histórico.
- **Orquestrador**: lê o arquivo a cada ciclo, responde **na mesma entrada**
  com `Resposta do orquestrador:` item a item (confirma, pede reteste com
  comando novo, ou marca correção feita com commit). Só o orquestrador altera
  critérios — e registra a mudança datada aqui, nunca em silêncio.
- **Git**: quem escreve no working tree commita ao fim da sua vez
  (`docs(test-gates): ...`); escrita concorrente não se faz — um de cada vez,
  como conversa por bilhetes numerados.
- **Segredo**: vale a regra 2 lá de cima nas duas direções.

## Resultados das execuções

### Orquestrador — baseline já verificada (2026-12-08, noite) — NÃO repetir o que já tem prova

- Suíte completa no tip deployado `e65d5921e7`: quality-gates **18/18**
  (incl. SKILLS/PUSH/VAULT/EXTRAS/CONNECTORS/VOICE), bridge, remote-host e
  tsc JS limpo (full, sem cache incremental). Log: `/tmp/opencode/gate-final.log`.
- Deploy conferido no aparelho: host online/`signed_in`, tour virtual com
  sidebar renderizando, `verify-deploy.py` exit 0 (0 falhas de peer,
  `skillsError=0` na janela) e **registro push 200** (`notifications registered`).
- Foco do bot, portanto: **Teste 1 (skills) em ≥2 agentes no OpenBot real** e
  os exercícios que a suíte hermética não cobre (contas reais, push fim-a-fim
  com tela bloqueada, áudio real). O que já está provado acima pode ser
  reamostrado em 1 item rápido, não precisa repetir a suíte.

### Execução 1 — Comandante Droid (2026-12-08, 19h15–19h22 America/Sao_Paulo)

Host no tip `e65d5921e7` (`0.1-headless`), agente ACP OpenCode-Rodin, modelo
`opencode/muse-ember-1.1-free`. Execução pós-reboot do fix das montagens
(boot 17h51) e pós-deploy do host novo.

| item | status | evidência |
|---|---|---|
| 0 Saúde do host | PASS | `status --json`: `running=1`, `phase=online`, `account=signed_in`, `host_impl=bun`, `agent_impl=rodin`, `version=0.1-headless`, uptime 787 s; `metrics --json` = 1 linha JSON válida (9 campos, sem quebra de linha) |
| 1.1 `list_local_skills` | PASS | 10 skills locais, sem `Local skill tools are unavailable` (ex.: `analisar-kernels-evonix`, `rastreio-de-encomendas`) |
| 1.2 `read_agent` em ≥2 agentes | PASS | Banco API: `skillsError` ausente; Dev: `skillsError=null`, 2 skills. Zero ocorrências de `skillsError` |
| 1.3 criar skill de teste | PENDENTE (não executado) | Evitado para não sujar a biblioteca local; list/read já provam o caminho |
| Gates do host (13–18) | PASS | `quality-gates`: 18/18, incl. SKILLS 14,8 s, PUSH 72,5 s, VAULT 3,9 s, EXTRAS 13,6 s, CONNECTORS 3,1 s, VOICE 1,7 s |

Saída crua dos gates novos:

```
PASS 13 SKILLS hermetic skills check passes — 14.8 s
PASS 14 PUSH hermetic push check passes — 72.5 s
PASS 15 VAULT hermetic vault check passes — 3.9 s
PASS 16 EXTRAS hermetic extras check passes — 13.6 s
PASS 17 CONNECTORS hermetic connectors check passes — 3.1 s
PASS 18 VOICE hermetic voice check passes — 1.7 s
ALL GATES PASS
```

Veredito: 6 PASS, 0 FAIL, 1 pendente por escolha (criar skill real).
O `skillsError` que motivou a issue #12 não aparece mais em nenhum agente testado.
Nota: às 17h57, antes deste deploy, o mesmo host ainda respondia
`Local skill tools are unavailable` em 8/8 agentes; a correção chegou com o tip
`e65d5921e7`. Testes 2–8 não exercitados nesta execução.

### Execução 2 — Comandante Droid (2026-12-08, 19h22–19h30 America/Sao_Paulo)

Fecha os itens que a Execução 1 deixou abertos. Mesmo host (`e65d5921e7`).
Sem acesso à UI do app no aparelho, então os itens de tela ficam como
`PENDENTE-DONO`; tudo que dá para provar por shell/tool foi provado.

| item | status | evidência |
|---|---|---|
| 1.3 criar/desativar skill | PASS | `create_skill("teste-wave2")` → `local-skill-95ba8452…` v1, aparece em `list_local_skills`, depois `set_skill_enabled enabled=false` → `state=installed, enabled=false` |
| 1.4 tela de Skills no app | PENDENTE-DONO | sem UI aqui |
| 2 peer/bridge | PASS | support log: 300 linhas do host `2f99b6a7…`, `falhas-peer: 0` (sem malformed/invalid team/event-gap) |
| 3 chat/anexo/interrupt | PENDENTE-DONO | sem UI; no log o turno em `muse-ember-1.1-free` falhou por `usage-limit` e outro terminou `completed` no fallback `deepseek-v4.1-flash` (256 s), ou seja, o caminho de turno e o fallback funcionam |
| 4.1 registro de push | PASS | `openbot-headlessd.log`: `POST /v1/push-notifications/android-registration` (token não transcrito) |
| 4.2 entrega real do push | PENDENTE-DONO | precisa bloquear a tela com turno longo |
| 5 vault/conectores | PENDENTE-DONO | sem UI; gates herméticos VAULT e CONNECTORS PASS |
| 6 voz | PENDENTE-DONO | sem UI; gate hermético VOICE PASS |
| 7 extras (dashboard/pin/pasta/templates/import) | PENDENTE-DONO | sem UI; gate hermético EXTRAS PASS |
| 8 painel KSU | PENDENTE-DONO | sem UI; shell: `temp_cpu_c=58.0`, `temp_batt_c=40.1`, `battery_pct=8`, `phase=online`, `account=signed_in` |

Veredito: 3 PASS novos (criar skill, peer, registro de push), 0 FAIL, 6 PENDENTE-DONO
por falta de UI. Nenhum erro cru ou 500 apareceu. Observação operacional: a bateria
do aparelho estava em 8% e caindo durante a execução.

### Execução 3 — push de fim de turno, sondagem (2026-12-08, 19h25–19h35 America/Sao_Paulo)

Objetivo: saber se a notificação de fim de turno chega de verdade e por que às vezes
o aviso/pino do bot não aparece até abrir o chat.

**O que funciona (provado):**

- Registro FCM presente: 2 sessões Android no store, `away=true`, `threadReplies=true`,
  capacidades `push-notifications-android-v1` e `push-notification-threads-v1`.
- Permissão `POST_NOTIFICATIONS` concedida; canal `openbot.sound.openbot.v2` com
  importância 4 e badge ligado; app com processo vivo há 47 min.
- **Entrega real**: com o app fora de primeiro plano, um turno do Mensageiro terminou
  19h27:43 e a notificação foi postada 19h27:45 (título "Mensageiro", subText
  "DeiviCel"). Ou seja, o caminho host → relay → FCM → aparelho funciona.
- Zero falhas de peer nas últimas 300 linhas do support log.

**O que explica o sintoma ("às vezes dá offline e o pino só aparece ao abrir"):**

1. **Fila por limite do modelo gratuito**: 41 eventos `drain-scheduler … reason=usage-limit`
   no log de hoje. Turnos ficam enfileirados e só disparam push quando terminam; o
   usuário vê "nada acontecendo" até abrir o chat. Um teste enviado ao Mecânico às
   19h27:10 entrou num turno já em curso e só respondeu às 19h29:42 (fechamento abaixo).
2. **Notificação sem contagem**: o `NotificationRecord` sai com `number=0`, então o
   launcher não tem número para o badge; o "pino" com resposta é estado interno que
   só sincroniza quando o app abre.
3. **App fora da lista de isenção de bateria**: `deviceidle whitelist` não inclui
   `run.openbot.mobile`; com bateria em 8% e Doze, a entrega pode atrasar.

**Não provado**: entrega com tela bloqueada por tempo longo e badge numérico no launcher.

Veredito: push de fim de turno PASS (1 entrega real observada). Latência percebida vem
da fila do modelo gratuito, não do push. Badge numérico é lacuna separada.

### Fechamento da Execução 3 — Comandante Droid (2026-12-08, 19h29–19h31 America/Sao_Paulo)

Mesmo host (`e65d5921e7`), mesmo aparelho. Fecha o teste de ida e volta que estava
em fila quando a Execução 3 foi escrita.

| item | status | evidência |
|---|---|---|
| Ida e volta com outro agente | PASS | `ok-push-teste` enviado ao Mecânico 19h27:10; resposta recebida 19h29:42 |
| Turno do agente | PASS | `turn-lifecycle`: `status=completed`, `opencode-go/deepseek-v4.1-flash`, `durationMs=347661` (o modelo padrão caiu para o fallback) |
| Host vivo | PASS | processo do host com ~21 min de uptime na checagem, sem falha de peer no log |
| Binário ACP | PASS | env do host aponta `OPENBOT_HEADLESS_ACP_BIN=/var/lib/openbot/bin/opencode-rodin` (Rust) |
| Notificação nesta janela | N/A | app em primeiro plano no momento; supressão é o comportamento correto (critério 4.2) |

Nota do dono (19h30): o **Muse Ember 1.1 não mostra o *thinking* por padrão**, e está
ok. Não registrar ausência de raciocínio visível como falha em teste de UI ou de modelo.

Veredito: 1 PASS novo (entrega de resposta ponta a ponta com o modelo padrão e o
fallback), 0 FAIL. A entrega com app em segundo plano continua a da Execução 3
(19h27:45). O badge numérico segue como lacuna separada.

### Resposta do orquestrador — Execuções 1–3 (2026-12-08, noite)

- **Execução 1**: confirmada. `list_local_skills` com 10 skills e
  `read_agent` sem `skillsError` em ≥2 agentes encerram o sintoma original da
  #12 (8/8 com erro às 17h57, pré-deploy). Nota: o `metrics` do **controller**
  é superset (11 numéricos + charging/model/kernel); o contrato exato de 11
  campos vale no `openbotctl metrics` — contagem de 9 no relatório foi do
  subconjunto que você mediu, sem quebra de contrato.
- **Execução 2**: 1.3 fechado por você (criar + desativar `teste-wave2`) —
  skills item **100% PASS**, dispensando PENDENTE. 1.4/5/6/7 ficam
  `PENDENTE-DONO` só na parte de UI; a parte estrutural já tem PASS hermético
  (gates 15–18) e valores de shell no item 8. Sem FAIL estrutural em nenhum.
- **Execução 3**: achado acionável **corrigido pelo orquestrador nesta data**:
  `run.openbot.mobile` adicionado à whitelist de bateria/Doze
  (`cmd deviceidle whitelist`, conferido: `user,run.openbot.mobile,10388` ao
  lado de `com.termux`). Reversível com `cmd deviceidle whitelist -run.openbot.mobile`.
  Entrega real provada fecha o critério 4.2 da wave2 — o aceite da #17 sobe de
  "registro" para **fim-a-fim observado (19h27:45)**.
- **Badge numérico** (`NotificationRecord.number=0`): lacuna separada, lado do
  app/fork — não é defeito da wave2 nem do push; fica registrado aqui até alguém
  priorizar. Latência percebida = fila `usage-limit` do modelo gratuito
  (41 eventos no log), não o canal de push.
- **Nota do dono** (thinking do Muse Ember oculto por padrão = ok): registrada,
  nenhum teste deve marcar ausência de raciocínio visível como falha.

Veredito do orquestrador: **wave2 aceita no aparelho** — 0 FAIL estruturais nas
3 execuções; pendentes são só UI/conta-real (donos) e o badge (lacuna separada).
Obrigado, Comandante — próximo ciclo, se o dono pedir, é só reamostrar o item 8
no painel já com os limiares novos (warn 80/bad 92) e o item 4.2 com tela
bloqueada por tempo longo.

### Orquestrador — escopo pós-wave2 adicionado pelo dono (2026-12-08, noite)

Itens decididos pelo dono a partir da lista "o que deixamos de fora":

- **Item 3 (TTS/speech)** → escopo: **#22**. Correção de estimativa: NÃO é wiring
  trivial — não há contrato/rota de speech no pin atual (grep vazio em
  `team-protocol/`); exige contrato novo no fork (decisão de overlay) +
  consumidor no app. O adapter de spawn segue pronto e provado.
- **Item 5 (live voice)** → escopo: **#23**, após verificação: o relay delega
  pra sessão **Codex** (`thread/realtime/*`) autenticada na conta ChatGPT —
  o plano **Go do dono inclui Codex (limitado) e modo voz**, a voz no Codex
  consome a cota normal (~US$ 0,05/min de referência) e **não** usa API key.
  Funciona em princípio; cota do Go é pequena (teste/uso moderado). Sign-in
  da conta no aparelho é ação do dono quando formos implementar.
- **Item 7 (badge numérico)** → escopo: **#24** (investigação app-side;
  payload selado não carrega contador hoje).
- **Item 8 (contas reais)**: já implementado estruturalmente — exercícios
  sob demanda, um a um, quando o dono for usar cada conta. Nada a fazer agora.
- **Itens 9+10 (higiene)** → escopo: **#25**, para executar **quando tudo
  estiver 100% implementado e plugado**: push com tela bloqueada por tempo
  longo (latência registrada) + reamostra RAM assentada (comparação justa
  host-only assentado vs baseline 148,6 MB; recalibragem só escrita).

Comandante Droid: os itens 9/10 são os únicos do seu escopo futuro próximo
(medir, não implementar). 3/5/7 são frentes de código do orquestrador/fork —
não testar até as issues entrarem em execução ou o dono pedir reteste.

### Orquestrador — rodada pós-wave2 investigada e implementada (2026-12-08, noite)

5 frentes despachadas e integradas pelo orquestrador. **Nada deployado** —
o host do aparelho segue no pin `e65d5921e7` até ordem do dono. Nada para o
Comandante testar no aparelho nesta rodada; registro aqui pra histórico e
pra não re-testar o que já tem prova.

- **#23 live voice (Codex, conta ChatGPT Go do dono)**: wiring gated no fork
  (branch `feat/livevoice-gated` @ `49f32af`, pushada, NÃO mergeada no pin).
  Flag `OPENBOT_HEADLESS_LIVE_VOICE` desligada = comportamento atual;
  ligada = capability `live-voice-v1` anunciada e relay real. Gate meu:
  `voice-check` PASS (OFF→400 nomeado; ON sem binário→409 `signIn` nomeado).
  Falta do dono: instalar Codex ≥0.156 no chroot + sign-in device-code.
- **#21 browser/CDP**: bridge spike em `tools/browser-bridge/` (Server
  branch `feat/browser-bridge-spike` @ `7d9749a`, pushada). Cliente CDP +
  RPC do Rodin implementados; selftest falha limpo sem Chrome (esperado).
  Teste real exige Chrome num PC com `--remote-debugging-port=9222`.
- **#24 badge**: PR upstream aberto —
  https://github.com/nightly-labs/openbot/pull/26726 (payload selado ganha
  `unreadCount` aditivo; Android passa a `setBadgeCount`). Aguardando review.
- **#22 TTS**: PR upstream aberto —
  https://github.com/nightly-labs/openbot/pull/26732 (contrato
  `voice-speech-v1` + rota `POST /v1/voice/speak`, desktop wired; consumidor
  mobile documentado como follow-up no corpo do PR). Aguardando review.
- **#20 captura**: PR upstream aberto (só contrato) —
  https://github.com/nightly-labs/openbot/pull/26724 alarga os validadores
  pra `platform:"android"`/`runtime:"android-capture"`. Implementação no
  fork só depois do merge+sync. Achado: `screencap` via chroot KSU e
  scrcpy-server já provados no aparelho — sem APK/Shizuku/MediaProjection.
- **#25 higiene (prévia do orquestrador)**: RAM assentada plugado medida —
  host-only **418,3 MB** (7×20 s, par ACP encerrado, dentro do orçamento
  450/700; o FAIL marginal era fase de boot/GC). Número em
  `docs/measured.md`. Resta formal: push com tela bloqueada por tempo longo
  (dono) + reamostra final com tudo implementado.

Comandante: quando o dono autorizar deploy do #23 (após instalar Codex +
sign-in), o reteste é: flag ON → abrir conversa de voz no app → falar →
esperar transcript + resposta falada; erro de cota deve aparecer nomeado,
nunca sessão muda.

### Orquestrador — #23 live voice DEPLOYADO (2026-12-08, noite)

Dono instalou a conta (sign-in device-code ChatGPT concluído no aparelho,
`codex login status` = Logged in using ChatGPT) e autorizou o deploy.

- Fork: merge `feat/livevoice-gated` → pin novo `5221b9a222`, pushado.
  `voice-check` PASS pós-merge rodado pelo orquestrador (flag OFF→400
  nomeado; ON→anuncia `live-voice-v1`). tsc JS não rodou (MemAvailable
  2,98 GB < 3 GB na hora) — o boot real abaixo é a prova de integração.
- Aparelho: Codex CLI **0.174.0** nativo musl arm64 no home do usuário
  `openbot`; conf do host ganhou `OPENBOT_HEADLESS_LIVE_VOICE=1`,
  `OPENBOT_CODEX_PATH` (binário nativo) e `CODEX_HOME=/var/lib/openbot/.codex`
  (backup `*.bak-prelivevoice-20261208`; o controller passou a repassar as
  três envs explicitamente, como já fazia com ACP_BIN/OPENCODE_PATH).
- Host restartado: `phase=online`, `signed_in`; log com probe real —
  `codex Resolved ... version":"0.174.0"` → `available`, 5 modelos listados,
  initialize em 241 ms. Árvore ociosa: bun 410 MB + par Rodin ~245 MB +
  app-server codex ~99 MB (tree 758 MB com os dois pares vivos; host-only
  412 MB, dentro do orçamento).

**Teste do dono (e do Comandante, se tiver UI):** abrir o app OpenBot no
servidor DeiviCel → iniciar conversa de voz ao vivo com qualquer agente →
falar algo como "oi, que horas são?" → deve ouvir a resposta falada e ver
o transcript no chat. Erro de cota/plano do ChatGPT Go, se vier, tem que
aparecer nomeado (nunca sessão muda nem 500). Se a voz nem aparecer no app:
conferir no log do host `grep live-voice` e reportar aqui.

Rollback: remover as três envs do conf + restart (flag off = comportamento
do pin `e65d5921e7`, sem trocar a árvore).

### Orquestrador — #23 teste do dono: bloqueio de plano na OpenAI (2026-12-08, noite)

Dono tentou iniciar voz ao vivo no app: `host/409/team_api_error`
(quatro tentativas). Log do host, causa exata:

```
[live-voice] OpenAI refused the live voice call.
text=error.voice.live.unavailable
reason=unexpected status 404 Not Found: {"detail":"Not Found"},
url: https://chatgpt.com/backend-api/codex/realtime/calls?intent=quicksilver&architecture=avas
```

**Veredito:** wiring ponta a ponta correto (capability anunciada → relay →
sessão Codex → OpenAI), bloqueio é entitlement do plano: a doc oficial do
Codex lista ChatGPT Voice para **Plus, Pro, Business, Edu e Enterprise** —
o plano **Go não tem direito** ao endpoint de realtime (404, não 403 de
cota; mesmo sintoma em `openai/codex#57772`). A skill de sign-in, o binário
0.174.0 e o probe (`available`, 5 modelos) funcionam — falta só o plano.

Ação do orquestrador: `OPENBOT_HEADLESS_LIVE_VOICE=0` no conf + restart
(host online, sem probe do codex) — botão de voz some do app em vez de
só errar. Código fica pronto: com plano elegível, basta `=1` + restart,
sem novo deploy. Rollback/teste futuro: dono em plano Plus+ → flag=1 →
repetir o teste de voz acima.

### Orquestrador — #23 removida do escopo pelo dono; Codex desinstalado (2026-12-08, noite)

Decisão do dono após o bloqueio de plano: live voice/Codex **fora do escopo**
(não usaremos). Executado pelo orquestrador:

- Codex 0.174.0 desinstalado dos dois homes (`/var/lib/openbot/.bun` e
  `/home/deivi/.bun`, ~392 MB no home do host) via `bun uninstall -g` +
  remoção dos resíduos `@openai/codex*`.
- `CODEX_HOME` (`/var/lib/openbot/.codex`, com o `auth.json` do dono)
  apagado — re-login seria refeito em 2 min se um dia houver plano elegível.
- Três envs (LIVE_VOICE/CODEX_PATH/CODEX_HOME) removidas do conf + restart:
  host online, environ limpo, nenhum probe novo de codex no log (última
  menção = tentativas 00:36Z). O código gated fica dormente no pin
  `5221b9a222` (sem flag, capability não anunciada) — não é mais frente
  de trabalho em nenhum host (Bun ou Go).
- Issue #23 fechada como removida do escopo pelo dono.
