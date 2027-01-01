package agent

import (
	"context"
	"fmt"
	"strings"
	"time"

	"expense-tracker/internal/model"
	"expense-tracker/internal/service"
)

// writeTools are mutating actions that must be confirmed by the user before
// they run. add_expense is deliberately not in this set: adding is cheap and
// easily undone, so it executes straight away.
var writeTools = map[string]bool{
	"update_expense": true,
	"delete_expense": true,
}

// PendingAction is a mutating tool call that is waiting for the user to
// confirm it in the UI. The client echoes it back verbatim to execute it.
type PendingAction struct {
	Tool    string                 `json:"tool"`
	Input   map[string]interface{} `json:"input"`
	Summary string                 `json:"summary"`
}

// ToolCall is a record of a tool the agent actually ran, surfaced to the UI so
// the user can see what the assistant did.
type ToolCall struct {
	Name   string                 `json:"name"`
	Input  map[string]interface{} `json:"input"`
	Result interface{}            `json:"result,omitempty"`
	Error  string                 `json:"error,omitempty"`
}

// Executor runs tool calls against the existing application services on behalf
// of one authenticated user.
type Executor struct {
	userID     string
	expenses   *service.ExpenseService
	categories *service.CategoryService
	budgets    *service.BudgetService

	// pending is set when a mutating tool was called without confirmation.
	pending *PendingAction
	// allowWrites bypasses the confirmation gate for a single pre-confirmed call.
	allowWrites bool
}

func NewExecutor(
	userID string,
	expenses *service.ExpenseService,
	categories *service.CategoryService,
	budgets *service.BudgetService,
) *Executor {
	return &Executor{
		userID:     userID,
		expenses:   expenses,
		categories: categories,
		budgets:    budgets,
	}
}

// Definitions is the tool schema advertised to the model.
func Definitions() []Tool {
	return []Tool{
		fn("list_categories",
			"List the user's expense categories with their ids. Use this if you need a category id or are unsure which categories exist.",
			object(nil, nil)),
		fn("add_expense",
			"Record a new expense for the user. "+
				"Use the category name (e.g. 'Food'); it is matched to the user's categories automatically. "+
				"Call this immediately once you know the amount — do not ask for confirmation.",
			object(map[string]interface{}{
				"amount":       prop("number", "Amount spent, in INR."),
				"category":     prop("string", "Category name, e.g. Food, Transport, Shopping, Bills, Entertainment, Health, Other."),
				"description":  prop("string", "Short description of what the money was spent on."),
				"expense_date": prop("string", "Date of the expense as YYYY-MM-DD. Defaults to today if omitted."),
			}, []string{"amount", "category"})),
		fn("list_expenses",
			"List the user's expenses, most recent first. Use this to find a specific expense (and its id) or to answer questions about individual transactions.",
			object(map[string]interface{}{
				"category":   prop("string", "Optional category name to filter by."),
				"start_date": prop("string", "Optional inclusive start date, YYYY-MM-DD."),
				"end_date":   prop("string", "Optional inclusive end date, YYYY-MM-DD."),
				"limit":      prop("integer", "Maximum number of expenses to return (default 20, max 50)."),
			}, nil)),
		fn("get_summary",
			"Get aggregated spending totals: overall total, count, a breakdown per category and per day of week. "+
				"This is the right tool for questions like 'how much did I spend this month' or 'what is my biggest category'.",
			object(map[string]interface{}{
				"start_date": prop("string", "Optional inclusive start date, YYYY-MM-DD."),
				"end_date":   prop("string", "Optional inclusive end date, YYYY-MM-DD."),
			}, nil)),
		fn("update_expense",
			"Change an existing expense. Find the expense with list_expenses first to get its id. Only the fields you pass are changed.",
			object(map[string]interface{}{
				"expense_id":   prop("string", "Id of the expense to update."),
				"amount":       prop("number", "New amount in INR."),
				"category":     prop("string", "New category name."),
				"description":  prop("string", "New description."),
				"expense_date": prop("string", "New date, YYYY-MM-DD."),
			}, []string{"expense_id"})),
		fn("delete_expense",
			"Delete an expense. Find the expense with list_expenses first to get its id.",
			object(map[string]interface{}{
				"expense_id": prop("string", "Id of the expense to delete."),
			}, []string{"expense_id"})),
		fn("get_budget",
			"Get the user's budget for a month. Use it together with get_summary to say how much budget is left.",
			object(map[string]interface{}{
				"month": prop("string", "Month as YYYY-MM. Defaults to the current month."),
			}, nil)),
		fn("set_budget",
			"Set or change the user's budget for a month.",
			object(map[string]interface{}{
				"month":  prop("string", "Month as YYYY-MM. Defaults to the current month."),
				"amount": prop("number", "Budget amount in INR."),
			}, []string{"amount"})),
	}
}

