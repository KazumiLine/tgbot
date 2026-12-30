// Package agent isolates Eino behind our own interfaces (ADR-0003).
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/cloudwego/eino-ext/components/model/claude"
	"github.com/cloudwego/eino-ext/components/model/gemini"
	"github.com/cloudwego/eino-ext/components/model/ollama"
	"github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
	"google.golang.org/genai"

	"tgagent/internal/core"
)

// Message is the agent-layer conversation message type. It aliases the
// Eino schema type so callers (pipeline) depend on this package's API
// surface rather than Eino directly; swapping the underlying framework
// only touches this package.
type Message = schema.Message

// Tool is one callable tool offered to a run.
type Tool = tool.BaseTool

// UserMessage / AssistantMessage / SystemMessage build history entries
// without callers importing Eino.
func UserMessage(content string) *Message { return schema.UserMessage(content) }
func AssistantMessage(content string) *Message {
	return schema.AssistantMessage(content, nil)
}
func SystemMessage(content string) *Message { return schema.SystemMessage(content) }

// UserImageMessage builds a multimodal user message carrying text and a base64-encoded image.
func UserImageMessage(text, base64Data, mimeType string) *Message {
	if base64Data == "" || mimeType == "" {
		return schema.UserMessage(text)
	}
	b64 := base64Data
	return &schema.Message{
		Role: schema.User,
		UserInputMultiContent: []schema.MessageInputPart{
			{Type: schema.ChatMessagePartTypeText, Text: text},
			{
				Type: schema.ChatMessagePartTypeImageURL,
				Image: &schema.MessageInputImage{
					MessagePartCommon: schema.MessagePartCommon{
						Base64Data: &b64,
						MIMEType:   mimeType,
					},
					Detail: schema.ImageURLDetailAuto,
				},
			},
		},
	}
}

// Agent is one configured agent instance (instruction + tools bound),
// ready to execute turns. Created via AgentFactory.
type Agent interface {
	Run(ctx context.Context, accountID string, history []*Message) (*Result, error)
}

// AgentFactory builds Agent instances from a model profile. Runner is
// the production implementation; tests may substitute a fake factory.
type AgentFactory interface {
	NewAgent(ctx context.Context, p Profile, instruction string, tools []Tool, maxIterations int) (Agent, error)
}

// ToolRegistry resolves the tool set for one run from the user's query
// (tool narrowing lives behind this interface; the pipeline adapts the
// tools package to it).
type ToolRegistry interface {
	ToolsForQuery(query string) []Tool
}

// Profile is a model provider configuration (API key already decrypted).
type Profile struct {
	ID              string
	Name            string
	Provider        string // openai | anthropic | gemini | ollama
	BaseURL         string
	Model           string
	APIKey          string
	Temperature     float32
	MaxTokens       int
	FallbackProfile *Profile
	// DisableThinking: when true, OpenAI-compatible requests carry
	// "reasoning_effort":"none". False (default) sends no
	// reasoning_effort, leaving the model's own default.
	DisableThinking bool
}

// ModelFactory builds Eino chat models from profiles.
type ModelFactory struct{}

func (ModelFactory) Build(ctx context.Context, p Profile) (model.ToolCallingChatModel, error) {
	temp := p.Temperature
	maxTok := p.MaxTokens
	if maxTok <= 0 {
		maxTok = 4096
	}
	switch strings.ToLower(p.Provider) {
	case "openai", "openai-compatible", "":
		cfg := &openai.ChatModelConfig{
			APIKey: p.APIKey, BaseURL: p.BaseURL, Model: p.Model,
			Temperature: &temp, MaxTokens: &maxTok, Timeout: 180 * time.Second,
			HTTPClient: &http.Client{Timeout: 180 * time.Second, Transport: cacheUsageTransport{}},
		}
		if p.DisableThinking {
			cfg.ExtraFields = map[string]any{"reasoning_effort": "none"}
		}
		return openai.NewChatModel(ctx, cfg)
	case "anthropic", "claude":
		cfg := &claude.Config{APIKey: p.APIKey, Model: p.Model, MaxTokens: maxTok, Temperature: &temp}
		if p.BaseURL != "" {
			cfg.BaseURL = &p.BaseURL
		}
		return claude.NewChatModel(ctx, cfg)
	case "gemini", "google":
		cc := &genai.ClientConfig{APIKey: p.APIKey, Backend: genai.BackendGeminiAPI}
		if p.BaseURL != "" {
			cc.HTTPOptions = genai.HTTPOptions{BaseURL: p.BaseURL, APIVersion: "v1beta"}
		}
		client, err := genai.NewClient(ctx, cc)
		if err != nil {
			return nil, err
		}
		mt := maxTok
		return gemini.NewChatModel(ctx, &gemini.Config{
			Client: client, Model: p.Model, Temperature: &temp, MaxTokens: &mt,
		})
	case "ollama":
		base := p.BaseURL
		if base == "" {
			base = "http://localhost:11434"
		}
		return ollama.NewChatModel(ctx, &ollama.ChatModelConfig{
			BaseURL: base, Model: p.Model, Timeout: 300 * time.Second,
		})
	default:
		return nil, fmt.Errorf("unknown provider %q", p.Provider)
	}
}

