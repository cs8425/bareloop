package agent

// n_ctx resolution (the rule the operator set, and the reason a stale config was silent for days):
//
//	config not set            -> use what the server reports
//	config <  server         -> use config (the operator is deliberately spending less of the window)
//	config >  server         -> ignore config, use the server: sending more than the server has is a
//	                           guaranteed refusal, so a too-large config cannot be honoured
//	server reports nothing    -> use config
//	neither                   -> 0, and the UI asks the user to fill it in
//
// Which is one expression: min over the values that exist. The resolved number is runtime state
// only: it is never written back to config.json, so swapping in a server with a bigger or smaller
// window needs no config edit, and a config file copied to another machine keeps meaning "my
// ceiling", not "the window I last happened to measure".

import (
	"context"
	"strings"
	"time"
)

// probeTimeout caps one probe. The provider walks a few metadata endpoints ("/props", "/model",
// "/models") with its own short timeouts; this is the outer bound so a frozen server cannot add
// seconds to the first message of a session.
const probeTimeout = 6 * time.Second

// resolveNCTX is the rule above, as a function of two numbers.
func resolveNCTX(cfgNCTX, serverNCTX int) int {
	switch {
	case serverNCTX <= 0:
		return cfgNCTX // the server has no opinion (or has not been asked yet)
	case cfgNCTX <= 0:
		return serverNCTX // config is unset: the server decides
	case cfgNCTX < serverNCTX:
		return cfgNCTX // deliberate under-spend
	default:
		return serverNCTX // config cannot be honoured
	}
}

// nctxSource labels the decision for the log line. "unset" is the state that must be reported to
// the user: with no window there is no trigger level, no budget and no fit check.
func nctxSource(cfgNCTX, serverNCTX int) string {
	switch {
	case serverNCTX <= 0 && cfgNCTX <= 0:
		return "unset"
	case serverNCTX <= 0:
		return "config"
	case cfgNCTX <= 0:
		return "server"
	case cfgNCTX == serverNCTX:
		return "config (the server reports the same window)"
	case cfgNCTX < serverNCTX:
		return "config (below the server window)"
	default:
		return "server (config asked for more than the server has)"
	}
}

// isContextOverflow recognises the family of provider answers that mean "that request is larger
// than the window". llama.cpp is explicit (code exceed_context_size_error, and it even reports the
// real n_ctx); OpenAI-compatible servers use context_length_exceeded. A wrong guess here only
// costs the extra probe, so the patterns are deliberately generous.
func isContextOverflow(text string) bool {
	if text == "" {
		return false
	}
	t := strings.ToLower(text)
	for _, m := range []string{
		"exceed_context_size_error",
		"exceeds the available context size",
		"context_length_exceeded",
		"context length exceeded",
		"maximum context length",
		"exceeds the model",
		"context size exceeded",
		"please reduce your prompt",
	} {
		if strings.Contains(t, m) {
			return true
		}
	}
	return false
}

// sizeRefusal reads the two numbers a context refusal carries, when it carries any. llama.cpp spells them
// both ways — "request (60016 tokens) exceeds the available context size (24576 tokens), try increasing
// it" plus "n_prompt_tokens":60016,"n_ctx":24576 — and either form is enough to cut by. A zero means the
// provider gave no number, which instructs a single step down rather than skipping the cut: the refusal is
// still the measurement that said this ask was too big, whatever the arithmetic.
func sizeRefusal(text string) (prompt, window int) {
	if text == "" {
		return 0, 0
	}
	l := strings.ToLower(text)
	for _, key := range []string{"n_prompt_tokens", "n_prompt"} {
		if i := strings.Index(l, key); i >= 0 {
			if n, ok := firstNumberAfter(l, i+len(key)); ok {
				prompt = n
				break
			}
		}
	}
	for _, key := range []string{"n_ctx", "max_context", "context size ("} {
		if i := strings.Index(l, key); i >= 0 {
			if n, ok := firstNumberAfter(l, i+len(key)); ok {
				window = n
				break
			}
		}
	}
	if prompt == 0 {
		if i := strings.Index(l, "request ("); i >= 0 {
			if n, ok := firstNumberAfter(l, i+len("request (")); ok {
				prompt = n
			}
		}
	}
	if window == 0 {
		if i := strings.Index(l, "context size ("); i >= 0 {
			if n, ok := firstNumberAfter(l, i+len("context size (")); ok {
				window = n
			}
		}
	}
	return prompt, window
}

