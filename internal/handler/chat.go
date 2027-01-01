package handler

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"expense-tracker/internal/agent"
	"expense-tracker/internal/middleware"
	"expense-tracker/internal/response"
	"expense-tracker/internal/service"
)

type ChatHandler struct {
	agent           *agent.Agent
	expenseService  *service.ExpenseService
	categoryService *service.CategoryService
	budgetService   *service.BudgetService
}

func NewChatHandler(
	a *agent.Agent,
	expenseService *service.ExpenseService,
	categoryService *service.CategoryService,
	budgetService *service.BudgetService,
) *ChatHandler {
	return &ChatHandler{
		agent:           a,
		expenseService:  expenseService,
		categoryService: categoryService,
		budgetService:   budgetService,
	}
}

type chatRequest struct {
	Message string          `json:"message"`
	History []agent.Message `json:"history"`
	// Confirm carries back a pending action the user approved in the UI.
	Confirm *agent.PendingAction `json:"confirm"`
}

// Send handles one turn of the assistant conversation.
func (h *ChatHandler) Send(c *gin.Context) {
	userID := middleware.GetUserID(c)

	var req chatRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "invalid request body")
		return
	}

	if req.Confirm == nil && req.Message == "" {
		response.ValidationError(c, "message is required")
		return
	}

	if !h.agent.Enabled() {
		response.Error(c, http.StatusServiceUnavailable, "ASSISTANT_DISABLED",
			"assistant is not configured: set LLM_API_KEY in the backend environment")
		return
	}

	executor := agent.NewExecutor(userID, h.expenseService, h.categoryService, h.budgetService)
	ctx := c.Request.Context()

	var (
		turn *agent.Turn
		err  error
	)
	if req.Confirm != nil {
		turn, err = h.agent.RunConfirmed(ctx, executor, req.History, *req.Confirm)
	} else {
		turn, err = h.agent.Run(ctx, executor, req.History, req.Message)
	}

	if err != nil {
		if errors.Is(err, agent.ErrNotConfigured) {
			response.Error(c, http.StatusServiceUnavailable, "ASSISTANT_DISABLED", err.Error())
			return
		}
		response.InternalError(c, "assistant failed: "+err.Error())
		return
	}

	response.Success(c, http.StatusOK, turn)
}

// Status lets the UI show or hide the assistant without a failed round trip.
func (h *ChatHandler) Status(c *gin.Context) {
	response.Success(c, http.StatusOK, gin.H{"enabled": h.agent.Enabled()})
}
