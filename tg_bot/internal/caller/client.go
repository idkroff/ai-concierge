package caller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"tg_bot/internal/domain/entity"
	"tg_bot/internal/domain/repo"
)

type Client struct {
	token    string
	wsURL    string
	httpBase string
	http     *http.Client
}

func NewClient(baseURL, token string) *Client {
	// This client talks directly to the private caller, never via a Telegram proxy.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	httpBase := strings.TrimRight(baseURL, "/")
	if strings.HasPrefix(baseURL, "ws") { // ws->http, wss->https
		httpBase = "http" + strings.TrimPrefix(httpBase, "ws")
	}
	return &Client{
		token: token, wsURL: "ws" + strings.TrimPrefix(httpBase, "http") + "/ws",
		httpBase: httpBase,
		http:     &http.Client{Transport: transport, Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
}

type parseRequest struct {
	Text string `json:"text"`
}

type parseResponse struct {
	Address      string `json:"address"`
	PhoneNumber  string `json:"phone_number"`
	Organization string `json:"organization"`
	Context      string `json:"context"`
	DisplayName  string `json:"display_name"`
	IsHotline    bool   `json:"is_hotline"`
}

type apiError struct {
	Error string `json:"error"`
}

// Parse резолвит номер через /parse, не стартуя звонок.
func (c *Client) Parse(ctx context.Context, message string) (*entity.ParsedCall, error) {
	body, err := json.Marshal(parseRequest{Text: message})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.httpBase+"/parse", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("parse request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		var ae apiError
		_ = json.NewDecoder(resp.Body).Decode(&ae)
		if ae.Error != "" {
			return nil, fmt.Errorf("%s", ae.Error)
		}
		return nil, fmt.Errorf("parse status %d", resp.StatusCode)
	}

	var pr parseResponse
	if err := json.NewDecoder(resp.Body).Decode(&pr); err != nil {
		return nil, fmt.Errorf("decode parse response: %w", err)
	}
	return &entity.ParsedCall{
		PhoneNumber:  pr.PhoneNumber,
		Address:      pr.Address,
		Organization: pr.Organization,
		Context:      pr.Context,
		DisplayName:  pr.DisplayName,
		IsHotline:    pr.IsHotline,
	}, nil
}

type startCallMsg struct {
	RequestID   string `json:"request_id"`
	Action      string `json:"action"`
	PhoneNumber string `json:"phone_number"`
	Text        string `json:"text"`
	Interactive bool   `json:"interactive"`
}

type clarificationResponseMsg struct {
	Action          string `json:"action"`
	CallID          string `json:"call_id"`
	ClarificationID string `json:"clarification_id"`
	Response        string `json:"response"`
}

type wsEvent struct {
	Type    string          `json:"type"`
	CallID  string          `json:"call_id"`
	Payload json.RawMessage `json:"payload"`
}

type errorPayload struct {
	Message string `json:"message"`
}

// StartCall открывает ws-звонок и возвращает respond для ответов на доуточнения
// по тому же соединению.
func (c *Client) StartCall(ctx context.Context, requestID, phoneNumber, text string, interactive bool) (string, <-chan entity.CallEvent, func(clarificationID, answer string) error, error) {
	header := make(http.Header)
	header.Set("Authorization", "Bearer "+c.token)
	dialer := *websocket.DefaultDialer
	dialer.Proxy = nil
	conn, _, err := dialer.DialContext(ctx, c.wsURL, header)
	if err != nil {
		return "", nil, nil, fmt.Errorf("ws dial: %w", err)
	}

	deadline := time.Now().Add(20 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	conn.SetReadDeadline(deadline)
	conn.SetWriteDeadline(deadline)
	conn.SetReadLimit(1 << 20)
	var hello wsEvent
	if err := conn.ReadJSON(&hello); err != nil || hello.Type != "ws.connected" {
		conn.Close()
		return "", nil, nil, fmt.Errorf("invalid caller handshake")
	}

	// Номер уже найден — caller-сервис не парсит повторно.
	if err := conn.WriteJSON(startCallMsg{RequestID: requestID, Action: "start_call", PhoneNumber: phoneNumber, Text: text, Interactive: interactive}); err != nil {
		conn.Close()
		return "", nil, nil, repo.ErrStartUnknown
	}

	callID, err := waitForCallStarted(ctx, conn)
	if err != nil {
		conn.Close()
		return "", nil, nil, err
	}

	// Дальше события идут в фоне — ограничиваем время ожидания терминального события.
	conn.SetReadDeadline(time.Now().Add(6 * time.Minute))

	// writeMu сериализует писателей в conn (gorilla: 1 reader + 1 writer):
	// respond (из хендлера) и close-фрейм (из read-loop).
	var writeMu sync.Mutex
	respond := func(clarificationID, answer string) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		conn.SetWriteDeadline(time.Now().Add(4 * time.Second))
		if clarificationID == "" {
			return conn.WriteJSON(map[string]string{"action": "cancel_call", "call_id": callID})
		}
		return conn.WriteJSON(clarificationResponseMsg{
			Action:          "clarification.response",
			CallID:          callID,
			ClarificationID: clarificationID,
			Response:        answer,
		})
	}

	events := make(chan entity.CallEvent, 32)
	go func() {
		defer close(events)
		defer conn.Close()
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var ev wsEvent
			if err := json.Unmarshal(data, &ev); err != nil {
				continue
			}
			if ev.CallID != "" && ev.CallID != callID {
				continue
			}
			events <- entity.CallEvent{Type: ev.Type, CallID: ev.CallID, Payload: ev.Payload}
			if ev.Type == "call.ended" || ev.Type == "call.error" {
				writeMu.Lock()
				conn.SetWriteDeadline(time.Now().Add(time.Second))
				conn.WriteMessage(
					websocket.CloseMessage,
					websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""),
				)
				writeMu.Unlock()
				return
			}
		}
	}()

	return callID, events, respond, nil
}

func waitForCallStarted(ctx context.Context, conn *websocket.Conn) (string, error) {
	if deadline, ok := ctx.Deadline(); ok {
		conn.SetReadDeadline(deadline)
	}
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			return "", repo.ErrStartUnknown
		}
		var ev wsEvent
		if err := json.Unmarshal(data, &ev); err != nil {
			continue
		}
		switch ev.Type {
		case "call.started":
			if ev.CallID == "" {
				return "", repo.ErrStartUnknown
			}
			return ev.CallID, nil
		case "call.error":
			var p errorPayload
			_ = json.Unmarshal(ev.Payload, &p)
			return "", fmt.Errorf("caller-service error: %s", p.Message)
		}
	}
}
