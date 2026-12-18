package consumer

import (
	"context"
	"errors"
	"testing"

	"github.com/iag/fleet-tool/backend/internal/store"
)

type fakeApplier struct {
	got []store.FinanceItem
	err error
}

func (f *fakeApplier) ApplyFinanceItem(_ context.Context, fi store.FinanceItem) (string, error) {
	f.got = append(f.got, fi)
	return store.FinancePartUpdated, f.err
}

func TestFinanceItemsHandle(t *testing.T) {
	const id = "7d4f8a1e-2b3c-4d5e-8f90-112233445566"
	item := `{"id":"e1","type":"finance.stock_item.updated","data":{"id":"` + id + `","code":"OIL-15W40","name":"Engine oil","status":"active"}}`

	t.Run("applies item events", func(t *testing.T) {
		a := &fakeApplier{}
		if err := NewFinanceItems(Config{}, a).handle(context.Background(), []byte(item)); err != nil {
			t.Fatal(err)
		}
		if len(a.got) != 1 || a.got[0].ID != id || a.got[0].Code != "OIL-15W40" || a.got[0].Status != "active" {
			t.Fatalf("applied %+v", a.got)
		}
	})

	t.Run("skips other and malformed events", func(t *testing.T) {
		a := &fakeApplier{}
		c := NewFinanceItems(Config{}, a)
		for _, msg := range []string{
			`not json`,
			`{"type":"finance.invoice.posted","data":{}}`,
			`{"type":"finance.stock_item.created","data":{"code":"X"}}`,
			`{"type":"finance.stock_item.created","data":{"id":"` + id + `"}}`,
		} {
			if err := c.handle(context.Background(), []byte(msg)); err != nil {
				t.Errorf("%s: %v", msg, err)
			}
		}
		if len(a.got) != 0 {
			t.Fatalf("applied %+v", a.got)
		}
	})

	t.Run("database errors are retried", func(t *testing.T) {
		a := &fakeApplier{err: errors.New("db down")}
		if err := NewFinanceItems(Config{}, a).handle(context.Background(), []byte(item)); err == nil {
			t.Fatal("want error so the message is redelivered")
		}
	})

	t.Run("defaults", func(t *testing.T) {
		c := NewFinanceItems(Config{}, &fakeApplier{})
		if c.cfg.Topic != "iag.finance" || c.cfg.GroupID != "iag-fleet-finance-items" {
			t.Fatalf("cfg %+v", c.cfg)
		}
	})
}
