package agent

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"bareloop/internal/ir"
	"bareloop/internal/llm"
)

// A fake LLM for size scenarios: it answers every request the moment it is asked, and it prices every
// request the way a server would — by what it was handed — times a tokenizer ratio the test chooses. The
// ratio is the point. Our own estimator is bytes/4 (asm.Estimate), and the measured world sits somewhere
// between 2.5 and 3.2 bytes/token for ordinary text, which is one model and one paragraph, not a law. So
// a scenario that hard-codes a realistic ratio tests the sample; a scenario that sweeps a bracket tests
// the logic. See trigger_scenarios_test.go for the conversations and what they demand.
//
// The provider records every request in arrival order, turn and summary alike, so a test can read back
// what the session actually put on the wire rather than trusting what it meant to send.

// bracketAsk is one request as the fake server saw it, with its own verdict.
type bracketAsk struct {
	kind   string // "turn" or "summary"
	bytes  int    // the same measurement for both kinds, taken the same way
	tokens int    // what this scenario's tokenizer says that costs
	kept   bool   // false = over the window, refused
	window int    // the server's window AT THAT MOMENT: a replay scenario changes it mid-run, and every
	// promise about "was this near the line" must be asked against the ruler in force, not against the
	// window the session happened to start with.
	text bool // a kept turn that answered with prose rather than another tool call
	req  llm.Request
}

// bracketLLM is a provider with a window, a tokenizer and a tool habit, all of the test's choosing.
type bracketLLM struct {
	mu         sync.Mutex
	window     int // the model's context, reported by NCTX exactly as llama.cpp reports it
	num        int // tokens = bytes × num/den
	den        int
	tool       string // when set, replies ask for this tool until toolRounds is spent
	toolRounds int    // how many tool calls this run may make before it answers
	argsWords  int    // the size of a tool call's arguments — an agent writing a big file
	sums       int    // which summary call this is, so a later round can be seen reading the earlier one
	turns      int    // which turn of this run it is
	asks       []bracketAsk
}

func (b *bracketLLM) Name() string { return "bracket" }

func (b *bracketLLM) NCTX(context.Context) int { return b.windowNow() }

// setWindow is the ops person: the model gets a smaller context overnight. Nothing tells the session —
// it keeps the number it probed until a request is refused for size, and the refusal is what re-probes
// (nctx.go). That gap is where a replay chain comes from: the path was built under the old, larger
// ruler, and the one it is graded against now is shorter than the conversation.
func (b *bracketLLM) setWindow(n int) {
	b.mu.Lock()
	b.window = n
	b.mu.Unlock()
}

// price measures a request the way a server would: by what it was handed. One formula for both kinds, so
// a turn and the summary sent to rescue it are graded by the same ruler — which is exactly the property
// the field incidents turned on: when the ruler disagrees between those two, the rescue cannot happen.
func (b *bracketLLM) price(req llm.Request) (int, int) {
	n := len(fmt.Sprint(req.Messages))
	return n, n * b.num / b.den
}

// windowNow reads the window under the lock: the scenario moves it with setWindow while the session's
// goroutines are pricing requests.
func (b *bracketLLM) windowNow() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.window
}

// refuse is the sentence internal/llm builds for llama.cpp's answer to an oversized request, with the
// two numbers that make it useful kept in: the size that was refused, and the window.
func (b *bracketLLM) refuse(tokens, win int) error {
	return fmt.Errorf("llm: 400 Bad Request: {\"error\":{\"code\":\"exceed_context_size_error\",\"message\":\"request (%d tokens) exceeds the available context size (%d tokens), try increasing it\",\"n_prompt_tokens\":%d,\"n_ctx\":%d}}",
		tokens, win, tokens, win)
}

func (b *bracketLLM) Stream(_ context.Context, req llm.Request) (<-chan llm.Event, error) {
	size, tokens := b.price(req)
	win := b.windowNow()
	if tokens > win {
		b.record(bracketAsk{kind: "turn", bytes: size, tokens: tokens, window: win, req: req})
		return nil, b.refuse(tokens, win)
	}

	b.mu.Lock()
	b.turns++
	turn := b.turns
	tool, rounds, argsWords := b.tool, b.toolRounds, b.argsWords
	b.mu.Unlock()

	out := make(chan llm.Event, 2)
	usage := &ir.Usage{PromptTokens: tokens, CompletionTokens: 40, HasPrompt: true}
	if tool != "" && turn <= rounds {
		// A tool call carrying a payload: an agent writing a file, which is the moment a conversation
		// stops looking like a conversation and starts looking like a path of calls and results.
		b.record(bracketAsk{kind: "turn", bytes: size, tokens: tokens, kept: true, req: req})
		args := fmt.Sprintf(`{"timezone":"T%d %s"}`, turn, strings.Repeat("y ", argsWords))
		out <- llm.Event{ToolCalls: []llm.ToolCallDelta{{Index: 0, ID: fmt.Sprintf("c%d", turn), Name: tool, Args: args}}}
		out <- llm.Event{FinishReason: "tool_calls", Usage: usage}
	} else {
		b.record(bracketAsk{kind: "turn", bytes: size, tokens: tokens, kept: true, window: win, text: true, req: req})
		out <- llm.Event{Content: "ack"}
		out <- llm.Event{FinishReason: "stop", Usage: usage}
	}
	close(out)
	return out, nil
}

func (b *bracketLLM) Complete(_ context.Context, req llm.Request) (*llm.Result, error) {
	size, tokens := b.price(req)
	win := b.windowNow()
	if tokens > win {
		b.record(bracketAsk{kind: "summary", bytes: size, tokens: tokens, window: win, req: req})
		return nil, b.refuse(tokens, win)
	}
	b.record(bracketAsk{kind: "summary", bytes: size, tokens: tokens, kept: true, window: win, req: req})
	// Numbered, so a replay round is recognisable by the one thing that distinguishes it: it reads the
	// summary the previous round committed.
	b.mu.Lock()
	b.sums++
	n := b.sums
	b.mu.Unlock()
	return &llm.Result{Content: fmt.Sprintf("summary#%d of the earlier turns", n), FinishReason: "stop",
		Usage: &ir.Usage{PromptTokens: tokens, CompletionTokens: 8, HasPrompt: true}}, nil
}

func (b *bracketLLM) record(a bracketAsk) {
	b.mu.Lock()
	b.asks = append(b.asks, a)
	b.mu.Unlock()
}

func (b *bracketLLM) history() []bracketAsk {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]bracketAsk(nil), b.asks...)
}

// count is how many requests have been seen so far. A test that sends a message and finds the number
// unchanged has learned something no assertion on the last request can say: the message never left
// the process.
func (b *bracketLLM) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.asks)
}

// firstConversationRole is the role of the first message after the system prompt — the entry a compaction
// left at the front of the path, which must never be a tool result (docs/compact-logic.md ①: its call
// would have been summarized behind it, and the server would be handed an answer to a question it never
// saw asked).
func firstConversationRole(req llm.Request) string {
	for _, m := range req.Messages {
		if m.Role == "system" {
			continue
		}
		return m.Role
	}
	return ""
}

func verdictOf(a bracketAsk) string {
	switch {
	case !a.kept:
		return "refusal"
	case a.kind == "summary":
		return "summary"
	case a.text:
		return "prose answer"
	default:
		return "tool call"
	}
}

// clipAskForTest keeps a wire dump short enough to read inside a failure message. Named apart from the
// package's other clipper so this file cannot collide with a neighbour's helper.
func clipAskForTest(s string, n int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}