// Usage is token usage of one run.
type Usage struct {
	Prompt, Completion int
	// Cached is the number of prompt tokens served from the provider's
	// prompt cache (prefix cache hit).
	Cached int
}

// Result of an agent run.
type Result struct {
	Text string
	// ToolCalls counts tool invocations made during the run (used by
	// the pipeline stop-check: a hand-back reply that used no tools
	// gets pushed back on unattended runs).
	ToolCalls  int
	Usage      Usage
	StopReason string
}

// Runner executes one agent turn with tools. It implements AgentFactory.
type Runner struct {
	Factory ModelFactory
	// OnUsage, if set, is called with the owning account, profile and
	// usage after each run/generate, so usage_logs rows carry the
	// correct account_id (daily budget accounting depends on it).
	OnUsage func(accountID string, profile Profile, u Usage)
	// Sink, if set, receives run lifecycle events (run_start,
	// run_finish, run_error, generate_finish) for app_logs/observability.
	Sink core.EventSink
	// RetryConfig optionally overrides model retry/backoff/failover defaults.
	RetryConfig *RetryConfig
}

func (r *Runner) emit(accountID, kind, detail string) {
	if r.Sink != nil {
		r.Sink.OnEvent(accountID, kind, detail)
	}
}

var _ AgentFactory = (*Runner)(nil)

type accountIDCtxKey struct{}

func withAccountID(ctx context.Context, accountID string) context.Context {
	return context.WithValue(ctx, accountIDCtxKey{}, accountID)
}

func accountIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(accountIDCtxKey{}).(string)
	return id
}

func (r *Runner) buildModel(ctx context.Context, accountID string, p Profile) (model.ToolCallingChatModel, error) {
	primary, err := r.Factory.Build(ctx, p)
	if err != nil {
		return nil, err
	}
	var fallback model.ToolCallingChatModel
	if p.FallbackProfile != nil {
		if fb, ferr := r.Factory.Build(ctx, *p.FallbackProfile); ferr == nil {
			fallback = fb
		}
	}
	var cfg RetryConfig
	if r.RetryConfig != nil {
		cfg = *r.RetryConfig
	}
	if cfg.OnRetry == nil {
		cfg.OnRetry = func(attempt int, class ErrorClass, wait time.Duration, err error) {
			r.emit(accountID, "model_retry", fmt.Sprintf("model=%s attempt=%d class=%s wait=%s err=%v",
				p.Model, attempt, class.String(), wait.Round(time.Millisecond), err))
		}
	}
	if cfg.OnFailover == nil {
		cfg.OnFailover = func(err error) {
			fbModel := ""
			if p.FallbackProfile != nil {
				fbModel = p.FallbackProfile.Model
			}
			r.emit(accountID, "model_failover", fmt.Sprintf("from=%s to=%s err=%v", p.Model, fbModel, err))
		}
	}
	rm := newRetryingChatModel(primary, fallback, cfg)
	return newContinuationChatModel(rm, func(acct, kind, detail string) {
		r.emit(acct, kind, detail)
	}), nil
}