// Run dispatches a single tool call. The returned value is JSON-marshalled
// into the tool result handed back to the model.
func (e *Executor) Run(ctx context.Context, name string, input map[string]interface{}) (interface{}, error) {
	if writeTools[name] && !e.allowWrites {
		summary, err := e.describe(ctx, name, input)
		if err != nil {
			return nil, err
		}
		e.pending = &PendingAction{Tool: name, Input: input, Summary: summary}
		return map[string]interface{}{
			"status": "confirmation_required",
			"detail": summary + " The user has been shown a confirm button. " +
				"Tell them what you are about to do and ask them to confirm. Do not call this tool again.",
		}, nil
	}

	switch name {
	case "list_categories":
		return e.listCategories(ctx)
	case "add_expense":
		return e.addExpense(ctx, input)
	case "list_expenses":
		return e.listExpenses(ctx, input)
	case "get_summary":
		return e.getSummary(ctx, input)
	case "update_expense":
		return e.updateExpense(ctx, input)
	case "delete_expense":
		return e.deleteExpense(ctx, input)
	case "get_budget":
		return e.getBudget(ctx, input)
	case "set_budget":
		return e.setBudget(ctx, input)
	default:
		return nil, fmt.Errorf("unknown tool %q", name)
	}
}

// Confirm executes a previously gated tool call.
func (e *Executor) Confirm(ctx context.Context, action PendingAction) (interface{}, error) {
	e.allowWrites = true
	defer func() { e.allowWrites = false }()
	return e.Run(ctx, action.Tool, action.Input)
}

func (e *Executor) Pending() *PendingAction { return e.pending }

// ── individual tools ────────────────────────────────────────────────────────

func (e *Executor) listCategories(ctx context.Context) (interface{}, error) {
	cats, err := e.categories.List(ctx, e.userID)
	if err != nil {
		return nil, err
	}

	out := make([]map[string]string, 0, len(cats))
	for _, c := range cats {
		out = append(out, map[string]string{"id": c.ID, "name": c.Name})
	}
	return map[string]interface{}{"categories": out}, nil
}

func (e *Executor) addExpense(ctx context.Context, input map[string]interface{}) (interface{}, error) {
	amount := numArg(input, "amount")
	if amount <= 0 {
		return nil, fmt.Errorf("amount must be a positive number")
	}

	cat, err := e.resolveCategory(ctx, strArg(input, "category"))
	if err != nil {
		return nil, err
	}

	date := strArg(input, "expense_date")
	if date == "" {
		date = time.Now().Format("2006-01-02")
	}

	description := strArg(input, "description")
	if description == "" {
		description = cat.Name
	}

	exp, err := e.expenses.Create(ctx, e.userID, service.CreateExpenseInput{
		CategoryID:  cat.ID,
		Amount:      amount,
		Description: description,
		ExpenseDate: date,
	})
	if err != nil {
		return nil, err
	}

	return map[string]interface{}{
		"status":      "created",
		"id":          exp.ID,
		"amount":      exp.Amount,
		"category":    cat.Name,
		"description": exp.Description,
		"date":        exp.ExpenseDate.Format("2006-01-02"),
	}, nil
}

