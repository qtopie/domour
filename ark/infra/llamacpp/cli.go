package llamacpp

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// RunCLI handles the "domour llamacpp" command-line invocation.
func RunCLI(args []string) error {
	return RunCLIWithOutput(args, os.Stdout)
}

// RunCLIWithOutput allows capturing stdout for testing.
func RunCLIWithOutput(args []string, out io.Writer) error {
	if len(args) == 0 {
		printUsage(out)
		return nil
	}

	subcmd := args[0]
	subargs := args[1:]

	switch subcmd {
	case "smoke":
		return runSmokeTest(out)
	case "generate":
		return runGenerateCLI(subargs, out)
	case "chat":
		return runChatCLI(subargs, out)
	case "forward":
		return runForwardCLI(subargs, out)
	case "help", "-h", "--help":
		printUsage(out)
		return nil
	default:
		return fmt.Errorf("unknown subcommand %q. Run 'domour llamacpp help' for usage", subcmd)
	}
}

func printUsage(out io.Writer) {
	fmt.Fprintln(out, "Usage: domour llamacpp <command> [arguments]")
	fmt.Fprintln(out, "")
	fmt.Fprintln(out, "Commands:")
	fmt.Fprintln(out, "  smoke                Run self-contained regression smoke test")
	fmt.Fprintln(out, "  generate [flags]     Execute text generation")
	fmt.Fprintln(out, "  chat     [flags]     Execute conversational multi-turn generation")
	fmt.Fprintln(out, "  forward  [flags]     Execute single-forward logits extraction")
}

func runSmokeTest(out io.Writer) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	fmt.Fprintln(out, "[llamacpp-smoke] Initializing llama.cpp engine...")
	engine, err := NewEngine(Config{UseStub: true})
	if err != nil {
		return fmt.Errorf("smoke test failed on init: %w", err)
	}
	defer func() { _ = engine.Close() }()

	if !engine.IsReady() {
		return fmt.Errorf("smoke test failed: engine not ready")
	}

	// 1. Test ForwardLogits
	fmt.Fprintln(out, "[llamacpp-smoke] Testing ForwardLogits...")
	fwdResp, err := engine.ForwardLogits(ctx, ForwardRequest{
		Prompt:        "The quick brown fox jumps",
		MarkerIndices: []int{0, 2},
	})
	if err != nil {
		return fmt.Errorf("smoke test failed on ForwardLogits: %w", err)
	}
	if len(fwdResp.Logits) != 2 {
		return fmt.Errorf("smoke test failed on ForwardLogits: expected 2 logits entries, got %d", len(fwdResp.Logits))
	}

	// 2. Test Generate
	fmt.Fprintln(out, "[llamacpp-smoke] Testing Generate...")
	genResp, err := engine.Generate(ctx, GenerateRequest{
		Prompt:    "Hello world",
		MaxTokens: 8,
	})
	if err != nil {
		return fmt.Errorf("smoke test failed on Generate: %w", err)
	}
	if genResp.CompletionTokens <= 0 || genResp.Content == "" {
		return fmt.Errorf("smoke test failed on Generate: empty completion")
	}

	// 3. Test Stream
	fmt.Fprintln(out, "[llamacpp-smoke] Testing Stream...")
	streamCh, err := engine.Stream(ctx, GenerateRequest{
		Prompt:    "Streaming test",
		MaxTokens: 4,
	})
	if err != nil {
		return fmt.Errorf("smoke test failed on Stream: %w", err)
	}

	chunksCount := 0
	for chunk := range streamCh {
		if chunk.Err != nil {
			return fmt.Errorf("smoke test failed on Stream chunk: %w", chunk.Err)
		}
		chunksCount++
	}
	if chunksCount == 0 {
		return fmt.Errorf("smoke test failed on Stream: no chunks received")
	}

	fmt.Fprintln(out, "✅ [llamacpp-smoke] All regression checks passed successfully!")
	return nil
}