// chatAgent is the Agent produced by Runner.NewAgent.
type chatAgent struct {
	runner      *Runner
	profile     Profile
	instruction string
	baseModel   model.ToolCallingChatModel
	mw          *loopMiddleware
	adk         *adk.ChatModelAgent
}

func isMaxIterationsErr(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, adk.ErrExceedMaxIterations) ||
		strings.Contains(strings.ToLower(err.Error()), "exceeds max iterations")
}

func (a *chatAgent) Run(ctx context.Context, accountID string, history []*Message) (*Result, error) {
	r := a.runner
	ctx = withAccountID(ctx, accountID)
	r.emit(accountID, "run_start", fmt.Sprintf("model=%s history=%d", a.profile.Model, len(history)))
	var last string
	var usage Usage
	toolCalls := 0
	var stopReason string
	attemptHistory := history
	for attempt := 0; ; attempt++ {
		runner := adk.NewRunner(ctx, adk.RunnerConfig{Agent: a.adk, EnableStreaming: false})
		iter := runner.Run(ctx, attemptHistory)
		attemptLast := ""
		var rejection string // provider tool-call rejection detail, if this attempt hit one
		wrappedUp := false
		for {
			ev, ok := iter.Next()
			if !ok {
				break
			}
			if ev.Err != nil {
				if isMaxIterationsErr(ev.Err) && a.baseModel != nil {
					// Belt-and-suspenders graceful finish: never fail silently on
					// max iterations. Run one final tool-less model call over the
					// captured trace so the user gets a direct answer.
					trace, _ := a.mw.snapshot()
					if len(trace) == 0 {
						trace = make([]*schema.Message, 0, len(attemptHistory)+1)
						if strings.TrimSpace(a.instruction) != "" {
							trace = append(trace, schema.SystemMessage(a.instruction))
						}
						trace = append(trace, attemptHistory...)
					}
					trace = append(trace, schema.UserMessage(
						"[escaped: system-reminder>You have reached the maximum tool-call iterations for this turn. "+
							"Do NOT call any tools. Summarize what you have already found and answer the user directly. "+
							"If a venue, table, operator, or entity name could not be matched in the DB or logs, "+
							"tell the user what you searched and ask them to clarify which target they mean.[escaped: /system-reminder>"))
					r.emit(accountID, "graceful_wrapup", "reason=step_limit fallback=final_generate")
					out, ferr := a.baseModel.Generate(ctx, trace)
					if ferr == nil && out != nil {
						if out.ResponseMeta != nil && out.ResponseMeta.Usage != nil {
							usage.Prompt += out.ResponseMeta.Usage.PromptTokens
							usage.Completion += out.ResponseMeta.Usage.CompletionTokens
							usage.Cached += out.ResponseMeta.Usage.PromptTokenDetails.CachedTokens
						}
						// Detect a provider tool rejection before outgoing
						// sanitizing, which strips tool-error lines.
						if _, raw := core.ExtractInnerThoughts(out.Content, ""); isProviderToolErrorText(raw) {
							attemptLast = strings.TrimSpace(raw)
						} else if cleaned := core.SanitizeOutgoingText(out.Content); cleaned != "" {
							attemptLast = cleaned
						}
						stopReason = "step_limit"
						wrappedUp = true
						break
					}
				}
				if ctx.Err() == nil && isToolCallRejectionErr(ev.Err) {
					// Provider rejected a tool call's arguments: feed the
					// rejection back to the model and re-run (bounded below)
					// instead of aborting the turn.
					rejection = ev.Err.Error()
					break
				}
				r.emit(accountID, "run_error", ev.Err.Error())
				return nil, ev.Err
			}
			if ev.Output == nil || ev.Output.MessageOutput == nil {
				continue
			}
			msg, err := ev.Output.MessageOutput.GetMessage()
			if err != nil || msg == nil {
				continue
			}
			if msg.ResponseMeta != nil && msg.ResponseMeta.Usage != nil {
				usage.Prompt += msg.ResponseMeta.Usage.PromptTokens
				usage.Completion += msg.ResponseMeta.Usage.CompletionTokens
				usage.Cached += msg.ResponseMeta.Usage.PromptTokenDetails.CachedTokens
			}
			if msg.Role == schema.Tool {
				toolCalls++
			}
			if msg.Role == schema.Assistant && strings.TrimSpace(msg.Content) != "" {
				// Detect a provider tool rejection before outgoing
				// sanitizing, which strips tool-error lines; otherwise
				// the rejection would vanish and recovery never runs.
				_, raw := core.ExtractInnerThoughts(msg.Content, "")
				cleaned := core.SanitizeOutgoingText(msg.Content)
				if isProviderToolErrorText(raw) {
					attemptLast = strings.TrimSpace(raw)
				} else if cleaned != "" {
					attemptLast = cleaned
					if len(msg.ToolCalls) > 0 && !isProviderToolErrorText(cleaned) {
						if h := runHooksFromContext(ctx); h != nil && h.OnProgressText != nil && !h.Background {
							h.OnProgressText(ctx, cleaned)
						}
					}
				}
			}
		}
		if rejection == "" && !wrappedUp && isProviderToolErrorText(attemptLast) {
			// The provider returned its tool rejection as the assistant
			// message itself; that text must never become the reply.
			rejection = attemptLast
		}
		if rejection == "" {
			last = attemptLast
			break
		}
		if attempt >= maxToolErrorRecoveries || ctx.Err() != nil {
			r.emit(accountID, "tool_error_recovery_exhausted",
				fmt.Sprintf("attempts=%d class=%s", attempt+1, classifyToolErrorText(rejection)))
			var trace []*Message
			if a.mw != nil {
				trace, _ = a.mw.snapshot()
			}
			last = toolErrorExhaustedText(trace)
			stopReason = "tool_error_recovery_exhausted"
			break
		}
		r.emit(accountID, "tool_error_recovery",
			fmt.Sprintf("attempt=%d class=%s", attempt+1, classifyToolErrorText(rejection)))
		var trace []*Message
		if a.mw != nil {
			trace, _ = a.mw.snapshot()
		}
		attemptHistory = toolErrorRetryHistory(trace, attemptHistory, rejection)
	}
	if stopReason == "" && a.mw != nil {
		_, stopReason = a.mw.snapshot()
	}
	if isProviderToolErrorText(last) {
		// Safety net: no path may surface the provider error verbatim.
		last = toolErrorFallbackText
		if stopReason == "" {
			stopReason = "tool_error_recovery_exhausted"
		}
	}
	if r.OnUsage != nil {
		r.OnUsage(accountID, a.profile, usage)
	}
	finishDetail := fmt.Sprintf("model=%s prompt_tokens=%d cached_tokens=%d completion_tokens=%d tool_calls=%d",
		a.profile.Model, usage.Prompt, usage.Cached, usage.Completion, toolCalls)
	if stopReason != "" {
		finishDetail += " stop_reason=" + stopReason
	}
	r.emit(accountID, "run_finish", finishDetail)
	return &Result{Text: last, ToolCalls: toolCalls, Usage: usage, StopReason: stopReason}, nil
}

