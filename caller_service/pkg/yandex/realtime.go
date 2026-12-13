package yandex

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/gorilla/websocket"
)

type ToolDefinition struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

// askPrincipalTool объявляется только в интерактивном режиме.
var askPrincipalTool = ToolDefinition{
	Type:        "function",
	Name:        "ask_principal",
	Description: "Спроси клиента (того, по чьему поручению ты звонишь), когда собеседник запрашивает информацию, которой ты НЕ можешь знать и которая известна только клиенту: число гостей, на чьё имя, дата и время, предпочтения, любые детали брони или заказа. НИКОГДА не выдумывай такие данные — сразу вызывай этот инструмент. Вызывай его молча, не зачитывая вслух. В поле question задай короткий конкретный вопрос клиенту на русском.",
	Parameters:  json.RawMessage(`{"type":"object","properties":{"question":{"type":"string","description":"Короткий конкретный вопрос клиенту, напр. 'На сколько человек бронировать?'"}},"required":["question"]}`),
}

const (
	URL        = "wss://ai.api.cloud.yandex.net/v1/realtime/openai"
	InputRate  = 24000
	OutputRate = 44100
)

type Item struct {
	ID        string                              `json:"id"`
	Role      string                              `json:"role"`
	Type      string                              `json:"type"`
	CallID    string                              `json:"call_id"`
	Name      string                              `json:"name"`
	Arguments string                              `json:"arguments"`
	Content   []struct{ Text, Transcript string } `json:"content"`
}
type Event struct {
	Error struct {
		EventID string `json:"event_id"`
	} `json:"error"`
	ItemID                                         string `json:"item_id"`
	Type, Delta, Transcript, Text, Arguments, Name string
	CallID                                         string `json:"call_id"`
	Item                                           Item
	Response                                       struct {
		Status string
		Output []Item
	}
}

type Client struct {
	conn   *websocket.Conn
	Events chan Event
}

// Session creation and updates must both succeed before ringing a phone.
func Connect(ctx context.Context, base, key, folder, instructions string, interactive bool) (*Client, error) {
	setup, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	addr := base + "?model=" + url.QueryEscape("gpt://"+folder+"/speech-realtime-max-tts-live/latest")
	headers := http.Header{}
	headers.Set("Authorization", "Api-Key "+key)
	headers.Set("x-data-logging-enabled", "false")
	conn, _, e := websocket.DefaultDialer.DialContext(setup, addr, headers)
	if e != nil {
		return nil, e
	}
	conn.SetReadLimit(4 << 20)
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	c := &Client{conn: conn, Events: make(chan Event, 32)}
	deadline, _ := setup.Deadline()
	conn.SetReadDeadline(deadline)
	var ev Event
	if e = conn.ReadJSON(&ev); e != nil || ev.Type != "session.created" {
		stop()
		conn.Close()
		return nil, errors.New("realtime session rejected")
	}
	session := map[string]any{
		"type": "realtime", "instructions": instructions, "output_modalities": []string{"audio"},
		"audio": map[string]any{
			"input":  map[string]any{"format": map[string]any{"type": "audio/pcm", "rate": InputRate}, "turn_detection": map[string]any{"type": "server_vad", "threshold": 0.5, "silence_duration_ms": 1000}},
			"output": map[string]any{"format": map[string]any{"type": "audio/pcm", "rate": OutputRate}, "voice": "irina", "role": "neutral"},
		},
	}
	if interactive {
		session["tools"] = []ToolDefinition{askPrincipalTool}
		session["tool_choice"] = "auto"
	}
	e = c.write(map[string]any{"type": "session.update", "session": session})
	for e == nil {
		var event Event
		e = conn.ReadJSON(&event)
		if event.Type == "error" {
			break
		}
		if event.Type == "session.updated" && e == nil {
			conn.SetReadDeadline(time.Time{})
			go func() {
				defer stop()
				defer conn.Close()
				defer close(c.Events)
				for {
					var next Event
					if err := conn.ReadJSON(&next); err != nil {
						return
					}
					select {
					case c.Events <- next:
					case <-ctx.Done():
						return
					}
					if next.Type == "error" && !next.DeleteRejected() {
						return
					}
				}
			}()
			return c, nil
		}
	}
	stop()
	conn.Close()
	return nil, errors.New("realtime session configuration rejected")
}

// All application writes are serialized by the conversation loop.
func (c *Client) write(v any) error {
	c.conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	return c.conn.WriteJSON(v)
}
func (c *Client) SendPCM(pcm []byte) error {
	return c.write(map[string]any{"type": "input_audio_buffer.append", "audio": pcm})
}

// Only change the instructions. Keep the existing voice, VAD and tools.
func (c *Client) UpdateInstructions(text string) error {
	return c.write(map[string]any{"type": "session.update", "session": map[string]string{"type": "realtime", "instructions": text}})
}
func (c *Client) Respond() error { return c.write(map[string]string{"type": "response.create"}) }
func (c *Client) Answer(id, answer string) error {
	if err := c.write(map[string]any{"type": "conversation.item.create", "item": map[string]string{"type": "function_call_output", "call_id": id, "output": answer}}); err != nil {
		return err
	}
	return c.Respond()
}
func (c *Client) Close() { c.conn.Close() }

// At most one history repair is allowed per WebSocket session. A correlated
// rejection is recoverable. Other API errors still terminate the session.
const repairEvent = "remove-unplayed-response"

func (e Event) DeleteRejected() bool {
	return e.Type == "error" && e.Error.EventID == repairEvent
}

func (c *Client) DeleteUnplayedItem(id string) error {
	return c.write(map[string]string{"type": "conversation.item.delete", "event_id": repairEvent, "item_id": id})
}
