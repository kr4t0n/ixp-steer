package agent

import (
	"io"
	"net"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

func start(t *testing.T) *Server {
	t.Helper()
	s, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go s.Serve()
	t.Cleanup(func() { s.Close() })
	return s
}

// ask connects as HAProxy does: send the agent-send string, read to EOF.
func ask(t *testing.T, s *Server, send string) string {
	t.Helper()
	c, err := net.Dial("tcp", s.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	if send != "" {
		if _, err := io.WriteString(c, send); err != nil {
			t.Fatal(err)
		}
	}
	b, err := io.ReadAll(c)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestReplies(t *testing.T) {
	s := start(t)
	s.Set(map[string]string{"node-a": "ready 65%\n", "node-b": "drain\n"})
	cases := map[string]string{
		"node-a\n":       "ready 65%\n",
		"node-b\n":       "drain\n",
		"node-b\r\n":     "drain\n",
		"node-b https\n": "drain\n",
		"node-b,https\n": "drain\n",
		"node-c\n":       FailOpen,
		"\n":             FailOpen,
		"node-a":         "ready 65%\n", // no newline: answered at the read timeout
	}
	for send, want := range cases {
		if got := ask(t, s, send); got != want {
			t.Errorf("%q: got %q, want %q", send, got, want)
		}
	}
	last, unknown := s.LastRequest()
	if last["node-a"].IsZero() || last["node-b"].IsZero() || unknown != 2 {
		t.Errorf("last %v unknown %d", last, unknown)
	}
}

func TestNoDecisionYetIsFailOpen(t *testing.T) {
	s := start(t)
	if got := ask(t, s, "node-a\n"); got != FailOpen {
		t.Fatalf("got %q", got)
	}
}

func TestReleaseAll(t *testing.T) {
	s := start(t)
	s.Set(map[string]string{"node-a": "drain\n", "node-b": "ready 10%\n"})
	s.ReleaseAll()
	for _, n := range []string{"node-a", "node-b"} {
		if got := ask(t, s, n+"\n"); got != FailOpen {
			t.Errorf("%s while stopping: %q", n, got)
		}
	}
}

// haproxyWords mirrors how HAProxy 3.0's tcpcheck_agent_expect_reply reads a
// reply: one line ended by CR or LF, words split on spaces, tabs and commas,
// each an admin state, a health state, a digit-led word with '%' or maxconn.
func haproxyWords(t *testing.T, reply string) (admin string, weight int) {
	t.Helper()
	end := strings.IndexAny(reply, "\r\n")
	if end < 0 {
		t.Fatalf("%q has no CR or LF: HAProxy ignores an incomplete line", reply)
	}
	if end != len(reply)-1 {
		t.Fatalf("%q has bytes after its line end", reply)
	}
	weight = -1
	for _, w := range strings.FieldsFunc(reply[:end], func(r rune) bool { return r == ' ' || r == '\t' || r == ',' }) {
		switch {
		case w == "ready" || w == "drain" || w == "maint":
			admin = w
		case regexp.MustCompile(`^[0-9]+%$`).MatchString(w):
			weight, _ = strconv.Atoi(strings.TrimSuffix(w, "%"))
		default:
			t.Fatalf("%q: word %q is not one the daemon means to send", reply, w)
		}
	}
	return admin, weight
}

func TestReplyFormatHAProxyParses(t *testing.T) {
	cases := []struct {
		reply  string
		admin  string
		weight int
	}{
		{FailOpen, "ready", 100},
		{"ready 65%\n", "ready", 65},
		{"ready 1%\n", "ready", 1},
		{"drain\n", "drain", -1},
	}
	for _, c := range cases {
		admin, weight := haproxyWords(t, c.reply)
		if admin != c.admin || weight != c.weight {
			t.Errorf("%q: admin %q weight %d", c.reply, admin, weight)
		}
	}
}

func TestFirstWord(t *testing.T) {
	for in, want := range map[string]string{"a b": "a", " ,a": "a", "": "", "\ta,b": "a"} {
		if got := FirstWord(in); got != want {
			t.Errorf("FirstWord(%q) = %q", in, got)
		}
	}
}
