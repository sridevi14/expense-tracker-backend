package agent

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"
	"github.com/redis/go-redis/v9"

	"expense-tracker/internal/config"
	"expense-tracker/internal/repository"
	"expense-tracker/internal/service"
)

// TestExecutorLive exercises the agent's tools against a running Postgres and
// Redis. It skips when they are not reachable.
func TestExecutorLive(t *testing.T) {
	_ = godotenv.Load("../../.env")

	cfg, err := config.Load()
	if err != nil {
		t.Skipf("no config: %v", err)
	}

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil || pool.Ping(ctx) != nil {
		t.Skip("postgres not reachable")
	}
	defer pool.Close()

	rdb := redis.NewClient(&redis.Options{Addr: cfg.RedisURL, Password: cfg.RedisPassword})
	if rdb.Ping(ctx).Err() != nil {
		t.Skip("redis not reachable")
	}
	defer rdb.Close()

	userRepo := repository.NewUserRepository(pool)
	categoryRepo := repository.NewCategoryRepository(pool)
	expenseRepo := repository.NewExpenseRepository(pool)
	budgetRepo := repository.NewBudgetRepository(pool)

	authService := service.NewAuthService(userRepo, categoryRepo, cfg.JWTSecret)
	expenseService := service.NewExpenseService(expenseRepo, rdb)
	categoryService := service.NewCategoryService(categoryRepo)
	budgetService := service.NewBudgetService(budgetRepo)

	email := "agent-exec-" + time.Now().Format("20060102150405.000") + "@example.com"
	auth, err := authService.Register(ctx, service.RegisterInput{
		Email: email, Password: "Passw0rd!23", Name: "Executor Test",
	})
	if err != nil {
		t.Fatalf("register: %v", err)
	}

	ex := NewExecutor(auth.User.ID, expenseService, categoryService, budgetService)

	dump := func(label string, v interface{}) {
		encoded, _ := json.Marshal(v)
		t.Logf("%s -> %s", label, encoded)
	}

	// add_expense, including a category name that needs fuzzy matching.
	added, err := ex.Run(ctx, "add_expense", map[string]interface{}{
		"amount": 250.0, "category": "food", "description": "lunch",
	})
	if err != nil {
		t.Fatalf("add_expense: %v", err)
	}
	dump("add_expense", added)

	if _, err := ex.Run(ctx, "add_expense", map[string]interface{}{
		"amount": 80.0, "category": "cab", "description": "auto to office",
	}); err != nil {
		t.Fatalf("add_expense fuzzy: %v", err)
	}

	// get_summary
	summary, err := ex.Run(ctx, "get_summary", nil)
	if err != nil {
		t.Fatalf("get_summary: %v", err)
	}
	dump("get_summary", summary)

	// list_expenses
	listed, err := ex.Run(ctx, "list_expenses", map[string]interface{}{"limit": 5.0})
	if err != nil {
		t.Fatalf("list_expenses: %v", err)
	}
	dump("list_expenses", listed)

	// set_budget / get_budget
	if _, err := ex.Run(ctx, "set_budget", map[string]interface{}{"amount": 20000.0}); err != nil {
		t.Fatalf("set_budget: %v", err)
	}
	budget, err := ex.Run(ctx, "get_budget", nil)
	if err != nil {
		t.Fatalf("get_budget: %v", err)
	}
	dump("get_budget", budget)

	// delete_expense must be gated behind confirmation.
	id := added.(map[string]interface{})["id"].(string)
	gated, err := ex.Run(ctx, "delete_expense", map[string]interface{}{"expense_id": id})
	if err != nil {
		t.Fatalf("delete_expense gate: %v", err)
	}
	dump("delete_expense (gated)", gated)

	if gated.(map[string]interface{})["status"] != "confirmation_required" {
		t.Fatalf("expected delete to require confirmation, got %v", gated)
	}
	pending := ex.Pending()
	if pending == nil {
		t.Fatal("expected a pending action")
	}
	t.Logf("pending summary -> %s", pending.Summary)

	// ...and go through once confirmed.
	confirmed, err := ex.Confirm(ctx, *pending)
	if err != nil {
		t.Fatalf("confirm delete: %v", err)
	}
	dump("delete_expense (confirmed)", confirmed)

	if confirmed.(map[string]interface{})["status"] != "deleted" {
		t.Fatalf("expected deletion, got %v", confirmed)
	}
}
