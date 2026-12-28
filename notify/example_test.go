package notify_test

import (
	"context"
	"fmt"

	"github.com/AlexGalhardo/vukem/notify"
)

type OrderShipped struct {
	OrderID int64 `json:"order_id"`
}

func (OrderShipped) Kind() string { return "order.shipped" }

func ExampleFake() {
	fake := notify.NewFake()
	nf := notify.New(nil, nil)
	nf.RecordTo(fake)

	_, _ = nf.Send(context.Background(), "user-1", OrderShipped{OrderID: 42}, notify.Database)

	sent := notify.SentTo[OrderShipped](fake, "user-1")
	fmt.Println(len(sent), sent[0].OrderID)
	// Output: 1 42
}
