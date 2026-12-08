package dataclone

import "testing"

func TestDependencyOrderPlacesParentsFirst(t *testing.T) {
	tables := []table{
		{oid: 3, schema: "public", name: "message", dependencies: []uint32{2}},
		{oid: 1, schema: "public", name: "tenant"},
		{oid: 2, schema: "public", name: "conversation", dependencies: []uint32{1}},
	}
	ordered, err := dependencyOrder(tables)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"tenant", "conversation", "message"} {
		if ordered[i].name != want {
			t.Fatalf("ordered[%d] = %q, want %q", i, ordered[i].name, want)
		}
	}
}

func TestDependencyOrderRejectsCycles(t *testing.T) {
	tables := []table{
		{oid: 1, schema: "public", name: "one", dependencies: []uint32{2}},
		{oid: 2, schema: "public", name: "two", dependencies: []uint32{1}},
	}
	if _, err := dependencyOrder(tables); err == nil {
		t.Fatal("expected a foreign key cycle error")
	}
}

func TestDependencyOrderAllowsSelfReferences(t *testing.T) {
	tables := []table{{oid: 1, schema: "public", name: "category"}}
	ordered, err := dependencyOrder(tables)
	if err != nil {
		t.Fatal(err)
	}
	if len(ordered) != 1 || ordered[0].name != "category" {
		t.Fatalf("unexpected order: %#v", ordered)
	}
}
