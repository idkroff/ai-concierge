package bot

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	tele "gopkg.in/telebot.v3"

	"tg_bot/internal/domain/entity"
)

// RFC 5545 uses UTC timestamps, escaped text, CRLF and 75-octet folded lines.
func calendar(b entity.Booking) *tele.Document {
	var data strings.Builder
	escape := strings.NewReplacer("\\", "\\\\", ";", "\\;", ",", "\\,", "\r", "", "\n", "\\n")
	put := func(s string) {
		for len(s) > 75 {
			n := 75
			for !utf8.RuneStart(s[n]) {
				n--
			}
			data.WriteString(s[:n] + "\r\n")
			s = " " + s[n:]
		}
		data.WriteString(s + "\r\n")
	}
	date := func(t time.Time) string { return t.UTC().Format("20060102T150405Z") }
	put("BEGIN:VCALENDAR")
	put("VERSION:2.0")
	put("PRODID:-//AI Concierge//Booking//RU")
	put("BEGIN:VEVENT")
	put("UID:" + escape.Replace(b.ID) + "@concierge")
	put("DTSTAMP:" + date(time.Now()))
	put("DTSTART:" + date(b.StartsAt))
	put("SUMMARY:" + escape.Replace("Бронь · "+b.Restaurant))
	location := b.Restaurant
	if b.Address != "" {
		location += ", " + b.Address
	}
	put("LOCATION:" + escape.Replace(location))
	put(fmt.Sprintf("DESCRIPTION:Гостей %d. Телефон %s", b.Guests, escape.Replace(b.Phone)))
	put("BEGIN:VALARM")
	put("ACTION:DISPLAY")
	put("TRIGGER:-PT1H")
	put("DESCRIPTION:Бронь через час")
	put("END:VALARM")
	put("END:VEVENT")
	put("END:VCALENDAR")
	return &tele.Document{File: tele.FromReader(strings.NewReader(data.String())), FileName: "booking.ics", MIME: "text/calendar"}
}