// firstNumberAfter reads the first run of digits following i, past whatever punctuation the provider puts
// between a key and its value, and stops at the first non-digit. It gives up on a character that is neither
// a digit nor a separator, so a longer key that merely shares a prefix is not mistaken for ours.
func firstNumberAfter(s string, i int) (int, bool) {
	n, started := 0, false
	for ; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			n = n*10 + int(c-'0')
			started = true
			continue
		}
		if started {
			break
		}
		if c != '"' && c != ':' && c != ' ' && c != '(' && c != '=' {
			return 0, false
		}
	}
	return n, started
}

// noteAskRefused remembers, for the window a refusal was measured against, how heavy the refused ask was
// on the ruler that planned it. The lightest refusal wins, exactly as bodyRefused does: it proves the lower
// wall, while a later heavier ask may have survived only because compaction shrank it. Weighed in our own
// units rather than the server's, because that is the number the next call can compare against — a server
// that bills 28,380 for what our ruler reads as 26,135 cannot be honoured by testing 26,135 < 28,380 and
// sending the same ask again. What the ruler CAN promise is monotone: fewer of the same entries is a
// strictly lighter request in every currency.
func (s *Session) noteAskRefused(nctx, askWeight int) {
	if askWeight <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.askRefusedNCTX != nctx {
		s.askRefused, s.askRefusedNCTX = 0, nctx // the window moved: this measurement is about another wall
	}
	if s.askRefused == 0 || askWeight < s.askRefused {
		s.askRefused = askWeight
	}
}

// askCeiling is the remembered weight of the lightest ask this window refused, or 0 when nothing has been
// refused yet (or the window has changed since, which makes the measurement someone else's problem).
func (s *Session) askCeiling(nctx int) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.askRefusedNCTX != nctx {
		return 0
	}
	return s.askRefused
}

// probeNCTX asks the server what its window is and re-derives the effective value.
//
// It is called at exactly two moments: once before a session sends anything, and once when the
// provider refused a request for being too large (which may mean the window got smaller while the
// session was idle). It never writes config, and it never holds the session lock while asking.
func (s *Session) probeNCTX(why string) {
	s.mu.Lock()
	if s.nctxProbing {
		s.mu.Unlock()
		return
	}
	s.nctxProbing = true
	cfgN := s.nctxCfg
	before := s.nctx
	prov := s.provider
	s.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	server := prov.NCTX(ctx)
	cancel()

	s.mu.Lock()
	s.nctxProbing = false
	s.nctxServer = server
	s.nctxProbed = true
	s.nctx = resolveNCTX(cfgN, server)
	after := s.nctx
	s.mu.Unlock()

	switch {
	case after == 0:
		s.logf("n_ctx: UNKNOWN (config unset, server %d, %s) - compaction and the fit check stay off; set llm.nCtx in Settings", server, why)
	case after == before:
		s.logf("n_ctx: %d from %s (config %d, server %d, %s)", after, nctxSource(cfgN, server), cfgN, server, why)
	default:
		s.logf("n_ctx: %d -> %d from %s (config %d, server %d, %s)", before, after, nctxSource(cfgN, server), cfgN, server, why)
	}
	s.emitState()
}

// needsProbe reports whether this process has never asked this session's server for its window.
// Probing once per session (plus the overflow retry) is the whole policy: a session that never
// sends pays no request, and a running session does not poll its own server.
func (s *Session) needsProbe() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.nctxProbed
}
