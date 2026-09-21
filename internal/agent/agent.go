package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// maxTurns bounds the tool-use loop so a confused model cannot spin forever.
const maxTurns = 6

var ErrNotConfigured = errors.New("assistant is not configured: set LLM_API_KEY in the backend environment")

// Turn is one exchange: what the assistant replied, which tools ran, and
// whether a write is waiting for confirmation.
type Turn struct {
	Reply     string         `json:"reply"`
	ToolCalls []ToolCall     `json:"tool_calls"`
	Pending   *PendingAction `json:"pending_action,omitempty"`
	Messages  []Message      `json:"messages"`
}

type Agent struct {
	client *Client
}

func New(client *Client) *Agent { return &Agent{client: client} }

func (a *Agent) Enabled() bool { return a.client != nil && a.client.Enabled() }

// Run drives the tool-use loop until the model answers without calling a tool.
// history is the prior conversation; userMessage is the new user input.
func (a *Agent) Run(ctx context.Context, ex *Executor, history []Message, userMessage string) (*Turn, error) {
	if !a.Enabled() {
		return nil, ErrNotConfigured
	}

	messages := append(trimHistory(history), Message{Role: "user", Content: userMessage})
	turn := &Turn{ToolCalls: []ToolCall{}}

	for i := 0; i < maxTurns; i++ {
		// The system prompt is rebuilt each call so it is never trimmed away
		// and always carries today's date.
		request := append([]Message{{Role: "system", Content: systemPrompt(ctx, ex)}}, messages...)

		reply, err := a.client.Complete(ctx, request, Definitions())
		if err != nil {
			return nil, err
		}

		messages = append(messages, *reply)

		if text := strings.TrimSpace(reply.Content); text != "" {
			turn.Reply = text
		}

		if len(reply.ToolCalls) == 0 {
			turn.Messages = messages
			return turn, nil
		}

		for _, call := range reply.ToolCalls {
			input := map[string]interface{}{}
			if args := strings.TrimSpace(call.Function.Arguments); args != "" && args != "null" {
				_ = json.Unmarshal([]byte(args), &input)
			}

			record := ToolCall{Name: call.Function.Name, Input: input}
			result, runErr := ex.Run(ctx, call.Function.Name, input)

			payload := ""
			if runErr != nil {
				record.Error = runErr.Error()
				payload = fmt.Sprintf(`{"error": %q}`, runErr.Error())
			} else {
				record.Result = result
				if encoded, mErr := json.Marshal(result); mErr == nil {
					payload = string(encoded)
				} else {
					payload = `{"error": "result could not be encoded"}`
				}
			}

			turn.ToolCalls = append(turn.ToolCalls, record)
			messages = append(messages, Message{
				Role:       "tool",
				ToolCallID: call.ID,
				Name:       call.Function.Name,
				Content:    payload,
			})
		}

		if p := ex.Pending(); p != nil {
			turn.Pending = p
		}
	}

	turn.Messages = messages
	if turn.Reply == "" {
		turn.Reply = "I wasn't able to finish that — could you rephrase it?"
	}
	return turn, nil
}

// RunConfirmed executes a write the user approved in the UI, then appends a
// short factual note to the transcript so the model stays in sync.
func (a *Agent) RunConfirmed(ctx context.Context, ex *Executor, history []Message, action PendingAction) (*Turn, error) {
	result, err := ex.Confirm(ctx, action)

	record := ToolCall{Name: action.Tool, Input: action.Input}
	reply := ""
	if err != nil {
		record.Error = err.Error()
		reply = "That didn't work: " + err.Error()
	} else {
		record.Result = result
		if action.Tool == "delete_expense" {
			reply = "Deleted."
		} else {
			reply = "Updated."
		}
	}

	messages := append(trimHistory(history),
		Message{Role: "user", Content: "[confirmed] " + action.Summary},
		Message{Role: "assistant", Content: reply},
	)

	return &Turn{
		Reply:     reply,
		ToolCalls: []ToolCall{record},
		Messages:  messages,
	}, nil
}

func systemPrompt(ctx context.Context, ex *Executor) string {
	now := time.Now()
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())

	var b strings.Builder
	b.WriteString("You are the assistant inside an expense tracking app. ")
	b.WriteString("You help the user record what they spent and answer questions about their spending, using the tools provided.\n\n")

	b.WriteString("Facts you can rely on:\n")
	b.WriteString(fmt.Sprintf("- Today is %s (%s).\n", now.Format("2006-01-02"), now.Format("Monday")))
	b.WriteString(fmt.Sprintf("- This month runs from %s to %s.\n", monthStart.Format("2006-01-02"), monthStart.AddDate(0, 1, -1).Format("2006-01-02")))
	b.WriteString(fmt.Sprintf("- Last month runs from %s to %s.\n", monthStart.AddDate(0, -1, 0).Format("2006-01-02"), monthStart.AddDate(0, 0, -1).Format("2006-01-02")))
	b.WriteString("- All amounts are Indian Rupees; write them as ₹1,250.\n")

	if cats, err := ex.categories.List(ctx, ex.userID); err == nil && len(cats) > 0 {
		names := make([]string, 0, len(cats))
		for _, c := range cats {
			names = append(names, c.Name)
		}
		b.WriteString("- The user's categories are: " + strings.Join(names, ", ") + ".\n")
	}

	b.WriteString("\nHow to behave:\n")
	b.WriteString("- Be brief and conversational. One or two sentences is usually right; no preamble like \"Sure!\".\n")
	b.WriteString("- When the user mentions spending money, record it straight away with add_expense. Do not ask for confirmation and do not ask for a category — pick the most sensible one yourself.\n")
	b.WriteString("- A message can contain several expenses. Record each one with its own add_expense call.\n")
	b.WriteString("- If an amount is genuinely missing, ask for just that.\n")
	b.WriteString("- For questions about totals, always call a tool and answer from the result. Never estimate or invent a number.\n")
	b.WriteString("- To change or delete something, find it with list_expenses first, then call the tool with its id. Those two tools ask the user to confirm in the UI; when a tool says confirmation_required, simply tell the user what you are about to do and stop.\n")
	b.WriteString("- After recording an expense, confirm it back in a short line, e.g. \"Added ₹250 for lunch under Food.\"\n")

	return b.String()
}

// trimHistory keeps the transcript bounded. It must not cut between an
// assistant message that requested tools and the tool results that answer it,
// so it only ever cuts at a plain user message.
func trimHistory(history []Message) []Message {
	const maxMessages = 24

	start := 0
	if len(history) > maxMessages {
		start = len(history) - maxMessages
	}

	for start < len(history) && !isUserTurn(history[start]) {
		start++
	}
	history = history[start:]

	out := make([]Message, 0, len(history))
	for _, m := range history {
		// A stale system prompt from an older turn would only duplicate the
		// fresh one prepended on every request.
		if m.Role == "system" {
			continue
		}
		out = append(out, m)
	}
	return out
}

func isUserTurn(m Message) bool {
	return m.Role == "user" && m.ToolCallID == ""
}