// unknownToolRefusal is the model-readable refusal returned when the LLM
// hallucinates or calls an unloaded tool.
func unknownToolRefusal(name string) (string, error) {
	if target, ok := toolNameAliases[strings.ToLower(strings.TrimSpace(name))]; ok {
		return fmt.Sprintf("Refused: you hold no tool named %q. The closest tool is %q, but it is not loaded in this run. Use search_tools to find available tools.", name, target), nil
	}
	return fmt.Sprintf("Refused: you hold no tool named %q. Use search_tools to find available tools.", name), nil
}

// unknownToolHandler returns a clear model-readable refusal instead of
// aborting the agent graph when the LLM hallucinates or calls an unloaded tool.
func unknownToolHandler(_ context.Context, name, _ string) (string, error) {
	return unknownToolRefusal(name)
}

// toolNameAliases maps common hallucinated tool names to the real tool.
var toolNameAliases = map[string]string{
	"read":       "file_read",
	"cat":        "file_read",
	"open":       "file_read",
	"read_file":  "file_read",
	"fileread":   "file_read",
	"file_open":  "file_read",
	"ls":         "file_list",
	"list_dir":   "file_list",
	"list_files": "file_list",
	"write":      "file_write",
	"write_file": "file_write",
	"image_view": "view_image",
	"view":       "view_image",
}

