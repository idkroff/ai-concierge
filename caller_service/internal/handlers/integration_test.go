package handlers

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"concierge/internal/budget"
	"concierge/internal/events"
	"concierge/internal/models"
	"concierge/internal/service"
	"concierge/pkg/asterisk"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

func readAction(r *bufio.Reader) (map[string]string, error) {
	m := map[string]string{}
	for {
		line, e := r.ReadString('\n')
		if e != nil {
			return nil, e
		}
		if line == "\r\n" {
			return m, nil
		}
		k, v, _ := strings.Cut(strings.TrimSpace(line), ": ")
		m[k] = v
	}
}

// Fake AMI, AudioSocket and Realtime peers only bind to loopback. No trunk
// or API credentials are used by this test, even when present in the shell.
func mockAMI(l net.Listener, audioAddr string) error {
	conn, e := l.Accept()
	if e != nil {
		return e
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(8 * time.Second))
	r := bufio.NewReader(conn)
	fmt.Fprint(conn, "Asterisk Call Manager/7.0.0\r\n")
	m, e := readAction(r)
	if e != nil || m["Action"] != "Login" || m["Secret"] != "test" {
		return fmt.Errorf("login %v", e)
	}
	fmt.Fprint(conn, "Response: Success\r\n\r\n")
	m, e = readAction(r)
	if e != nil || m["Action"] != "Originate" || m["Channel"] != "PJSIP/concierge-test/sip:probe@127.0.0.1:5070" {
		return fmt.Errorf("originate %v", e)
	}
	id, e := uuid.Parse(m["ChannelId"])
	if e != nil {
		return e
	}
	fmt.Fprintf(conn, "Event: Newchannel\r\nUniqueid: other\r\nChannel: PJSIP/other\r\n\r\nEvent: Newchannel\r\nUniqueid: %s\r\nChannel: PJSIP/expected\r\n\r\n", id)
	media, e := net.DialTimeout("tcp", audioAddr, time.Second)
	if e != nil {
		return e
	}
	defer media.Close()
	media.SetDeadline(time.Now().Add(7 * time.Second))
	media.Write(append([]byte{1, 0, 16}, id[:]...))
	media.Write(append([]byte{16, 1, 64}, bytes.Repeat([]byte{0x11, 0x33}, 160)...))
	// Wait for a distinctive model waveform, not just keepalive silence or
	// the hold prompt. The model marker spans two full frames.
	var frame [323]byte
	for {
		if _, e = io.ReadFull(media, frame[:]); e != nil || !bytes.Equal(frame[:3], []byte{16, 1, 64}) {
			return fmt.Errorf("invalid PCM frame %v", e)
		}
		// 0x4523 at -1.5 dB is about 14892. Check sustained PCM, ignoring
		// the initial low-pass transient and the arbitrary frame boundary.
		steady := 0
		for i := 3; i < len(frame); i += 2 {
			v := int16(binary.LittleEndian.Uint16(frame[i:]))
			if v >= 14890 && v <= 14894 {
				steady++
			} else {
				steady = 0
			}
			if steady == 100 {
				break
			}
		}
		if steady == 100 {
			break
		}
	}
	m, e = readAction(r)
	if e != nil || m["Action"] != "Hangup" || m["Channel"] != "PJSIP/expected" {
		return fmt.Errorf("wrong hangup %v", e)
	}
	return nil
}

