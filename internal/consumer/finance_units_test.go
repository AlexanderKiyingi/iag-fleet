package consumer

import (
	"context"
	"testing"

	"github.com/alvor-technologies/iag-platform-go/uom"
)

// A finance.unit.created event adds the unit to the live catalogue, with no
// part involved; with Units off it is ignored; SkipParts leaves stock item
// events alone.
func TestFinanceUnitEvents(t *testing.T) {
	ev := `{"id":"u1","type":"finance.unit.created","data":{"code":"engh","name":"Engine hour","symbol":"eh","family":"time","to_ref":3600,"decimals":1,"active":true}}`

	off := NewFinanceItems(Config{}, &fakeApplier{})
	if err := off.handle(context.Background(), []byte(ev)); err != nil {
		t.Fatal(err)
	}
	if _, ok := uom.Default().Lookup("engh"); ok {
		t.Fatal("unit applied although unit events are off")
	}

	on := NewFinanceItems(Config{}, &fakeApplier{})
	on.Units = true
	if err := on.handle(context.Background(), []byte(ev)); err != nil {
		t.Fatal(err)
	}
	u, ok := uom.Default().Lookup("engh")
	if !ok || u.Family != uom.Time || u.ToRef != 3600 {
		t.Fatalf("unit not applied: %+v %v", u, ok)
	}
	// Retired: stays in the catalogue, inactive.
	retired := `{"id":"u2","type":"finance.unit.retired","data":{"code":"engh","name":"Engine hour","symbol":"eh","family":"time","to_ref":3600,"decimals":1,"active":false}}`
	if err := on.handle(context.Background(), []byte(retired)); err != nil {
		t.Fatal(err)
	}
	if u, _ := uom.Default().Lookup("engh"); u.Active {
		t.Fatal("retired unit still active")
	}
	// A malformed unit event is dropped, not retried forever.
	if err := on.handle(context.Background(), []byte(`{"id":"u3","type":"finance.unit.updated","data":{"code":"","family":"nope"}}`)); err != nil {
		t.Fatalf("malformed unit event must be committed: %v", err)
	}

	a := &fakeApplier{}
	only := NewFinanceItems(Config{}, a)
	only.Units, only.SkipParts = true, true
	item := `{"id":"e1","type":"finance.stock_item.updated","data":{"id":"7d4f8a1e-2b3c-4d5e-8f90-112233445566","code":"X","name":"X","status":"active"}}`
	if err := only.handle(context.Background(), []byte(item)); err != nil || len(a.got) != 0 {
		t.Fatalf("stock item applied by a units-only consumer: %v %+v", err, a.got)
	}
}
