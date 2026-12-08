// Command p1verify is the P1 exit harness for the OpenBot-Server Go host
// migration (docs/go-migration-prompt.md, phase P1).
//
// It proves the two P1 exit criteria on the device, where the opencode
// binary and the Bun-written fixture live:
//
//   - turn: a real turn through the ACP client against a clean Rodin agent
//     in a test environment (no app), with live streaming.
//   - crossread: a Bun-written fixture (SQLite + obk1 JSON stores) read by
//     the Go store, and a Go-written fixture for the Bun host to read.
//
// The harness never invents a fixture: when the Bun fixture is missing it
// fails with a clear message naming exactly what the orchestrator must
// provide. See README.md in this directory for the runbook.
package main

import (
	"fmt"
	"os"
)

const usageText = `Usage:
  p1verify turn --prompt TEXT [--cwd DIR] [--timeout 5m] [--model ID] [--prompt-file FILE] [--json] [--quiet]
  p1verify crossread --fixture DIR --out DIR [--require-manifest] [--force] [--json]

Commands:
  turn       Run one real turn through the ACP client (clean Rodin agent,
             test environment, live streaming). Exits 0 on a completed turn
             with a non-empty reply.
  crossread  Bun-to-Go: read a Bun-written fixture with the Go store.
             Go-to-Bun: write a Go fixture for the Bun host to read.
             Exits 0 only when every check passes.

Run 'p1verify <command> -h' for flags. See README.md for the runbook.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usageText)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "turn":
		err = runTurnCmd(os.Args[2:])
	case "crossread":
		err = runCrossreadCmd(os.Args[2:])
	case "-h", "--help", "help":
		fmt.Print(usageText)
		return
	default:
		fmt.Fprintf(os.Stderr, "p1verify: unknown command %q\n\n%s", os.Args[1], usageText)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "p1verify: %v\n", err)
		os.Exit(1)
	}
}
