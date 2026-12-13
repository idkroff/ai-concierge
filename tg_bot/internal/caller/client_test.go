package caller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestCallerProtocol(t *testing.T) {
	for _, scheme := range []string{"http", "ws"} {
		t.Run(scheme, func(t *testing.T) {
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer test" {
					t.Error("missing auth")
					w.WriteHeader(401)
					return
				}
				if r.URL.Path == "/parse" {
					_ = json.NewEncoder(w).Encode(map[string]any{"phone_number": "70000000000", "address": "адрес", "context": "поручение"})
					return
				}
				upgrade := websocket.Upgrader{}
				ws, err := upgrade.Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer ws.Close()
				ws.SetReadDeadline(time.Now().Add(2 * time.Second))
				_ = ws.WriteJSON(wsEvent{Type: "ws.connected"})
				var req startCallMsg
				if ws.ReadJSON(&req) != nil || req.RequestID != "task-00001" || req.Text != "поручение" || !req.Interactive {
					t.Error("invalid startup")
					return
				}
				_ = ws.WriteJSON(wsEvent{Type: "call.started", CallID: "call-1"})
				_ = ws.WriteJSON(wsEvent{Type: "call.ended", CallID: "call-2"})
				_ = ws.WriteJSON(wsEvent{Type: "clarification.request", CallID: "call-1"})
				var msg clarificationResponseMsg
				if ws.ReadJSON(&msg) != nil || msg.CallID != "call-1" || msg.ClarificationID != "clar" || msg.Response != "ответ" {
					t.Error("bad response")
				}
				if ws.ReadJSON(&msg) != nil || msg.CallID != "call-1" || msg.Action != "cancel_call" {
					t.Error("bad cancel")
				}
				_ = ws.WriteJSON(wsEvent{Type: "call.ended", CallID: "call-1"})
			})
			server := httptest.NewServer(handler)
			defer server.Close()
			client := NewClient(strings.Replace(server.URL, "http:", scheme+":", 1), "test")
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			parsed, err := client.Parse(ctx, "запрос")
			if err != nil || parsed.Address != "адрес" {
				t.Fatal(parsed, err)
			}
			key, events, reply, err := client.StartCall(ctx, "task-00001", parsed.PhoneNumber, parsed.Context, true)
			if err != nil || key != "call-1" {
				t.Fatal(key, err)
			}
			if ev := <-events; ev.Type != "clarification.request" {
				t.Fatal(ev)
			}
			if err = reply("clar", "ответ"); err != nil {
				t.Fatal(err)
			}
			if err = reply("", ""); err != nil {
				t.Fatal(err)
			}
			if ev := <-events; ev.Type != "call.ended" {
				t.Fatal(ev)
			}
		})
	}
}
