package task_test

import (
	"context"
	"fmt"
	"strings"

	"github.com/AlexGalhardo/vukem/task"
)

func ExampleMap() {
	upper := func(_ context.Context, s string) (string, error) { return strings.ToUpper(s), nil }

	got, err := task.Map(context.Background(), []string{"a", "b", "c"}, 2, upper)
	fmt.Println(got, err)

	// Output:
	// [A B C] <nil>
}

func ExampleRun() {
	var users, orders int

	err := task.Run(context.Background(),
		func(context.Context) error { users = 3; return nil },
		func(context.Context) error { orders = 7; return nil },
	)
	fmt.Println(users, orders, err)

	// Output:
	// 3 7 <nil>
}
