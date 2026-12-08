# p1verify — P1 exit harness

Proves the two P1 exit criteria from `docs/go-migration-prompt.md` on the
device, where the opencode binary and the Bun-written fixture live:

1. **Real turn** (`turn`): one turn through the Go ACP client against a
   clean Rodin agent in a test environment (no app), with live streaming.
2. **Cross-read stores** (`crossread`): a Bun-written fixture (SQLite +
   obk1 JSON stores) read by the Go store, and a Go-written fixture for the
   Bun host to read — both directions.

The harness never invents a fixture. When the Bun fixture is missing it
fails naming exactly what must be provided.

## What the orchestrator must provide

### 1. Device access
Run the harness on the device (or in the chroot) where the opencode shim
exists: `/var/lib/openbot/bin/opencode-rodin`, or set
`OPENBOT_OPENCODE_PATH` to the opencode binary. The harness resolves the
binary exactly like the Bun host (env var → shim → newest provider
runtime → `opencode` on PATH) and prints the resolved path at startup.

### 2. A clean test userData dir (NOT the real one)
Point the harness at a test directory so the real userData is never
touched:

```sh
export OPENBOT_HEADLESS_USER_DATA=/tmp/p1verify-userdata
```

The `turn` command also uses a fresh temp working directory by default
(pass `--cwd` to reuse a prepared workspace).

### 3. A Bun-written fixture (for `crossread`)
Run the Bun host once against a **test** userData dir so it writes its
files, then copy them into a fixture directory:

```sh
# on the device, with the Bun host against a test userData:
FIXTURE=/tmp/p1-fixture-bun
mkdir -p "$FIXTURE/stores"
cp "$TEST_USERDATA/openbot.db" "$FIXTURE/openbot.db"
cp "$TEST_USERDATA/secret-storage.key" "$FIXTURE/secret-storage.key"
cp "$TEST_USERDATA"/<json-stores>... "$FIXTURE/stores/"
```

The fixture layout the harness expects:

```
<fixture>/
  openbot.db            SQLite projections database, as the Bun host wrote it
  secret-storage.key    the SAME key file the Bun host used (0600)
  stores/*.json         JSON stores; sealed values are base64 obk1 envelopes
  manifest.json         expected content (see below)
```

`manifest.json` is optional but strongly recommended — it is the content
proof (decrypted values compared against expected plaintexts, not just
"it decrypts"). Pass `--require-manifest` to fail when it is absent.
Format:

```json
{
  "format": "openbot-p1-fixture",
  "version": 1,
  "writtenBy": "bun",
  "createdAt": "2026-12-08T20:00:00Z",
  "files": ["openbot.db", "secret-storage.key", "stores/provider-credentials.json"],
  "db": {"userVersion": 1, "tables": {"projection_agents": 2}},
  "sealed": {
    "stores/provider-credentials.json": {
      "credentials.apiKey": "the-plaintext-that-must-decrypt"
    }
  }
}
```

`sealed` maps a store file (relative to the fixture root) to dot-paths
inside it (map keys joined by `.`, array indices as numbers) and the
plaintext each sealed value must decrypt to. The values in the manifest
are test values from the test userData — never real secrets.

## Build

```sh
# on any Linux (this VM or the orchestrator's machine):
go build -o p1verify ./cmd/p1verify

# device binary (the harness runs on the device, linux/arm64):
GOOS=linux GOARCH=arm64 go build -o p1verify-arm64 ./cmd/p1verify
```

## Run

### Real turn

```sh
./p1verify turn --prompt "Reply with the single word OK." --timeout 5m
```

Live chunks stream to stdout; the summary goes to stderr (or use `--json`
for a machine-readable summary on stdout, chunks on stderr). Exit 0 means
a completed turn with a non-empty reply. Useful flags: `--cwd DIR`
(reuse a workspace), `--model ID` (select a model first — this also
exercises the model probe), `--prompt-file FILE`, `--quiet`.

What it prints before the turn (the model/effort probe): session id,
resolved binary, models available, current model, config-option count.

### Cross-read

```sh
./p1verify crossread --fixture /tmp/p1-fixture-bun --out /tmp/p1-fixture-go
```

Checks, in order:

- **bun-to-go**: fixture dir exists → `openbot.db` opens read-only,
  schema version accepted, every table readable (row counts reported) →
  `secret-storage.key` loads → every sealed value in every `*.json`
  store decrypts with the fixture key → manifest expectations (when
  present) match the decrypted content.
- **go-to-bun**: writes a Go fixture into `--out` (refuses a non-empty
  dir unless `--force`): fresh test key, sealed probe store
  (`stores/p1-probe.json`, 3 sealed test values), SQLite database with a
  `p1_probe` table (1 row), and a manifest describing the expected
  content.

Exit 0 only when **both** directions pass. Exit 1 prints which direction
failed and why.

## Verify the Go fixture on the Bun side

After `crossread` writes `/tmp/p1-fixture-go`, verify it with the Bun host:

1. Point a test Bun run at the fixture dir as userData (or open the files
   directly): `openbot.db` must open and `SELECT * FROM p1_probe` must
   return the marker row (`p1-probe`, `openbot-p1-fixture/go`).
2. Decrypt the three sealed values in `stores/p1-probe.json` with the
   fixture's own `secret-storage.key` (the Bun `secret-storage-cipher`
   file-key path). They must equal the plaintexts listed in the fixture's
   `manifest.json` under `sealed["stores/p1-probe.json"]`
   (`p1-probe-api-key-001`, `p1-probe-token-002`,
   `p1-probe-secret-003`).
3. `user_version` of the Go-written database must read as `1`.

## Failure modes

- `fixture directory ... does not exist` — no Bun fixture was provided.
  Produce one as in §3 above; the harness does not invent fixture content.
- `SQLite database not found` / `key file not found` — the fixture is
  incomplete (the key must come from the same userData as the database).
- `schema check failed` — the fixture database was written by a newer
  OpenBot (`user_version` above what this host reads).
- `value ... does not decrypt with the fixture key` — the sealed value
  was not sealed with the fixture's key (wrong key file, or a different
  cipher).
- `manifest mismatch` — a value decrypts but is not the expected
  plaintext (wrong fixture content).
- `turn ... empty reply` — the agent finished the turn but produced no
  text; check the agent/model on the device.