func (e *Executor) listExpenses(ctx context.Context, input map[string]interface{}) (interface{}, error) {
	filter := model.ExpenseFilter{UserID: e.userID, Limit: 20}

	if n := int(numArg(input, "limit")); n > 0 {
		if n > 50 {
			n = 50
		}
		filter.Limit = n
	}
	if name := strArg(input, "category"); name != "" {
		cat, err := e.resolveCategory(ctx, name)
		if err != nil {
			return nil, err
		}
		filter.CategoryID = cat.ID
	}
	if t, ok := dateArg(input, "start_date"); ok {
		filter.StartDate = &t
	}
	if t, ok := dateArg(input, "end_date"); ok {
		filter.EndDate = &t
	}

	expenses, _, err := e.expenses.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	out := make([]map[string]interface{}, 0, len(expenses))
	for _, x := range expenses {
		out = append(out, map[string]interface{}{
			"id":          x.ID,
			"amount":      x.Amount,
			"category":    x.CategoryName,
			"description": x.Description,
			"date":        x.ExpenseDate.Format("2006-01-02"),
		})
	}
	return map[string]interface{}{"expenses": out, "count": len(out)}, nil
}

func (e *Executor) getSummary(ctx context.Context, input map[string]interface{}) (interface{}, error) {
	var start, end *time.Time
	if t, ok := dateArg(input, "start_date"); ok {
		start = &t
	}
	if t, ok := dateArg(input, "end_date"); ok {
		end = &t
	}

	summary, err := e.expenses.Summary(ctx, e.userID, start, end)
	if err != nil {
		return nil, err
	}
	return summary, nil
}

func (e *Executor) updateExpense(ctx context.Context, input map[string]interface{}) (interface{}, error) {
	id := strArg(input, "expense_id")
	if id == "" {
		return nil, fmt.Errorf("expense_id is required")
	}

	current, err := e.findExpense(ctx, id)
	if err != nil {
		return nil, err
	}

	upd := service.UpdateExpenseInput{
		CategoryID:  current.CategoryID,
		Amount:      current.Amount,
		Description: current.Description,
		ExpenseDate: current.ExpenseDate.Format("2006-01-02"),
	}

	if v := numArg(input, "amount"); v > 0 {
		upd.Amount = v
	}
	if v := strArg(input, "description"); v != "" {
		upd.Description = v
	}
	if v := strArg(input, "expense_date"); v != "" {
		upd.ExpenseDate = v
	}
	if v := strArg(input, "category"); v != "" {
		cat, err := e.resolveCategory(ctx, v)
		if err != nil {
			return nil, err
		}
		upd.CategoryID = cat.ID
	}

	exp, err := e.expenses.Update(ctx, id, e.userID, upd)
	if err != nil {
		return nil, err
	}

	return map[string]interface{}{
		"status":      "updated",
		"id":          exp.ID,
		"amount":      exp.Amount,
		"description": exp.Description,
		"date":        exp.ExpenseDate.Format("2006-01-02"),
	}, nil
}

func (e *Executor) deleteExpense(ctx context.Context, input map[string]interface{}) (interface{}, error) {
	id := strArg(input, "expense_id")
	if id == "" {
		return nil, fmt.Errorf("expense_id is required")
	}

	if err := e.expenses.Delete(ctx, id, e.userID); err != nil {
		return nil, err
	}
	return map[string]interface{}{"status": "deleted", "id": id}, nil
}

func (e *Executor) getBudget(ctx context.Context, input map[string]interface{}) (interface{}, error) {
	month := strArg(input, "month")
	if month == "" {
		month = time.Now().Format("2006-01")
	}

	budget, err := e.budgets.GetByMonth(ctx, e.userID, month)
	if err != nil || budget == nil {
		// A missing budget is a normal answer, not a failure.
		return map[string]interface{}{"month": month, "budget": nil}, nil
	}
	return map[string]interface{}{"month": month, "budget": budget.Amount}, nil
}

func (e *Executor) setBudget(ctx context.Context, input map[string]interface{}) (interface{}, error) {
	month := strArg(input, "month")
	if month == "" {
		month = time.Now().Format("2006-01")
	}

	amount := numArg(input, "amount")
	if amount <= 0 {
		return nil, fmt.Errorf("amount must be a positive number")
	}

	budget, err := e.budgets.Upsert(ctx, e.userID, service.UpsertBudgetInput{Month: month, Amount: amount})
	if err != nil {
		return nil, err
	}
	return map[string]interface{}{"status": "saved", "month": month, "budget": budget.Amount}, nil
}