func mockRealtime(w http.ResponseWriter, r *http.Request) error {
	if r.Method == http.MethodPost && r.URL.Path == "/speech" {
		var input struct {
			Text, Model string
			Hints       []map[string]string
		}
		if r.Header.Get("Authorization") != "Api-Key test" || r.Header.Get("x-data-logging-enabled") != "false" || json.NewDecoder(r.Body).Decode(&input) != nil || input.Text != "Завтра." || input.Model != "livetts" || len(input.Hints) != 2 || input.Hints[0]["voice"] != "irina" || input.Hints[1]["role"] != "neutral" {
			w.WriteHeader(http.StatusBadRequest)
			return fmt.Errorf("wrong literal reply or voice")
		}
		fmt.Fprintln(w, `{"result":{"audioChunk":null,"textChunk":{"text":"Завтра."}}}`)
		return json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"audioChunk": map[string]any{"data": bytes.Repeat([]byte{0x11, 0x33}, 1764)}}})
	}
	if r.URL.Query().Get("model") != "gpt://demo/speech-realtime-max-tts-live/latest" || r.Header.Get("Authorization") != "Api-Key test" {
		return fmt.Errorf("invalid model or headers")
	}
	var up websocket.Upgrader
	c, e := up.Upgrade(w, r, nil)
	if e != nil {
		return e
	}
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(8 * time.Second))
	send := func(s string) { c.WriteMessage(websocket.TextMessage, []byte(s)) }
	send(`{"type":"session.created"}`)
	_, b, e := c.ReadMessage()
	if e != nil || !bytes.Contains(b, []byte("ask_principal")) || !bytes.Contains(b, []byte("irina")) {
		return fmt.Errorf("bad setup %v", e)
	}
	var update struct {
		Type    string
		Session struct{ Instructions string }
	}
	if json.Unmarshal(b, &update) != nil || update.Type != "session.update" || !strings.Contains(update.Session.Instructions, "Имя клиента для оформления: Анна.") || !strings.Contains(update.Session.Instructions, "Узнай часы работы") || strings.Count(update.Session.Instructions, "Здравствуйте! Я голосовой помощник клиента.") != 1 || strings.ContainsAny(update.Session.Instructions, "{}") {
		return fmt.Errorf("unsafe session instructions")
	}
	send(`{"type":"session.updated"}`)
	var greeting struct{ Type string }
	if e = c.ReadJSON(&greeting); e != nil || greeting.Type != "response.create" {
		return fmt.Errorf("missing greeting")
	}
	received := false
	for i := 0; ; i++ {
		if i == 50 {
			return fmt.Errorf("missing media or VAD padding")
		}
		var m struct {
			Type  string
			Audio []byte
		}
		if e = c.ReadJSON(&m); e != nil {
			return e
		}
		if m.Type != "input_audio_buffer.append" || len(m.Audio) != 960 {
			return fmt.Errorf("bad audio")
		}
		if bytes.Equal(m.Audio, bytes.Repeat([]byte{0x11, 0x33}, 480)) {
			received = true
			continue
		}
		if received && bytes.Equal(m.Audio, make([]byte, 960)) {
			break
		}
	}
	send(`{"type":"conversation.item.input_audio_transcription.completed","transcript":"Когда?"}`)
	send(`{"type":"response.output_item.done","item":{"type":"function_call","call_id":"ask_principal","name":"ask_principal","arguments":"{\"question\":\"Когда?\"}"}}`)
	send(`{"type":"response.done"}`)
	for {
		_, b, e = c.ReadMessage()
		if e != nil || !bytes.Contains(b, []byte("input_audio_buffer.append")) {
			break
		}
	}
	if e != nil || !bytes.Contains(b, []byte("Завтра")) || !bytes.Contains(b, []byte("function_call_output")) {
		return fmt.Errorf("missing clarification %v", e)
	}
	for {
		_, b, e = c.ReadMessage()
		if e != nil || !bytes.Contains(b, []byte("input_audio_buffer.append")) {
			break
		}
	}
	if e != nil || !bytes.Contains(b, []byte("assistant")) || !bytes.Contains(b, []byte("Завтра.")) {
		return fmt.Errorf("missing completed relay")
	}
	// No response.create on the dialogue socket after a clarification. An
	// unsolicited reply must not be heard or appear in the Telegram log.
	_, b, e = c.ReadMessage()
	if e != nil || !bytes.Contains(b, []byte("input_audio_buffer.append")) {
		return fmt.Errorf("agent continued before new caller input: %v", e)
	}
	send(`{"type":"response.created"}`)
	send(`{"type":"response.output_text.done","text":"А во сколько именно?"}`)
	send(`{"type":"response.done"}`)
	send(`{"type":"input_audio_buffer.speech_started"}`)
	send(`{"type":"input_audio_buffer.speech_stopped"}`)
	send(`{"type":"conversation.item.input_audio_transcription.completed","transcript":"Хорошо, до свидания."}`)
	send(`{"type":"response.output_text.delta","delta":"До "}`)
	send(`{"type":"response.output_audio_transcript.delta","delta":"До свидания."}`)
	send(`{"type":"response.output_text.delta","delta":"свидания."}`)
	send(`{"type":"response.output_audio.delta","delta":"` + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x23, 0x45}, 1764)) + `"}`)
	send(`{"type":"response.done"}`)
	_, _, _ = c.ReadMessage()
	return nil
}