func runGenerateCLI(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("generate", flag.ContinueOnError)
	fs.SetOutput(out)

	prompt := fs.String("prompt", "", "Input prompt text")
	modelPath := fs.String("model", "", "Path to model GGUF (optional for stub)")
	maxTokens := fs.Int("tokens", 32, "Max tokens to generate")
	temp := fs.Float64("temp", 0.7, "Sampling temperature")
	nCtx := fs.Int("ctx", 2048, "Context window size")

	if err := fs.Parse(args); err != nil {
		return err
	}

	if strings.TrimSpace(*prompt) == "" {
		return fmt.Errorf("--prompt is required")
	}

	engine, err := NewEngine(Config{
		ModelPath: *modelPath,
		NCtx:      uint32(*nCtx),
		UseStub:   *modelPath == "",
	})
	if err != nil {
		return err
	}
	defer func() { _ = engine.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	resp, err := engine.Generate(ctx, GenerateRequest{
		Prompt:      *prompt,
		MaxTokens:   *maxTokens,
		Temperature: float32(*temp),
	})
	if err != nil {
		return err
	}

	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(resp)
}

func runForwardCLI(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("forward", flag.ContinueOnError)
	fs.SetOutput(out)

	prompt := fs.String("prompt", "", "Input prompt text")
	markersStr := fs.String("markers", "0", "Comma-separated marker token indices (e.g. '0,2')")
	modelPath := fs.String("model", "", "Path to model GGUF (optional for stub)")
	nCtx := fs.Int("ctx", 2048, "Context window size")

	if err := fs.Parse(args); err != nil {
		return err
	}

	if strings.TrimSpace(*prompt) == "" {
		return fmt.Errorf("--prompt is required")
	}

	var markerIndices []int
	for _, part := range strings.Split(*markersStr, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		idx, err := strconv.Atoi(part)
		if err != nil {
			return fmt.Errorf("invalid marker index %q: %w", part, err)
		}
		markerIndices = append(markerIndices, idx)
	}

	if len(markerIndices) == 0 {
		return fmt.Errorf("at least one marker index is required")
	}

	engine, err := NewEngine(Config{
		ModelPath: *modelPath,
		NCtx:      uint32(*nCtx),
		UseStub:   *modelPath == "",
	})
	if err != nil {
		return err
	}
	defer func() { _ = engine.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	resp, err := engine.ForwardLogits(ctx, ForwardRequest{
		Prompt:        *prompt,
		MarkerIndices: markerIndices,
	})
	if err != nil {
		return err
	}

	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(resp)
}

func runChatCLI(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("chat", flag.ContinueOnError)
	fs.SetOutput(out)

	prompt := fs.String("prompt", "", "User message text (leave empty for interactive conversation)")
	systemPrompt := fs.String("system", "You are a helpful assistant.", "System prompt")
	modelPath := fs.String("model", "", "Path to model GGUF (optional, defaults to local model or stub)")
	maxTokens := fs.Int("tokens", 512, "Max tokens to generate per turn")
	temp := fs.Float64("temp", 0.7, "Sampling temperature")
	nCtx := fs.Int("ctx", 4096, "Context window size")

	if err := fs.Parse(args); err != nil {
		return err
	}

	actualModelPath := *modelPath
	if actualModelPath == "" {
		if envModel := os.Getenv("DOMOUR_MODEL_PATH"); envModel != "" {
			actualModelPath = envModel
		} else if home, err := os.UserHomeDir(); err == nil && home != "" {
			defaultGemma := filepath.Join(home, ".cosmos-star", "data", "llamacpp", "models", "google_gemma-4-26B-A4B-it-Q4_K_M.gguf")
			if _, err := os.Stat(defaultGemma); err == nil {
				actualModelPath = defaultGemma
			}
		}
	}

	engine, err := NewEngine(Config{
		ModelPath: actualModelPath,
		NCtx:      uint32(*nCtx),
		UseStub:   actualModelPath == "",
	})
	if err != nil {
		return err
	}
	defer func() { _ = engine.Close() }()

	if strings.TrimSpace(*prompt) == "" {
		return runInteractiveChatREPL(engine, actualModelPath, *systemPrompt, *maxTokens, float32(*temp), out)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	resp, err := engine.Chat(ctx, ChatRequest{
		Messages: []ChatMessage{
			{Role: "system", Content: *systemPrompt},
			{Role: "user", Content: *prompt},
		},
		MaxTokens:   *maxTokens,
		Temperature: float32(*temp),
	})
	if err != nil {
		return err
	}

	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(resp)
}

func runInteractiveChatREPL(engine Engine, modelName, systemPrompt string, maxTokens int, temp float32, out io.Writer) error {
	displayName := modelName
	if displayName == "" {
		displayName = "pure-go stub"
	}
	fmt.Fprintln(out, "=========================================================")
	fmt.Fprintf(out, " Domour LlamaCpp 实时交互对话控制台 (Interactive REPL)\n")
	fmt.Fprintf(out, " 当前模型: %s\n", displayName)
	fmt.Fprintln(out, " 提示: 输入消息后回车发送，输入 'exit' 或 'quit' 退出")
	fmt.Fprintln(out, "       输入 '/clear' 清空上下文历史")
	fmt.Fprintln(out, "=========================================================")
	fmt.Fprintln(out, "")

	scanner := bufio.NewScanner(os.Stdin)
	var history []ChatMessage
	if systemPrompt != "" {
		history = append(history, ChatMessage{Role: "system", Content: systemPrompt})
	}

	for {
		fmt.Fprint(out, "user> ")
		if !scanner.Scan() {
			break
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if line == "exit" || line == "quit" {
			fmt.Fprintln(out, "再见！")
			break
		}
		if line == "/clear" {
			history = nil
			if systemPrompt != "" {
				history = append(history, ChatMessage{Role: "system", Content: systemPrompt})
			}
			fmt.Fprintln(out, "[上下文已清空]")
			continue
		}

		history = append(history, ChatMessage{Role: "user", Content: line})
		fmt.Fprint(out, "assistant> ")

		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
		stream, err := engine.ChatStream(ctx, ChatRequest{
			Messages:    history,
			MaxTokens:   maxTokens,
			Temperature: temp,
		})
		if err != nil {
			cancel()
			fmt.Fprintf(out, "\n[错误]: %v\n\n", err)
			continue
		}

		var fullReply strings.Builder
		for chunk := range stream {
			if chunk.Err != nil {
				fmt.Fprintf(out, "\n[流式错误]: %v\n", chunk.Err)
				break
			}
			fmt.Fprint(out, chunk.Text)
			fullReply.WriteString(chunk.Text)
		}
		cancel()
		fmt.Fprintln(out)
		fmt.Fprintln(out)

		history = append(history, ChatMessage{Role: "assistant", Content: fullReply.String()})
	}
	return nil
}

