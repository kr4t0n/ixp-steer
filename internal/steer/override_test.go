package steer

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

var known = map[string]bool{"node-a": true, "node-b": true}

func TestParseOverride(t *testing.T) {
	got, err := ParseOverride(strings.NewReader("# maintenance\n\ndrain node-a\n  ready node-b  \n"), known)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]Action{"node-a": ForceDrain, "node-b": ForceReady}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestParseOverrideRejectsWholeFile(t *testing.T) {
	for _, in := range []string{
		"drain node-a\ndrian node-b\n",
		"drain node-c\n",
		"drain\n",
		"drain node-a now\n",
		"drain node-a\nready node-a\n",
	} {
		if got, err := ParseOverride(strings.NewReader(in), known); err == nil {
			t.Errorf("%q: accepted as %v", in, got)
		}
	}
}

func TestReadOverrideMissingFile(t *testing.T) {
	got, err := ReadOverride(filepath.Join(t.TempDir(), "override"), known)
	if err != nil || len(got) != 0 {
		t.Fatalf("got %v, %v", got, err)
	}
}

func TestReadOverrideFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "override")
	if err := os.WriteFile(p, []byte("drain node-b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := ReadOverride(p, known)
	if err != nil || got["node-b"] != ForceDrain {
		t.Fatalf("got %v, %v", got, err)
	}
}
