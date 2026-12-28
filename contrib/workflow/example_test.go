package workflow_test

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/AlexGalhardo/vukem/contrib/workflow"
	"github.com/AlexGalhardo/vukem/database"
	"github.com/AlexGalhardo/vukem/queue"
)

type Onboard struct {
	UserID int64 `json:"user_id"`
}

func (Onboard) Name() string { return "onboard" }

func (o Onboard) Handle(run *workflow.Run) error {
	if err := run.Do("send welcome", func(_ context.Context) error {
		fmt.Println("welcome user", o.UserID)
		return nil
	}); err != nil {
		return err
	}

	if err := run.Sleep("wait", 72*time.Hour); err != nil {
		return err
	}

	return run.Do("send follow up", func(_ context.Context) error {
		fmt.Println("follow up user", o.UserID)
		return nil
	})
}

func Example() {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	db, _ := database.Open(ctx, ":memory:")
	defer db.Close()

	mem := queue.NewMemory()
	mem.SetClock(clock)

	q := queue.New(mem, slog.New(slog.DiscardHandler))
	q.SetClock(clock)

	eng, _ := workflow.New(db, q, workflow.Options{Now: clock, Logger: slog.New(slog.DiscardHandler)})
	_ = eng.CreateTables(ctx)
	_ = eng.Register(workflow.Define[Onboard]())

	id, _ := eng.Start(ctx, Onboard{UserID: 42})
	_ = q.Work(ctx, queue.WorkOptions{StopWhenEmpty: true})

	info, _ := eng.Inspect(ctx, id)
	fmt.Println("status:", info.Status)

	now = now.Add(72 * time.Hour)
	_ = q.Work(ctx, queue.WorkOptions{StopWhenEmpty: true})

	info, _ = eng.Inspect(ctx, id)
	fmt.Println("status:", info.Status)
	// Output:
	// welcome user 42
	// status: sleeping
	// follow up user 42
	// status: completed
}
