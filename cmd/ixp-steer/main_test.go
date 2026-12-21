package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckConfig(t *testing.T) {
	var out, errOut bytes.Buffer
	if rc := run([]string{"--check-config", "--config", "../../examples/config.json"}, &out, &errOut); rc != 0 {
		t.Fatalf("rc %d, stderr %s", rc, errOut.String())
	}
	if !strings.Contains(out.String(), "valid, 2 nodes") {
		t.Fatalf("stdout %q", out.String())
	}

	bad := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(bad, []byte(`{"nodes": []}`), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	if rc := run([]string{"--check-config", "--config", bad}, &out, &errOut); rc != 1 {
		t.Fatalf("invalid config: rc %d", rc)
	}
	if !strings.Contains(errOut.String(), "invalid config") || !strings.Contains(errOut.String(), "haproxy.backends") {
		t.Fatalf("stderr %q", errOut.String())
	}
	if rc := run([]string{"--check-config", "--config", filepath.Join(t.TempDir(), "none.json")}, &out, &errOut); rc != 1 {
		t.Fatalf("missing config: rc %d", rc)
	}
}

func TestVersionAndUsage(t *testing.T) {
	var out, errOut bytes.Buffer
	if rc := run([]string{"--version"}, &out, &errOut); rc != 0 || out.String() != "dev\n" {
		t.Fatalf("rc %d out %q", rc, out.String())
	}
	if rc := run([]string{"--nope"}, &out, &errOut); rc != 2 {
		t.Fatalf("unknown flag: rc %d", rc)
	}
	if rc := run([]string{"extra"}, &out, &errOut); rc != 2 {
		t.Fatalf("extra argument: rc %d", rc)
	}
}