// ── helpers ─────────────────────────────────────────────────────────────────

// resolveCategory maps a free-text category name to one of the user's
// categories, falling back to "Other" so an add never fails on a typo.
func (e *Executor) resolveCategory(ctx context.Context, name string) (*model.Category, error) {
	cats, err := e.categories.List(ctx, e.userID)
	if err != nil {
		return nil, err
	}
	if len(cats) == 0 {
		return nil, fmt.Errorf("no categories exist for this user")
	}

	want := strings.ToLower(strings.TrimSpace(name))

	if want != "" {
		for i := range cats {
			if strings.ToLower(cats[i].Name) == want {
				return &cats[i], nil
			}
		}
		for i := range cats {
			lower := strings.ToLower(cats[i].Name)
			if strings.Contains(lower, want) || strings.Contains(want, lower) {
				return &cats[i], nil
			}
		}
	}

	for i := range cats {
		if strings.EqualFold(cats[i].Name, "Other") {
			return &cats[i], nil
		}
	}
	return &cats[0], nil
}

// findExpense looks an expense up by id within the user's recent expenses.
func (e *Executor) findExpense(ctx context.Context, id string) (*model.Expense, error) {
	expenses, _, err := e.expenses.List(ctx, model.ExpenseFilter{UserID: e.userID, Limit: 200})
	if err != nil {
		return nil, err
	}
	for i := range expenses {
		if expenses[i].ID == id {
			return &expenses[i], nil
		}
	}
	return nil, fmt.Errorf("expense %s not found", id)
}

// describe renders a human-readable one-liner for a gated write.
func (e *Executor) describe(ctx context.Context, name string, input map[string]interface{}) (string, error) {
	id := strArg(input, "expense_id")

	exp, err := e.findExpense(ctx, id)
	if err != nil {
		// Fall back to a generic description rather than failing the turn.
		return fmt.Sprintf("%s (%s)", strings.ReplaceAll(name, "_", " "), id), nil
	}

	target := fmt.Sprintf("₹%.2f for %q on %s", exp.Amount, exp.Description, exp.ExpenseDate.Format("2006-01-02"))

	if name == "delete_expense" {
		return "Delete " + target + ".", nil
	}

	changes := []string{}
	if v := numArg(input, "amount"); v > 0 {
		changes = append(changes, fmt.Sprintf("amount → ₹%.2f", v))
	}
	if v := strArg(input, "category"); v != "" {
		changes = append(changes, "category → "+v)
	}
	if v := strArg(input, "description"); v != "" {
		changes = append(changes, "description → "+v)
	}
	if v := strArg(input, "expense_date"); v != "" {
		changes = append(changes, "date → "+v)
	}
	if len(changes) == 0 {
		return "Update " + target + ".", nil
	}
	return "Update " + target + ": " + strings.Join(changes, ", ") + ".", nil
}

func strArg(input map[string]interface{}, key string) string {
	if v, ok := input[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

func numArg(input map[string]interface{}, key string) float64 {
	switch v := input[key].(type) {
	case float64:
		return v
	case int:
		return float64(v)
	}
	return 0
}

func dateArg(input map[string]interface{}, key string) (time.Time, bool) {
	s := strArg(input, key)
	if s == "" {
		return time.Time{}, false
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

func object(props map[string]interface{}, required []string) map[string]interface{} {
	if props == nil {
		props = map[string]interface{}{}
	}
	schema := map[string]interface{}{
		"type":       "object",
		"properties": props,
	}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

func prop(kind, description string) map[string]interface{} {
	return map[string]interface{}{"type": kind, "description": description}
}

// fn builds an OpenAI-style function tool definition.
func fn(name, description string, parameters interface{}) Tool {
	return Tool{
		Type: "function",
		Function: ToolFunction{
			Name:        name,
			Description: description,
			Parameters:  parameters,
		},
	}
}
