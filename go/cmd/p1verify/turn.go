package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
)

type turnOptions struct {
	prompt     string
	promptFile string
	cwd        string
	timeout    time.Duration
	model      string
	jsonOut    bool
	quiet      bool
}

type turnSummary struct {
	SessionID     string `json:"sessionId"`
	Command       string `json:"command"`
	ModelsAvail   int    `json:"modelsAvailable"`
	CurrentModel  string `json:"currentModel,omitempty"`
	ConfigOptions int    `json:"configOptions"`
	StopReason    string `json:"stopReason"`
	ReplyChars    int    `json:"replyChars"`
	Reply         string `json:"reply,omitempty"`
	Duration      string `json:"duration"`
	Pending       int    `json:"pendingRequests"`
}

func runTurnCmd(args []string) error {
	fs := flag.NewFlagSet("turn", flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: p1verify turn --prompt TEXT [--cwd DIR] [--timeout 5m] [--model ID] [--prompt-file FILE] [--json] [--quiet]\n")
		fs.PrintDefaults()
	}
	opts := turnOptions{}
	fs.StringVar(&opts.prompt, "prompt", "", "prompt text for the turn (required unless --prompt-file)")
	fs.StringVar(&opts.promptFile, "prompt-file", "", "read the prompt text from a file")
	fs.StringVar(&opts.cwd, "cwd", "", "agent working directory (default: fresh temp dir, removed after)")
	fs.DurationVar(&opts.timeout, "timeout", 5*time.Minute, "per-turn timeout")
	fs.StringVar(&opts.model, "model", "", "model id to select before the turn (optional)")
	fs.BoolVar(&opts.jsonOut, "json", false, "print the summary as JSON on stdout (chunks go to stderr)")
	fs.BoolVar(&opts.quiet, "quiet", false, "do not print live chunks")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return nil // usage already printed
		}
		return err
	}

	prompt := opts.prompt
	if opts.promptFile != "" {
		data, err := os.ReadFile(opts.promptFile)
		if err != nil {
			return fmt.Errorf("read --prompt-file: %w", err)
		}
		prompt = strings.TrimSpace(string(data))
	}
	if strings.TrimSpace(prompt) == "" {
		return fmt.Errorf("--prompt (or --prompt-file) is required")
	}

	// A clean agent runs in a fresh workspace: no prior session, no prior
	// files. The caller may pass --cwd to reuse a prepared test workspace.
	cwd := opts.cwd
	if cwd == "" {
		dir, err := os.MkdirTemp("", "p1verify-turn-*")
		if err != nil {
			return fmt.Errorf("create temp cwd: %w", err)
		}
		defer os.RemoveAll(dir)
		cwd = dir
	}

	return runTurn(prompt, cwd, opts)
}

func runTurn(prompt, cwd string, opts turnOptions) error {
	started := time.Now()
	client := acp.NewFromEnv("")
	defer client.Shutdown()

	// Chunks go live to stdout (human mode) or stderr (--json keeps stdout
	// pure JSON for the summary). --quiet collects them silently.
	chunkOut := os.Stdout
	if opts.jsonOut {
		chunkOut = os.Stderr
	}
	if !opts.quiet {
		client.SetChunkSink(func(chunk string) {
			fmt.Fprint(chunkOut, chunk)
		})
	}

	// Bound the whole command (session setup has its own internal
	// timeouts: initialize 60s, session/new 120s).
	ctx, cancel := context.WithTimeout(context.Background(), opts.timeout+4*time.Minute)
	defer cancel()

	sessionID, err := client.EnsureSession(ctx, cwd)
	if err != nil {
		return fmt.Errorf("open session with %q: %w", client.Command(), err)
	}

	// Model/effort probe (P1): what the agent reports before the turn.
	avail, current := summarizeModels(client.Models())
	configCount := 0
	if optsList, ok := client.ConfigOptions().([]any); ok {
		configCount = len(optsList)
	}
	if !opts.quiet && !opts.jsonOut {
		fmt.Fprintf(os.Stderr, "p1verify: session %s (binary %s, models available %d, current %q, config options %d)\n",
			sessionID, client.Command(), avail, current, configCount)
	}

	if opts.model != "" {
		if _, err := client.SetModel(ctx, opts.model, cwd); err != nil {
			return fmt.Errorf("set model %q: %w", opts.model, err)
		}
	}

	reply, stopReason, err := client.Prompt(ctx, prompt, cwd, opts.timeout)
	if err != nil {
		return fmt.Errorf("turn failed: %w", err)
	}
	if strings.TrimSpace(reply) == "" {
		return fmt.Errorf("turn completed with stop reason %q but an empty reply — the agent produced nothing", stopReason)
	}

	summary := turnSummary{
		SessionID:     sessionID,
		Command:       client.Command(),
		ModelsAvail:   avail,
		CurrentModel:  current,
		ConfigOptions: configCount,
		StopReason:    stopReason,
		ReplyChars:    len(reply),
		Duration:      time.Since(started).Round(time.Second).String(),
		Pending:       len(client.PendingRequests()),
	}
	if opts.jsonOut {
		summary.Reply = reply
		data, err := json.MarshalIndent(summary, "", "  ")
		if err != nil {
			return fmt.Errorf("encode summary: %w", err)
		}
		fmt.Println(string(data))
		return nil
	}
	if !opts.quiet {
		fmt.Println()
	}
	fmt.Fprintf(os.Stderr, "p1verify: turn done — stop reason %q, %d chars in %s, %d pending request(s)\n",
		stopReason, len(reply), summary.Duration, summary.Pending)
	return nil
}

// summarizeModels extracts the model probe from the raw `models` value of
// session/new (see acp.normalizeModels): {availableModels, currentModelId},
// or a bare list when the agent reports one.
func summarizeModels(models any) (avail int, current string) {
	switch m := models.(type) {
	case map[string]any:
		if list, ok := m["availableModels"].([]any); ok {
			avail = len(list)
		}
		current, _ = m["currentModelId"].(string)
	case []any:
		avail = len(m)
	}
	return avail, current
}
