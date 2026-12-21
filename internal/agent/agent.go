// Package agent answers HAProxy's agent-check on one TCP listener for every
// backend. HAProxy sends its agent-send string, and the first word of it
// names the server; the reply is that server's current line.
package agent

import (
	"bufio"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// FailOpen is the reply for a server with no decision yet, an unknown
// server, and every server while the daemon stops: it clears any drain the
// agent set before.
const FailOpen = "ready 100%\n"

// readTimeout bounds the wait for the agent-send line. It stays under any
// sensible agent-inter, which HAProxy also uses as the check's timeout.
const readTimeout = time.Second

// maxRequest bounds the agent-send line.
const maxRequest = 256

type Server struct {
	ln net.Listener

	replies  atomic.Pointer[map[string]string]
	stopping atomic.Bool

	mu      sync.Mutex
	last    map[string]time.Time
	unknown uint64
	now     func() time.Time
}

func Listen(addr string) (*Server, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	return &Server{ln: ln, last: map[string]time.Time{}, now: time.Now}, nil
}

func (s *Server) Addr() net.Addr { return s.ln.Addr() }

// Set replaces every server's reply line.
func (s *Server) Set(replies map[string]string) {
	m := make(map[string]string, len(replies))
	for k, v := range replies {
		m[k] = v
	}
	s.replies.Store(&m)
}

// ReleaseAll makes every later reply FailOpen, for the stop hold.
func (s *Server) ReleaseAll() { s.stopping.Store(true) }

// Reply returns the line for server.
func (s *Server) Reply(server string) (string, bool) {
	if s.stopping.Load() {
		return FailOpen, true
	}
	if m := s.replies.Load(); m != nil {
		if r, ok := (*m)[server]; ok {
			return r, true
		}
	}
	return FailOpen, false
}

// LastRequest returns when each known server was last asked about, and how
// many requests named no known server.
func (s *Server) LastRequest() (map[string]time.Time, uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := make(map[string]time.Time, len(s.last))
	for k, v := range s.last {
		m[k] = v
	}
	return m, s.unknown
}

// Serve accepts until Close.
func (s *Server) Serve() error {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return err
		}
		go s.handle(c)
	}
}

func (s *Server) Close() error { return s.ln.Close() }

func (s *Server) handle(c net.Conn) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(2 * readTimeout))
	_ = c.SetReadDeadline(time.Now().Add(readTimeout))
	name := FirstWord(readLine(c))
	reply, known := s.Reply(name)
	s.mu.Lock()
	if known {
		s.last[name] = s.now()
	} else {
		s.unknown++
	}
	s.mu.Unlock()
	_, _ = c.Write([]byte(reply))
}

// readLine reads up to the first CR or LF, EOF, the deadline or maxRequest
// bytes, whichever comes first.
func readLine(c net.Conn) string {
	r := bufio.NewReaderSize(c, maxRequest)
	var b strings.Builder
	for b.Len() < maxRequest {
		ch, err := r.ReadByte()
		if err != nil || ch == '\n' || ch == '\r' {
			break
		}
		b.WriteByte(ch)
	}
	return b.String()
}

// FirstWord returns the first word of line, split as HAProxy splits agent
// replies: on spaces, tabs and commas.
func FirstWord(line string) string {
	f := strings.FieldsFunc(line, func(r rune) bool { return r == ' ' || r == '\t' || r == ',' })
	if len(f) == 0 {
		return ""
	}
	return f[0]
}
