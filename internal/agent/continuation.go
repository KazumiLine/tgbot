package agent

import (
	"context"
	"strings"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

const (
	maxTextContinuations    = 3
	maxTruncatedToolRetries = 2
)

// continuationChatModel wraps a ToolCallingChatModel to handle outputs
// truncated by max_tokens (finish_reason == "length"):
//   - Truncated text (no tool calls): asks the model to continue from where
//     it left off (up to 3 times) and stitches the output and usage.
//   - Truncated tool calls: never executes partial/corrupted tool calls;
//     asks the model to retry with smaller arguments (up to 2 times).
type continuationChatModel struct {
	inner   model.ToolCallingChatModel
	onEvent func(accountID, kind, detail string)
}

func newContinuationChatModel(inner model.ToolCallingChatModel, onEvent func(accountID, kind, detail string)) *continuationChatModel {
	return &continuationChatModel{inner: inner, onEvent: onEvent}
}

func isLengthTruncated(msg *schema.Message) bool {
	if msg == nil || msg.ResponseMeta == nil {
		return false
	}
	fr := strings.ToLower(strings.TrimSpace(msg.ResponseMeta.FinishReason))
	return fr == "length" || fr == "max_tokens"
}

func addUsage(dst, src *schema.Message) {
	if dst == nil || src == nil || src.ResponseMeta == nil || src.ResponseMeta.Usage == nil {
		return
	}
	if dst.ResponseMeta == nil {
		dst.ResponseMeta = &schema.ResponseMeta{}
	}
	if dst.ResponseMeta.Usage == nil {
		dst.ResponseMeta.Usage = &schema.TokenUsage{}
	}
	dst.ResponseMeta.Usage.PromptTokens += src.ResponseMeta.Usage.PromptTokens
	dst.ResponseMeta.Usage.CompletionTokens += src.ResponseMeta.Usage.CompletionTokens
	dst.ResponseMeta.Usage.TotalTokens += src.ResponseMeta.Usage.TotalTokens
	dst.ResponseMeta.Usage.PromptTokenDetails.CachedTokens += src.ResponseMeta.Usage.PromptTokenDetails.CachedTokens
}

func (m *continuationChatModel) Generate(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	out, err := m.inner.Generate(ctx, input, opts...)
	if err != nil || out == nil || !isLengthTruncated(out) {
		return out, err
	}

	acctID := accountIDFromContext(ctx)

	// Case 1: Truncated tool call(s) — do NOT execute them; instruct model to retry smaller.
	if len(out.ToolCalls) > 0 {
		work := append([]*schema.Message{}, input...)
		for retry := 0; retry < maxTruncatedToolRetries && isLengthTruncated(out) && len(out.ToolCalls) > 0; retry++ {
			if m.onEvent != nil {
				m.onEvent(acctID, "truncated_tool_call_retry", "finish_reason=length tool_calls_dropped")
			}
			work = append(work, schema.UserMessage(
				"<system-reminder>Your previous tool call was truncated due to max_tokens output limit and was NOT executed. "+
					"Please retry with smaller arguments or break the task into smaller steps.</system-reminder>"))
			next, nerr := m.inner.Generate(ctx, work, opts...)
			if nerr != nil || next == nil {
				out.ToolCalls = nil
				return out, nerr
			}
			addUsage(next, out)
			out = next
		}
		if isLengthTruncated(out) && len(out.ToolCalls) > 0 {
			out.ToolCalls = nil
		}
		return out, nil
	}

	// Case 2: Truncated assistant text — automatically continue up to maxTextContinuations times.
	combined := out.Content
	work := append([]*schema.Message{}, input...)
	for cont := 0; cont < maxTextContinuations && isLengthTruncated(out) && len(out.ToolCalls) == 0; cont++ {
		if m.onEvent != nil {
			m.onEvent(acctID, "output_continuation", "finish_reason=length")
		}
		work = append(work,
			schema.AssistantMessage(out.Content, nil),
			schema.UserMessage("Continue directly from where you left off. Do not repeat what you already wrote."),
		)
		next, nerr := m.inner.Generate(ctx, work, opts...)
		if nerr != nil || next == nil {
			break
		}
		addUsage(out, next)
		if next.Content != "" {
			combined += next.Content
		}
		if next.ResponseMeta != nil {
			out.ResponseMeta.FinishReason = next.ResponseMeta.FinishReason
		}
		if len(next.ToolCalls) > 0 {
			out.ToolCalls = next.ToolCalls
			break
		}
		if !isLengthTruncated(next) {
			break
		}
	}
	out.Content = combined
	return out, nil
}

func (m *continuationChatModel) Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	return m.inner.Stream(ctx, input, opts...)
}

func (m *continuationChatModel) WithTools(tools []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	bound, err := m.inner.WithTools(tools)
	if err != nil {
		return nil, err
	}
	return &continuationChatModel{inner: bound, onEvent: m.onEvent}, nil
}