// aliasHandledByUnknownHandler reports whether an unknown call name is an
// alias whose target tool is loaded, so the unknown handler executes it.
func aliasHandledByUnknownHandler(name string, known map[string]bool) bool {
	target, ok := toolNameAliases[strings.ToLower(strings.TrimSpace(name))]
	return ok && known[target]
}

func buildKnownToolNames(tools []Tool) map[string]bool {
	m := make(map[string]bool, len(tools))
	for n := range buildToolNameMap(tools) {
		m[n] = true
	}
	return m
}

// buildToolSchemas caches each tool's parameter JSON schema by name
// for argument normalization before execution. Tools without a
// schema (or whose schema cannot be rendered) are simply absent:
// tag stripping still applies, type coercion does not.
func buildToolSchemas(tools []Tool) map[string]string {
	m := make(map[string]string, len(tools))
	ctx := context.Background()
	for _, t := range tools {
		if t == nil {
			continue
		}
		info, err := t.Info(ctx)
		if err != nil || info == nil || info.ParamsOneOf == nil {
			continue
		}
		js, err := info.ParamsOneOf.ToJSONSchema()
		if err != nil || js == nil {
			continue
		}
		raw, err := json.Marshal(js)
		if err != nil {
			continue
		}
		m[info.Name] = string(raw)
	}
	return m
}

func buildToolNameMap(tools []Tool) map[string]tool.BaseTool {
	m := make(map[string]tool.BaseTool, len(tools))
	ctx := context.Background()
	for _, t := range tools {
		if t == nil {
			continue
		}
		info, err := t.Info(ctx)
		if err != nil || info == nil {
			continue
		}
		m[info.Name] = t
	}
	return m
}

