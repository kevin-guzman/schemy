package migrate

import "testing"

func TestParseName(t *testing.T) {
	v, n, ok := ParseName("20261130235959_add_phone.sql")
	if !ok || v != "20261130235959" || n != "add_phone" {
		t.Fatalf("got %q %q %v", v, n, ok)
	}
	if _, _, ok := ParseName("bad.sql"); ok {
		t.Fatal("accepted invalid name")
	}
}
