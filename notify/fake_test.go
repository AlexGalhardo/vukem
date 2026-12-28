package notify_test

import (
	"errors"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/AlexGalhardo/vukem/database"
	"github.com/AlexGalhardo/vukem/notify"
)

type invoicePaid struct {
	InvoiceID int64 `json:"invoice_id"`
}

func (invoicePaid) Kind() string { return "invoice.paid" }

func TestFakeRecordToAndTypedSelectors(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	fake := notify.NewFake()
	nf := notify.New(nil, nil)
	nf.RecordTo(fake)

	if _, err := nf.Send(ctx, "u1", commentReplied{PostID: 10, By: "ada"}, notify.Database); err != nil {
		t.Fatal(err)
	}

	if _, err := nf.Send(ctx, "u2", commentReplied{PostID: 11, By: "bob"}, notify.Database); err != nil {
		t.Fatal(err)
	}

	if _, err := nf.Send(ctx, "u1", invoicePaid{InvoiceID: 99}, notify.Database); err != nil {
		t.Fatal(err)
	}

	if got := len(fake.Records()); got != 3 {
		t.Fatalf("Records() = %d, want 3", got)
	}

	wantAll := []commentReplied{{PostID: 10, By: "ada"}, {PostID: 11, By: "bob"}}
	if diff := cmp.Diff(wantAll, notify.Sent[commentReplied](fake)); diff != "" {
		t.Errorf("Sent[commentReplied] (-want +got):\n%s", diff)
	}

	wantU1 := []commentReplied{{PostID: 10, By: "ada"}}
	if diff := cmp.Diff(wantU1, notify.SentTo[commentReplied](fake, "u1")); diff != "" {
		t.Errorf("SentTo[commentReplied](u1) (-want +got):\n%s", diff)
	}

	if got := notify.Sent[invoicePaid](fake); len(got) != 1 || got[0].InvoiceID != 99 {
		t.Errorf("Sent[invoicePaid] = %+v, want [{InvoiceID:99}]", got)
	}

	fake.Reset()
	if got := len(fake.Records()); got != 0 {
		t.Errorf("Records() after Reset = %d, want 0", got)
	}
}

func TestFakeChannelAndTransactionSemantics(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	nf, db, _ := newNotifier(t)
	fake := notify.NewFake()

	boom := errors.New("rollback")
	if err := db.Tx(ctx, func(tx *database.Tx) error {
		if _, err := nf.SendTx(ctx, tx, "u1", commentReplied{PostID: 1}, fake.Channel()); err != nil {
			return err
		}

		return boom
	}); !errors.Is(err, boom) {
		t.Fatalf("Tx = %v, want %v", err, boom)
	}

	if got := len(fake.Records()); got != 0 {
		t.Fatalf("Records() after rollback = %d, want 0", got)
	}

	if err := db.Tx(ctx, func(tx *database.Tx) error {
		_, err := nf.SendTx(ctx, tx, "u1", commentReplied{PostID: 2}, fake.Channel())
		return err
	}); err != nil {
		t.Fatal(err)
	}

	if got := notify.Sent[commentReplied](fake); len(got) != 1 || got[0].PostID != 2 {
		t.Fatalf("Sent after commit = %+v, want [{PostID:2}]", got)
	}
}

func TestFakeConcurrent(t *testing.T) {
	t.Parallel()

	fake := notify.NewFake()
	nf := notify.New(nil, nil)
	nf.RecordTo(fake)

	var wg sync.WaitGroup
	for i := range 24 {
		wg.Go(func() {
			if _, err := nf.Send(t.Context(), "u1", commentReplied{PostID: int64(i)}, notify.Database); err != nil {
				t.Errorf("Send = %v", err)
			}
		})
	}

	wg.Wait()

	if got := len(notify.Sent[commentReplied](fake)); got != 24 {
		t.Errorf("Sent() = %d, want 24", got)
	}
}
