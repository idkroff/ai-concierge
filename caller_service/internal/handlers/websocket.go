package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"concierge/internal/budget"
	"concierge/internal/events"
	"concierge/internal/models"
	"concierge/internal/service"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

var wsUpgrader = websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return r.Header.Get("Origin") == "" }}

type Runner interface {
	HandleCall(context.Context, service.Call)
}
type WSHandler struct {
	Service Runner
	Budget  *budget.Guard
}

type ClientMessage struct {
	Action          string `json:"action"`
	RequestID       string `json:"request_id"`
	PhoneNumber     string `json:"phone_number"`
	Text            string `json:"text"`
	Interactive     bool   `json:"interactive"`
	CallID          string `json:"call_id"`
	ClarificationID string `json:"clarification_id"`
	Response        string `json:"response"`
}

func (h *WSHandler) ServeWS(w http.ResponseWriter, r *http.Request) {
	conn, err := wsUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	conn.SetReadLimit(32768)
	emitter := events.NewWSEmitter(conn)
	emitter.Emit(events.NewWSConnected())
	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	var m ClientMessage
	if conn.ReadJSON(&m) != nil || m.Action != "start_call" || strings.TrimSpace(m.Text) == "" || len(m.Text) > 16384 {
		emitter.Emit(events.NewCallError("", "Некорректная заявка", "validation"))
		return
	}
	task, ok := models.PrepareTask(m.Text)
	if !ok {
		emitter.Emit(events.NewCallError("", "Проверьте поручение и имя клиента. Помощник всегда сообщает свою роль.", "validation"))
		return
	}
	release, err := h.Budget.Reserve(m.RequestID, m.PhoneNumber)
	if err != nil {
		emitter.Emit(events.NewCallError("", "Заявка уже принята, номер запрещён или исчерпан лимит", "policy"))
		return
	}
	defer release()
	conn.SetReadDeadline(time.Time{})
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	id := uuid.NewString()
	answers := make(chan service.Answer, 4)
	// A connection owns exactly one call. Disconnecting cancels both WSS and AMI.
	go func() {
		defer cancel()
		for {
			_, b, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var cmd ClientMessage
			if json.Unmarshal(b, &cmd) != nil || cmd.CallID != id {
				continue
			}
			switch cmd.Action {
			case "cancel_call":
				return
			case "clarification.response":
				if cmd.ClarificationID == "" || !models.PermittedText(cmd.Response) || len(cmd.Response) > 4096 {
					continue
				}
				select {
				case answers <- service.Answer{ID: cmd.ClarificationID, Text: cmd.Response}:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	h.Service.HandleCall(ctx, service.Call{ID: id, Phone: m.PhoneNumber, Task: task, Interactive: m.Interactive, Answers: answers, Emitter: emitter})
}
