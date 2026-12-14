package usecase

import (
	"fmt"
	"strings"
	"testing"

	"tg_bot/internal/domain/entity"
)

func TestDialStatusWithoutConversation(t *testing.T) {
	for _, tc := range []struct{ status, want string }{
		{"progress", "не подтвердил, что вызов дошёл"},
		{"ringing", "вызов остался без ответа"},
		{"busy", "линия занята"},
		{"unavailable", "оператор не смог установить соединение"},
		{"rejected", "отклонён до соединения"},
		{"unexpected-client-data", "соединение не установлено"},
	} {
		t.Run(tc.status, func(t *testing.T) {
			ch := make(chan entity.CallEvent, 1)
			ch <- entity.CallEvent{Type: "call.ended", Payload: []byte(fmt.Sprintf(`{"reason":"no_answer","dial_status":%q,"hangup_cause":0}`, tc.status))}
			close(ch)
			update := <-watchEvents(ch)
			if !update.Ended || update.EndReason != "no_answer" || len(update.Transcript) != 0 || update.DialStatus == "unexpected-client-data" {
				t.Fatal("unexpected event state")
			}
			b, _, caller, user := fixture()
			r := b.OnCallEnded(t.Context(), &LiveCall{ID: "test", Task: &Task{Type: entity.Other, UserID: user.UserID}}, update)
			if !strings.Contains(r.Text, tc.want) || !strings.HasPrefix(r.Text, "Не дозвонились") || strings.Contains(r.Text, "ресторан отказал") || caller.calls != 0 {
				t.Fatal(r.Text)
			}
		})
	}
}

func TestNoNetworkAlertDoesNotChangeBooking(t *testing.T) {
	for _, kind := range []entity.TaskType{entity.Reschedule, entity.Cancel} {
		b, m, c, u := fixture()
		var d Dialog
		send(t, b, &d, u, "Забронируй столик")
		before := d.Task.Booking
		complete(t, b, &d, u, "farewell")
		m.intent = Intent{Type: kind, ShiftMinutes: 60, SearchDate: "tomorrow"}
		text := "Перенеси бронь на час позже"
		if kind == entity.Cancel {
			text = "Отмени бронь"
		}
		send(t, b, &d, u, text)
		live, _ := b.Confirm(t.Context(), &d, u, d.Task.ID)
		if live == nil {
			t.Fatal("missing call")
		}
		for range live.Updates {
		}
		r := b.OnCallEnded(t.Context(), live, CallUpdate{EndReason: "no_answer", DialStatus: "progress", Ended: true})
		row, err := b.Store.Bookings.Get(t.Context(), u.UserID, before.ID)
		if err != nil || row.Status != "confirmed" || !row.StartsAt.Equal(before.StartsAt) || c.calls != 2 || !strings.Contains(r.Text, "не подтвердил, что вызов дошёл") || strings.Contains(r.Text, "ресторан не ответил") {
			t.Fatal(r.Text, err)
		}
		history, err := b.Store.Bookings.History(t.Context(), u.UserID, before.ID)
		if err != nil || len(history) != 2 || history[0].Outcome != "no_answer" || !strings.Contains(history[0].OutcomeReason, "оператор принял запрос") {
			t.Fatal("wrong dial record", err)
		}
	}
}
