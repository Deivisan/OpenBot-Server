# tear

[Tear](https://github.com/anomalyco/tear) is Anomaly's deterministic
simulation and model-based testing toolkit. It finds concurrency, state and
protocol bugs in real software by:

- **property-based testing** (`tear-pbt` in Rust, `@anomaly/tear/pbt` in
  TypeScript, `TearPBT` in Swift) — generate inputs, check a rule for every
  one, shrink a failure to the smallest input and replay it from a
  `tpbt2_…` token;
- **model-based testing** (`tear test`) — drive a real app, a system of
  processes, a browser page or a phone app through seeded sequences of
  actions, including concurrent rounds, and shrink a failure to one replayable
  schedule.

It is not a profiler. For the Electron/Bun/Go/Rust memory and CPU comparison
see [`docs/handoff-13808.md`](../../docs/handoff-13808.md).

## Why it is here

The 2026-12-12 conversation-flow fixes were race and state bugs:

- the app's optimistic bubble keys off the **delivery id**, so the persisted
  user row and the queue row must use that same id;
- a delivery reloaded from `projection_queue_deliveries` after a host restart
  must keep both receipt ids in its replay body;
- control routes must answer `204` with no body, or the peer dies with
  "projection is missing";
- turn progress must not skip an event sequence.

`pilot-queue/` is a small Rust property suite over the real `openbot-queue`
crate. It is an **opt-in development tool**, not part of
`scripts/verify-headless.sh` and not a runtime dependency: it fetches
`tear-pbt` from a pinned Tear commit, so normal builds stay offline and
unaffected.

## Run the CLI

`tools/tear/package.json` pins the npm package (`@anomaly/tear` 0.3.1):

```sh
cd tools/tear
bun install
bunx tear --help
bunx tear doctor
```

`tear doctor` passed on this device (linux/aarch64; cargo, rustc, bun, node and
ffmpeg present; Swift is optional and absent). `bunx tear skill` prints the
agent skill.

## Run the pilot

Compile it on the build host (DeiviHome); the phone is not the default Cargo
machine.

```sh
cd tools/tear/pilot-queue
cargo test
```

The first run fetches the pinned `tear-pbt` revision and builds
`openbot-queue` (SQLite bundled), so it takes a few minutes. Later runs reuse
the target directory.

A failure prints the minimal counterexample and a replay command:

```text
Replay natively:   PBT_REPLAY=tpbt2_… cargo test queued_entry_and_receipt_share_one_id
```

Failures are also stored in `.tear-failures/` and replay automatically on the
next `cargo test`.

To prove the test catches the real 2026-12-12 regression, run it against the
commit before the fix (`aa4fcd7^`) in a throwaway worktree:

```sh
git worktree add /tmp/openbot-prefix aa4fcd7^
mkdir -p /tmp/openbot-prefix/tools/tear
cp -r tools/tear/pilot-queue /tmp/openbot-prefix/tools/tear/
cd /tmp/openbot-prefix/tools/tear/pilot-queue
cargo test
# the id property fails, then shrinks to the smallest body
```

`tear-pbt` shrinks a failing case; the replay token in the report reproduces
it exactly on any machine. On 2026-12-13 the run against `aa4fcd7^` shrank the
regression to `("hello", None, None)`: two different UUIDs for the delivery and
the message. The fixed commit (`aa4fcd7`) passes the same property.

Remove the worktree afterwards:

```sh
git worktree remove /tmp/openbot-prefix --force
```

## What the pilot checks today

- `build_queued_entry` answers one id for both the delivery and the message,
  and injects both into the body the worker replays.
- `queue_store::insert` → `queue_store::load` preserves `delivery_id`,
  `message_id`, `__openbotQueueMessageId` and `__openbotQueueDeliveryId`.
- NUL text is rejected with a 400 before the SQL mirror. The first Tear run
  generated `"\0"` and found that the mirror's NUL-terminated SQL literal made
  the `INSERT` fail with a 500; `build_queued_entry` now rejects it and
  `openbot-queue` has a unit test for it.

Both id properties run over generated text and optional client/reply ids, not
a single fixture.

## Next candidates

- a model test for `enqueue` → `claim` → `finish` with concurrent `cancel`,
  `steer`, `edit` and a host restart;
- a model test for the control routes that must answer `204`;
- a browser/Electron model test for the app's optimistic bubble, if the
  upstream tree gains a testable browser frontend surface.

## Limits

- Tear does not look at pixels. The browser host drives a real headless
  Chromium through Playwright (`page.click`, `page.fill`, real DOM); the mobile
  host dials in from a Kotlin/Swift test and reports the app's own state, not
  accessibility ids or screenshots.
- It is a young project (created 2026-12-10, `dev` branch). Pin the revision
  and keep it in dev-dependencies only.
- It does not replace the performance measurements in
  `docs/handoff-13808.md`.

## Links

- <https://github.com/anomalyco/tear>
- <https://github.com/anomalyco/tear/tree/dev/web/book/src/content/docs> (docs book source; the GitHub Pages build was not published when checked on 2026-12-13)
- `docs/tear.md` — daily-use notes in PT-BR for this repo.
