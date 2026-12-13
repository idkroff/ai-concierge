package service

import "testing"

func TestCumulativeRecognition(t *testing.T) {
	var a inputTranscript
	for _, c := range []struct{ id, in, want string }{
		{"1", "Добрый день!", "Добрый день!"},
		{"2", "добрый день ресторан Сосны слушаю вас", "ресторан Сосны слушаю вас"},
		{"3", "Добрый день, ресторан «Сосны», слушаю вас. Да, столик на двоих свободен.", "Да, столик на двоих свободен."},
		{"3", "Добрый день, ресторан «Сосны», слушаю вас. Да, столик на двоих свободен.", ""},
		{"4", "Да.", "Да."}, {"5", "Да.", "Да."}, {"5", "Да.", ""},
		{"6", "Нет, не отменяли.", "Нет, не отменяли."},
		{"7", "Нет, не отменяли вчера, а сейчас отменили.", "вчера, а сейчас отменили."},
		{"", "Да", "Да"}, {"", "Да", "Да"},
	} {
		if got := a.completed(c.id, c.in); got != c.want {
			t.Fatalf("got %q want %q", got, c.want)
		}
	}
	a.completed("fixed", "Нет")
	a.newSpeech = true
	if a.completed("fixed", "Нет") != "Нет" {
		t.Fatal("lost response after new speech")
	}
}
