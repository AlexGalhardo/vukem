package orm

import (
	"strings"
	"testing"
)

func TestOrderByNormalizesDirectionCase(t *testing.T) {
	t.Parallel()

	db, ctx := setup(t)
	seedUsers(ctx, t, db)

	ascNames, err := QueryOf[User](db).OrderBy("name", "asc").Pluck[string](ctx, "name")
	if err != nil {
		t.Fatalf("OrderBy(asc): %v", err)
	}

	descNames, err := QueryOf[User](db).OrderBy("name", "DeSc").Pluck[string](ctx, "name")
	if err != nil {
		t.Fatalf("OrderBy(DeSc): %v", err)
	}

	if len(ascNames) < 2 || ascNames[0] != descNames[len(descNames)-1] {
		t.Fatalf("unexpected ordering: asc=%v desc=%v", ascNames, descNames)
	}

	page, err := QueryOf[User](db).CursorPaginate(ctx, "", 2, "desc")
	if err != nil {
		t.Fatalf("CursorPaginate(desc): %v", err)
	}

	if len(page.Items) != 2 || page.Items[0].ID <= page.Items[1].ID {
		t.Fatalf("CursorPaginate(desc) items not descending: %+v", page.Items)
	}

	_, err = QueryOf[User](db).OrderBy("name", "sideways").Get(ctx)
	if err == nil || !strings.Contains(err.Error(), "orm.Asc") {
		t.Fatalf("OrderBy(sideways) err = %v, want error hinting orm.Asc / orm.Desc", err)
	}

	_, err = QueryOf[User](db).CursorPaginate(ctx, "", 2, "ASC; DROP TABLE users")
	if err == nil || !strings.Contains(err.Error(), "orm.Asc") {
		t.Fatalf("CursorPaginate(invalid) err = %v, want error hinting orm.Asc / orm.Desc", err)
	}
}
