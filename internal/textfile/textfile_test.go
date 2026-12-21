package textfile

import (
	"math"
	"testing"
)

func TestBytes(t *testing.T) {
	b := New()
	b.Gauge("x_up", "Up.", 1)
	b.Gauge("x_node", "Per node.", 0.5, "node", "a")
	b.Gauge("x_up", "Up.", 0, "node", `q"\`+"\n")
	b.Gauge("x_node", "Per node.", math.NaN(), "reason", "r", "node", "b")
	want := `# HELP x_up Up.
# TYPE x_up gauge
x_up 1
x_up{node="q\"\\\n"} 0
# HELP x_node Per node.
# TYPE x_node gauge
x_node{node="a"} 0.5
x_node{node="b",reason="r"} NaN
`
	if got := string(b.Bytes()); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestLargeValuesKeepPrecision(t *testing.T) {
	b := New()
	b.Gauge("x_bytes", "Bytes.", 987654321012)
	if got := string(b.Bytes()); got != "# HELP x_bytes Bytes.\n# TYPE x_bytes gauge\nx_bytes 9.87654321012e+11\n" {
		t.Fatalf("got %q", got)
	}
}
