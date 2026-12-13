// Package asterisk couples an AMI originate and its AudioSocket using the
// same random UUID. Each originate owns one AMI connection, so a reconnect
// cannot accidentally transfer an event or command to another call.
package asterisk

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"concierge/internal/budget"
	"concierge/pkg/audio"
	"github.com/google/uuid"
)

type Client struct {
	addr, password string
	listener       net.Listener
	pending        sync.Map
}
type Session struct {
	Received, Sent       audio.Meter
	ID                   string
	Input                chan []byte
	Ready, Done, Drained chan struct{}
	audio                chan []byte
	stop                 func()
	mu                   sync.Mutex
	channel              string
	ami                  net.Conn
	once                 sync.Once
}

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}
func New() (*Client, error) {
	l, err := net.Listen("tcp", env("AUDIO_SOCKET_PORT", "127.0.0.1:9092"))
	if err != nil {
		return nil, err
	}
	c := &Client{addr: net.JoinHostPort(env("AMI_HOST", "127.0.0.1"), env("AMI_PORT", "5038")), password: os.Getenv("AMI_PASSWORD"), listener: l}
	go c.accept()
	return c, nil
}
func (c *Client) Close() error { return c.listener.Close() }
func (c *Client) accept() {
	for {
		conn, err := c.listener.Accept()
		if err != nil {
			return
		}
		go c.attach(conn)
	}
}

func packet(conn net.Conn) (byte, []byte, error) {
	var header [3]byte
	if _, e := io.ReadFull(conn, header[:]); e != nil {
		return 0, nil, e
	}
	n := binary.BigEndian.Uint16(header[1:])
	if n > 8192 {
		return 0, nil, errors.New("oversize AudioSocket packet")
	}
	data := make([]byte, n)
	_, e := io.ReadFull(conn, data)
	return header[0], data, e
}
func (c *Client) attach(conn net.Conn) {
	defer conn.Close()
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	typ, b, e := packet(conn)
	id, err := uuid.FromBytes(b)
	if e != nil || typ != 1 || err != nil {
		return
	}
	v, ok := c.pending.LoadAndDelete(id.String())
	if !ok {
		return
	}
	s := v.(*Session)
	defer s.stop()
	close(s.Ready)
	go func() {
		defer conn.Close()
		s.play(conn)
	}()
	for {
		conn.SetReadDeadline(time.Now().Add(35 * time.Second))
		kind, buf, err := packet(conn)
		if err != nil {
			return
		}
		switch kind {
		case 0x03:
			continue // DTMF
		case 0x10:
			if len(buf) == 0 || len(buf)%2 != 0 {
				return
			}
			select {
			case s.Input <- buf:
				s.Received.Add(buf)
			case <-s.Done:
				return
			default:
				return
			}
		default:
			return
		}
	}
}

// Pace linear PCM at 160 samples per frame, even when synthesis runs ahead
// of playback. A nil buffer marks the final frame of the farewell.
func (s *Session) play(conn net.Conn) {
	// A SIP answer can precede usable inbound RTP at the far end. Prime the
	// media path with paced silence and keep the first word in the queue.
	// This is a lower bound from connection setup, not a per-turn pause.
	firstSpeechAt := time.Now().Add(1250 * time.Millisecond)
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	var buf []byte
	final := false
	for {
		select {
		case <-s.Done:
			return
		case data := <-s.audio:
			if data == nil {
				final = true
			} else if len(data) == 0 {
				// The callee has started speaking. Discard stale playout queued by TTS.
				buf = nil
			} else {
				buf = append(buf, data...)
			}
			if len(buf) > 16000*60 {
				return
			}
		case <-ticker.C:
			if len(buf) == 0 && final {
				close(s.Drained)
				<-s.Done
				return
			}
			// AudioSocket closes an inactive bridge after two seconds.
			// Send silence while waiting for the first synthesized frame.
			var frame [323]byte
			frame[0], frame[1], frame[2] = 0x10, 1, 64
			if !time.Now().Before(firstSpeechAt) {
				n := copy(frame[3:], buf)
				buf = buf[n:]
			}
			conn.SetWriteDeadline(time.Now().Add(time.Second))
			if _, e := conn.Write(frame[:]); e != nil {
				return
			}
			s.Sent.Add(frame[3:])
		}
	}
}
func (s *Session) Play(b []byte) error {
	select {
	case <-s.Done:
		return net.ErrClosed
	case s.audio <- b:
		return nil
	default:
		return errors.New("audio backlog")
	}
}

