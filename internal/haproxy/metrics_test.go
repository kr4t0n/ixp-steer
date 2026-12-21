package haproxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

func parseFixture(t *testing.T) *Snapshot {
	t.Helper()
	f, err := os.Open("testdata/metrics.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	s, err := Parse(f)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestParseFixture(t *testing.T) {
	s := parseFixture(t)
	if s.StartTime != 1893456000 {
		t.Errorf("start time %v", s.StartTime)
	}
	wantState := map[Key]string{
		{"web", "node-a"}: "UP", {"web", "node-b"}: "DRAIN",
		{"tls", "node-a"}: "UP", {"tls", "node-b"}: "DOWN",
	}
	if !reflect.DeepEqual(s.State, wantState) {
		t.Errorf("states %v", s.State)
	}
	if got := s.ServerBytes("node-a"); !reflect.DeepEqual(got, map[string]Bytes{
		"web": {In: 1000, Out: 250000}, "tls": {In: 3000, Out: 7000000000123},
	}) {
		t.Errorf("node-a bytes %v", got)
	}
	if _, ok := s.Bytes[Key{Proxy: "web"}]; ok {
		t.Error("a backend-level series was read as a server")
	}
}

func TestUpOnAll(t *testing.T) {
	s := parseFixture(t)
	cases := []struct {
		server   string
		backends []string
		want     bool
	}{
		{"node-a", []string{"web", "tls"}, true},
		{"node-b", []string{"web"}, false}, // DRAIN is not UP
		{"node-b", []string{"tls"}, false},
		{"node-a", []string{"web", "tls", "missing"}, false},
		{"node-c", []string{"web"}, false},
	}
	for _, c := range cases {
		if got := s.UpOnAll(c.server, c.backends); got != c.want {
			t.Errorf("UpOnAll(%s, %v) = %v", c.server, c.backends, got)
		}
	}
}

func TestParseLabelsAndTimestamps(t *testing.T) {
	in := `haproxy_process_start_time_seconds 1.5e9 1700000000000
haproxy_server_status{ proxy = "a \"b\" \\c" , server="s",state="UP",} 1
haproxy_server_bytes_in_total{proxy="p",server="s"} 2.5e+03
`
	s, err := Parse(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	if s.StartTime != 1.5e9 {
		t.Errorf("start %v", s.StartTime)
	}
	if s.State[Key{`a "b" \c`, "s"}] != "UP" {
		t.Errorf("escaped label: %v", s.State)
	}
	if s.Bytes[Key{"p", "s"}].In != 2500 {
		t.Errorf("bytes %v", s.Bytes)
	}
}

func TestParseErrors(t *testing.T) {
	for name, in := range map[string]string{
		"no start time":    "haproxy_server_bytes_in_total{proxy=\"p\",server=\"s\"} 1\n",
		"unterminated":     "haproxy_process_start_time_seconds 1\nhaproxy_server_status{proxy=\"p 1\n",
		"bad value":        "haproxy_process_start_time_seconds one\n",
		"negative counter": "haproxy_process_start_time_seconds 1\nhaproxy_server_bytes_out_total{proxy=\"p\",server=\"s\"} -1\n",
		"bad escape":       "haproxy_process_start_time_seconds 1\nx{a=\"\\t\"} 1\n",
		"too many fields":  "haproxy_process_start_time_seconds 1 2 3\n",
	} {
		if _, err := Parse(strings.NewReader(in)); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
}

func TestScrape(t *testing.T) {
	body, err := os.ReadFile("testdata/metrics.txt")
	if err != nil {
		t.Fatal(err)
	}
	var method, query string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, query = r.Method, r.URL.RawQuery
		w.Write(body)
	}))
	defer srv.Close()
	s, err := NewClient(srv.URL+"/metrics?scope=global&scope=server", time.Second).Scrape(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if method != http.MethodGet || query != "scope=global&scope=server" || s.StartTime != 1893456000 {
		t.Fatalf("method %s query %q start %v", method, query, s.StartTime)
	}

	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no", http.StatusServiceUnavailable)
	}))
	defer bad.Close()
	if _, err := NewClient(bad.URL, time.Second).Scrape(context.Background()); err == nil {
		t.Fatal("HTTP 503 scraped")
	}
}

func TestScrapeTooLarge(t *testing.T) {
	body, err := os.ReadFile("testdata/metrics.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Parse(strings.NewReader(string(body[:len(body)-1]))); err != nil {
		t.Fatalf("the fixture cut by one byte must still parse, or this test proves nothing: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(body)
	}))
	defer srv.Close()
	c := NewClient(srv.URL, time.Second)
	c.maxBytes = int64(len(body))
	if _, err := c.Scrape(context.Background()); err != nil {
		t.Fatalf("a body of exactly the limit: %v", err)
	}
	c.maxBytes = int64(len(body) - 1)
	if _, err := c.Scrape(context.Background()); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("a body one byte over the limit: %v", err)
	}
}