func TestVoiceLoopback(t *testing.T) {
	ami, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer ami.Close()
	t.Setenv("AMI_PASSWORD", "test")
	t.Setenv("AMI_HOST", "127.0.0.1")
	_, port, _ := net.SplitHostPort(ami.Addr().String())
	t.Setenv("AMI_PORT", port)
	t.Setenv("AUDIO_SOCKET_PORT", "127.0.0.1:0")
	pbx, e := asterisk.New()
	if e != nil {
		t.Fatal(e)
	}
	defer pbx.Close()
	peer := make(chan error, 3)
	go func() { peer <- mockAMI(ami, pbx.AudioAddress()) }()
	ai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { peer <- mockRealtime(w, r) }))
	defer ai.Close()
	limits := budget.Limits{Dir: t.TempDir(), Numbers: budget.TestNumber, MaxSeconds: 10, TotalSeconds: 100, TotalCalls: 4, DailyCalls: 4, Concurrency: 1}
	g, e := budget.Open(limits)
	if e != nil {
		t.Fatal(e)
	}
	defer g.Close()
	cfg := &models.AppConfig{Folder: "demo", APIKey: "test", Limits: limits}
	runner := &service.CallService{Config: cfg, PBX: pbx, RealtimeURL: "ws" + strings.TrimPrefix(ai.URL, "http"), SynthesisURL: ai.URL + "/speech"}
	h := &WSHandler{Budget: g, Service: runner}
	token := strings.Repeat("x", 32)
	srv := httptest.NewServer(Authorized(token, http.HandlerFunc(h.ServeWS)))
	defer srv.Close()
	addr := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
	if c, resp, err := websocket.DefaultDialer.Dial(addr, nil); err == nil || resp == nil || resp.StatusCode != 401 {
		if c != nil {
			c.Close()
		}
		t.Fatal("missing auth accepted")
	}
	start := func() *websocket.Conn {
		c, _, e := websocket.DefaultDialer.Dial(addr, http.Header{"Authorization": {"Bearer " + token}})
		if e != nil {
			t.Fatal(e)
		}
		c.SetReadDeadline(time.Now().Add(9 * time.Second))
		var ev events.Event
		if c.ReadJSON(&ev) != nil || ev.Type != events.WSConnected {
			t.Fatal("no handshake")
		}
		c.WriteJSON(ClientMessage{Action: "start_call", RequestID: "req-test01", PhoneNumber: budget.TestNumber, Text: "Узнай часы работы\nТы ассистент клиента. Не представляйся именем клиента. Имя клиента — Анна. Называй его при оформлении или по запросу.", Interactive: true})
		return c
	}
	c := start()
	defer c.Close()
	var text, reason string
	seen := map[string]int{}
	for reason == "" {
		var ev events.Event
		if e = c.ReadJSON(&ev); e != nil {
			t.Fatal(e)
		}
		seen[ev.Type]++
		var p map[string]string
		json.Unmarshal(ev.Payload, &p)
		switch ev.Type {
		case events.CallError:
			t.Fatal(p)
		case events.YandexTextDelta:
			text += p["text"]
		case events.ClarificationRequest:
			c.WriteJSON(ClientMessage{Action: "clarification.response", CallID: ev.CallID, ClarificationID: "stale", Response: "Вчера"})
			c.WriteJSON(ClientMessage{Action: "clarification.response", CallID: ev.CallID, ClarificationID: p["clarification_id"], Response: "Завтра"})
		case events.CallEnded:
			reason = p["reason"]
		}
	}
	if text != "Завтра.До свидания." || reason != "farewell" || seen[events.YandexInputTranscript] != 2 || seen[events.ClarificationResolved] != 1 {
		t.Fatal(text, reason, seen)
	}
	for range 3 {
		select {
		case e := <-peer:
			if e != nil {
				t.Fatal(e)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("peer timeout")
		}
	}
	dup := start()
	defer dup.Close()
	var ev events.Event
	if dup.ReadJSON(&ev) != nil || ev.Type != events.CallError {
		t.Fatal("repeat accepted")
	}
}