// AMI messages are CRLF-delimited key/value blocks. Only headers used for
// correlation and call progress are consumed, never logged.
func message(r *bufio.Reader) (map[string]string, error) {
	m := map[string]string{}
	for range 256 {
		line, err := r.ReadSlice('\n')
		if err != nil {
			return nil, err
		}
		if len(line) <= 2 {
			return m, nil
		}
		k, v, ok := strings.Cut(string(line), ":")
		if ok {
			m[strings.ToLower(k)] = strings.TrimSpace(v)
		}
	}
	return nil, errors.New("oversize AMI message")
}
func (c *Client) login(ctx context.Context) (net.Conn, *bufio.Reader, error) {
	d := net.Dialer{Timeout: 2 * time.Second}
	conn, e := d.DialContext(ctx, "tcp", c.addr)
	if e != nil {
		return nil, nil, e
	}
	conn.SetDeadline(time.Now().Add(2 * time.Second))
	r := bufio.NewReader(conn)
	if _, e = r.ReadSlice('\n'); e == nil {
		_, e = fmt.Fprintf(conn, "Action: Login\r\nUsername: goami\r\nSecret: %s\r\nEvents: call\r\n\r\n", c.password)
	}
	if e == nil {
		for range 8 {
			var msg map[string]string
			msg, e = message(r)
			if e != nil {
				break
			}
			if msg["response"] == "Success" {
				conn.SetDeadline(time.Time{})
				return conn, r, nil
			}
			if msg["response"] != "" {
				break
			}
		}
	}
	conn.Close()
	return nil, nil, errors.New("AMI unavailable")
}
func (c *Client) Ready(ctx context.Context) bool {
	conn, _, e := c.login(ctx)
	if e != nil {
		return false
	}
	conn.Close()
	return true
}

func destination(phone string) string {
	if phone == budget.TestNumber {
		return "PJSIP/concierge-test/sip:probe@127.0.0.1:5070"
	}
	if os.Getenv("SIP_ENABLED") != "true" {
		return ""
	}
	if phone == budget.ProbeNumber {
		if os.Getenv("SIP_PROBE_ENABLED") == "true" {
			return "PJSIP/202@probe-out"
		}
		return ""
	}
	if !budget.Phone.MatchString(phone) {
		return ""
	}
	return "PJSIP/" + phone + "@zvonok"
}
func (c *Client) Dial(ctx context.Context, phone string, seconds int, task string) (*Session, error) {
	target := destination(phone)
	if target == "" || seconds < 1 || seconds > 300 {
		return nil, errors.New("invalid call")
	}
	conn, r, e := c.login(ctx)
	if e != nil {
		return nil, e
	}
	id := uuid.NewString()
	s := &Session{ID: id, Input: make(chan []byte, 128), audio: make(chan []byte, 128), Ready: make(chan struct{}), Done: make(chan struct{}), Drained: make(chan struct{}), ami: conn}
	s.stop = sync.OnceFunc(func() { close(s.Done) })
	c.pending.Store(id, s)
	conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	if e = ctx.Err(); e == nil {
		_, e = fmt.Fprintf(conn, "Action: Originate\r\nActionID: %s\r\nChannelId: %s\r\nChannel: %s\r\nContext: audiosocket\r\nExten: s\r\nPriority: 1\r\nTimeout: 25000\r\nAsync: yes\r\nVariable: SESSION_ID=%s\r\nVariable: LIMIT_SECONDS=%d\r\n%s\r\n", id, id, target, id, seconds, scenarioHeader(phone, task))
	}
	if e != nil {
		c.pending.Delete(id)
		conn.Close()
		return nil, e
	}
	go func() {
		defer s.stop()
		for {
			msg, e := message(r)
			if e != nil {
				return
			}
			if msg["actionid"] == id && (msg["response"] == "Failure" || msg["response"] == "Error") {
				return
			}
			if msg["uniqueid"] != id {
				continue
			}
			if msg["event"] == "Hangup" {
				return
			}
			if ch := msg["channel"]; strings.HasPrefix(ch, "PJSIP/") && !strings.ContainsAny(ch, "\r\n") {
				s.mu.Lock()
				s.channel = ch
				s.mu.Unlock()
			}
		}
	}()
	go func() {
		select {
		case <-ctx.Done():
		case <-s.Done:
		}
		c.Hangup(s)
	}()
	return s, nil
}

func (c *Client) Hangup(s *Session) {
	s.once.Do(func() {
		c.pending.Delete(s.ID)
		s.stop()
		s.mu.Lock()
		channel := s.channel
		s.mu.Unlock()
		if channel != "" {
			s.ami.SetWriteDeadline(time.Now().Add(time.Second))
			fmt.Fprintf(s.ami, "Action: Hangup\r\nChannel: %s\r\n\r\n", channel)
		}
		s.ami.Close()
	})
}

// AudioAddress returns the bound listener address, including an ephemeral port.
func (c *Client) AudioAddress() string { return c.listener.Addr().String() }
