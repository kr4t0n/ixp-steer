// Package textfile renders gauges in the Prometheus text format for
// node_exporter's textfile collector.
package textfile

import (
	"math"
	"sort"
	"strconv"
	"strings"
)

type sample struct {
	labels string
	value  float64
}

type family struct {
	help    string
	samples []sample
}

// Builder collects gauges; families render in the order first added.
type Builder struct {
	order []string
	fams  map[string]*family
}

func New() *Builder { return &Builder{fams: map[string]*family{}} }

// Gauge adds one sample; labels are name/value pairs.
func (b *Builder) Gauge(name, help string, value float64, labels ...string) {
	f, ok := b.fams[name]
	if !ok {
		f = &family{help: help}
		b.fams[name] = f
		b.order = append(b.order, name)
	}
	f.samples = append(f.samples, sample{labels: renderLabels(labels), value: value})
}

func renderLabels(kv []string) string {
	if len(kv) == 0 {
		return ""
	}
	type pair struct{ k, v string }
	ps := make([]pair, 0, len(kv)/2)
	for i := 0; i+1 < len(kv); i += 2 {
		ps = append(ps, pair{kv[i], kv[i+1]})
	}
	sort.Slice(ps, func(i, j int) bool { return ps[i].k < ps[j].k })
	var s strings.Builder
	s.WriteByte('{')
	for i, p := range ps {
		if i > 0 {
			s.WriteByte(',')
		}
		s.WriteString(p.k)
		s.WriteString(`="`)
		s.WriteString(escape(p.v))
		s.WriteByte('"')
	}
	s.WriteByte('}')
	return s.String()
}

func escape(v string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(v)
}

func formatValue(v float64) string {
	switch {
	case math.IsNaN(v):
		return "NaN"
	case math.IsInf(v, 1):
		return "+Inf"
	case math.IsInf(v, -1):
		return "-Inf"
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}

// Bytes renders every family with its HELP and TYPE lines.
func (b *Builder) Bytes() []byte {
	var s strings.Builder
	for _, name := range b.order {
		f := b.fams[name]
		s.WriteString("# HELP " + name + " " + f.help + "\n")
		s.WriteString("# TYPE " + name + " gauge\n")
		for _, x := range f.samples {
			s.WriteString(name + x.labels + " " + formatValue(x.value) + "\n")
		}
	}
	return []byte(s.String())
}