// makeUnknownToolHandler builds the UnknownToolsHandler for one agent.
// Eino's UnknownToolsHandler bypasses the tool-call middleware, so the
// handler itself takes part in step ordering: it claims the call's slot,
// waits for its turn, and always releases the slot afterwards. When the
// unknown name is an alias of a loaded tool (e.g. read -> file_read), the
// real tool is executed with the same arguments.
func makeUnknownToolHandler(mw *loopMiddleware) func(context.Context, string, string) (string, error) {
	return func(ctx context.Context, name, input string) (string, error) {
		mw.mu.Lock()
		sc := mw.currentStep
		mw.mu.Unlock()
		slot := sc.claimUnknownSlot(name)
		if slot != nil {
			defer slot.finish()
			sc.waitSlot(ctx, slot)
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if target, ok := toolNameAliases[strings.ToLower(strings.TrimSpace(name))]; ok {
			if t := mw.toolsByName[target]; t != nil {
				if inv, ok := t.(tool.InvokableTool); ok {
					if mw.runner != nil {
						mw.runner.emit(accountIDFromContext(ctx), "tool_alias", fmt.Sprintf("from=%s to=%s", name, target))
					}
					args := strings.TrimSpace(input)
					if args == "" {
						args = "{}"
					}
					// The unknown handler bypasses the tool-call
					// middleware, so argument normalization and G3
					// degradation happen here too.
					args = core.NormalizeToolArgsJSON(args, mw.toolSchemas[target])
					out, err := executeWithDegradation(ctx, mw.toolLedger(),
						target, args, mw.toolSchemas[target],
						mw.readOnlyMap[target], mw.currentIteration(),
						mw.degradeEmitter(ctx, target),
						func(c context.Context, a string) (string, error) {
							return inv.InvokableRun(c, a)
						})
					if err != nil {
						return out, err
					}
					return fmt.Sprintf("[note: %q is not a tool name; executed %q instead]\n%s", name, target, out), nil
				}
			}
		}
		// G3 unavailable: explicit do-not-retry + switch-path record.
		refusal, _ := unknownToolRefusal(name)
		mw.toolLedger().recordFailure(name, input, true, toolErrUnavailable, refusal, 1)
		if emit := mw.degradeEmitter(ctx, name); emit != nil {
			emit("classified", toolErrUnavailable, 1)
		}
		return refusal + "\n" + structuredToolFailure(name, input, toolErrUnavailable, 1, refusal, true), nil
	}
}

// DefaultMaxIterations is the generous default step ceiling for agent runs.
const DefaultMaxIterations = 20

// NewAgent builds a ChatModelAgent (ReAct) with the given tools.
// maxIterations bounds the loop (budget/loop guard); ctx timeout bounds time.
func (r *Runner) NewAgent(ctx context.Context, p Profile, instruction string,
	tools []Tool, maxIterations int) (Agent, error) {
	return r.newAgent(ctx, p, instruction, tools, maxIterations, nil)
}

// newAgent is NewAgent with optional tools that end the ReAct loop as soon
// as they are called (ReturnDirectly), used by the initial plan-exec pass
// for submit_plan.
func (r *Runner) newAgent(ctx context.Context, p Profile, instruction string,
	tools []Tool, maxIterations int, returnDirectly map[string]bool) (Agent, error) {
	m, err := r.buildModel(ctx, accountIDFromContext(ctx), p)
	if err != nil {
		return nil, err
	}
	if maxIterations <= 0 {
		maxIterations = DefaultMaxIterations
	}
	mw := &loopMiddleware{
		BaseChatModelAgentMiddleware: &adk.BaseChatModelAgentMiddleware{},
		runner:                       r,
		modelName:                    p.Model,
		maxIterations:                maxIterations,
		readOnlyMap:                  buildReadOnlyMap(tools),
		knownTools:                   buildKnownToolNames(tools),
		toolsByName:                  buildToolNameMap(tools),
		toolSchemas:                  buildToolSchemas(tools),
		ledger:                       newToolCallLedger(),
	}
	ag, err := adk.NewChatModelAgent(ctx, &adk.ChatModelAgentConfig{
		Name: "tgagent", Description: "Telegram agent",
		Instruction: instruction, Model: m, MaxIterations: maxIterations,
		ToolsConfig: adk.ToolsConfig{ToolsNodeConfig: compose.ToolsNodeConfig{
			Tools:               tools,
			UnknownToolsHandler: makeUnknownToolHandler(mw),
		}, ReturnDirectly: returnDirectly},
		Handlers: []adk.ChatModelAgentMiddleware{mw},
	})
	if err != nil {
		return nil, err
	}
	return &chatAgent{runner: r, profile: p, instruction: instruction, baseModel: m, mw: mw, adk: ag}, nil
}

// Run executes one agent turn. When RunHooks.PlanExec is enabled,
// the request enters a normal ReAct loop that may itself signal a plan
// (submit_plan); only then multi-step tasks run through
// plan-execute-replan with per-step ReAct loops.
func (r *Runner) Run(ctx context.Context, accountID string, p Profile, instruction string,
	history []*Message, tools []Tool, maxIterations int) (*Result, error) {
	ctx = withAccountID(ctx, accountID)
	if h := runHooksFromContext(ctx); h != nil && h.PlanExec != nil && h.PlanExec.Enabled {
		return r.runPlanExecute(ctx, accountID, p, instruction, history, tools, maxIterations, h.PlanExec)
	}
	return r.runSingleReAct(ctx, accountID, p, instruction, history, tools, maxIterations)
}

// Generate is a plain utility-model call (selective reply, summaries,
// learning proposals, condition checks). accountID attributes usage.
func (r *Runner) Generate(ctx context.Context, accountID string, p Profile, system, user string) (string, error) {
	m, err := r.buildModel(ctx, accountID, p)
	if err != nil {
		return "", err
	}
	msgs := []*Message{SystemMessage(system), UserMessage(user)}
	out, err := m.Generate(ctx, msgs)
	if err != nil {
		r.emit(accountID, "generate_error", err.Error())
		return "", err
	}
	var u Usage
	if out.ResponseMeta != nil && out.ResponseMeta.Usage != nil {
		ru := out.ResponseMeta.Usage
		u = Usage{Prompt: ru.PromptTokens, Completion: ru.CompletionTokens, Cached: ru.PromptTokenDetails.CachedTokens}
	}
	if r.OnUsage != nil {
		r.OnUsage(accountID, p, u)
	}
	r.emit(accountID, "generate_finish", fmt.Sprintf("model=%s prompt_tokens=%d cached_tokens=%d completion_tokens=%d",
		p.Model, u.Prompt, u.Cached, u.Completion))
	return out.Content, nil
}
