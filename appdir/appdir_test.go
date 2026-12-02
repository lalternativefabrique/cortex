package appdir

import "testing"

func TestTheApplicationNamesItsFolders(t *testing.T) {
	if Name() != "cortex" {
		t.Fatalf("default: %q", Name())
	}
	SetName("")
	if Name() != "cortex" {
		t.Fatal("an empty name replaced the default")
	}
	SetName("kapal")
	if Name() != "kapal" {
		t.Fatalf("set: %q", Name())
	}
}
