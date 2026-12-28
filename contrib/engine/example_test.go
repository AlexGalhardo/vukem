package engine_test

import (
	"context"
	"fmt"

	"github.com/AlexGalhardo/vukem/contrib/engine"
)

func ExampleFake() {
	fake := engine.NewFake("ffprobe").
		On([]string{"-v", "error", "clip.mp4"}, engine.Result{Stdout: "12.5\n"}, nil)

	res, err := fake.Tool().Run(context.Background(), "/work", "-v", "error", "clip.mp4")
	if err != nil {
		fmt.Println(err)
		return
	}

	fmt.Println(len(fake.Calls()), res.Stdout)
	// Output:
	// 1 12.5
}
