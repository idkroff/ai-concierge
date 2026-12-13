package service

import (
	"concierge/pkg/yandex"
	"testing"
)

func TestSpokenResponse(t *testing.T) {
	for _, tc := range []struct {
		name  string
		parts []string
		want  string
	}{
		{"incremental", []string{"Спасибо", ", до ", "свидания!"}, "Спасибо, до свидания!"},
		{"cumulative", []string{"Спасибо", "Спасибо, до", "Спасибо, до свидания!"}, "Спасибо, до свидания!"},
		{"wrapper", []string{`{"action":"answer",`, `"text":"Добрый день!"}`}, "Добрый день!"},
		{"interrupted wrapper", []string{`{"action":"answer","text":"Здра`}, ""},
		{"unexpected action", []string{`{"action":"tool","text":"Не читать"}`}, ""},
		{"ordinary repetition", []string{"да", " да"}, "да да"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var turn turn
			for _, part := range tc.parts {
				turn.addText(yandex.Event{Type: "response.output_text.delta", Delta: part})
			}
			if got := turn.finish(yandex.Event{}); got != tc.want {
				t.Fatalf("%q, want %q", got, tc.want)
			}
		})
	}
}
func TestTranscriptPreferredAndFinalAuthoritative(t *testing.T) {
	var a turn
	a.addText(yandex.Event{Type: "response.output_text.delta", Delta: `{"action":"answer","text":"другое"}`})
	a.addText(yandex.Event{Type: "response.output_audio_transcript.delta", Delta: "Добрый де"})
	a.addText(yandex.Event{Type: "response.output_audio_transcript.done", Transcript: "Добрый вечер!"})
	if got := a.finish(yandex.Event{}); got != "Добрый вечер!" {
		t.Fatal(got)
	}
}
